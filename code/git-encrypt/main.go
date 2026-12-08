package main

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
)

var magic = []byte("GENC1\n")

const metadataName = ".encrypted_metadata.json"

type Config struct {
	KeyPath    string `json:"keyPath"`
	Operation  string `json:"operation"`
	ConfigFile string `json:"configFile"`
	Verbose    bool   `json:"verbose"`
}

type EncryptionMetadata struct {
	Version   string    `json:"version"`
	Timestamp time.Time `json:"timestamp"`
	FileCount int       `json:"fileCount"`
	KeyHash   string    `json:"keyHash"`
}

func main() {
	if err := run(os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string, stdout, stderr io.Writer) error {
	var config Config
	fs := flag.NewFlagSet("git-encrypt", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprintf(stderr, "Usage: git-encrypt --key <private key> --operation encrypt|decrypt [--verbose] [path...]\n")
		fmt.Fprintf(stderr, "Run from the root of a git repository. Only tracked files are touched;\n")
		fmt.Fprintf(stderr, "with path arguments, only those tracked files are touched.\n")
		fs.PrintDefaults()
	}
	fs.StringVar(&config.KeyPath, "key", "", "Path to private key (OpenSSH or PEM; RSA, ECDSA, Ed25519)")
	fs.StringVar(&config.Operation, "operation", "", "Operation to perform: encrypt or decrypt")
	fs.StringVar(&config.ConfigFile, "config", "", "Path to JSON configuration file")
	fs.BoolVar(&config.Verbose, "verbose", false, "Enable verbose output")
	if err := fs.Parse(args); err != nil {
		return err
	}

	if config.ConfigFile != "" {
		if err := loadConfig(config.ConfigFile, &config); err != nil {
			return fmt.Errorf("loading config file: %w", err)
		}
	}
	if config.KeyPath == "" {
		return errors.New("--key is required")
	}
	if config.Operation != "encrypt" && config.Operation != "decrypt" {
		return errors.New("--operation must be 'encrypt' or 'decrypt'")
	}

	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	root, err := repoRoot(cwd)
	if err != nil {
		return err
	}
	if config.Verbose {
		fmt.Fprintf(stdout, "Repository root: %s\nOperation: %s\n", root, config.Operation)
	}

	holder, err := loadKey(config.KeyPath)
	if err != nil {
		return fmt.Errorf("loading private key: %w", err)
	}
	files, err := selectFiles(root, fs.Args())
	if err != nil {
		return err
	}

	if config.Operation == "encrypt" {
		n, err := encryptFiles(root, files, holder, config.Verbose, stdout)
		if err != nil {
			return err
		}
		fmt.Fprintf(stdout, "Encrypted %d files\n", n)
		return nil
	}
	n, err := decryptFiles(root, files, holder, config.Verbose, stdout)
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "Decrypted %d files\n", n)
	return nil
}

func loadConfig(path string, config *Config) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return json.NewDecoder(f).Decode(config)
}

func repoRoot(cwd string) (string, error) {
	out, err := exec.Command("git", "-C", cwd, "rev-parse", "--show-toplevel").Output()
	if err != nil {
		return "", errors.New("not inside a git repository")
	}
	top, err := filepath.EvalSymlinks(strings.TrimSpace(string(out)))
	if err != nil {
		return "", err
	}
	here, err := filepath.EvalSymlinks(cwd)
	if err != nil {
		return "", err
	}
	if top != here {
		return "", fmt.Errorf("run from the repository root %s", top)
	}
	return top, nil
}

func selectFiles(root string, requested []string) ([]string, error) {
	cmd := exec.Command("git", "-C", root, "ls-files", "-z")
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git ls-files: %w", err)
	}
	tracked := map[string]bool{}
	var ordered []string
	for _, p := range strings.Split(string(out), "\x00") {
		if p != "" {
			tracked[p] = true
			ordered = append(ordered, p)
		}
	}

	var rels []string
	if len(requested) == 0 {
		rels = ordered
	} else {
		for _, r := range requested {
			abs := r
			if !filepath.IsAbs(abs) {
				abs = filepath.Join(root, r)
			}
			rel, err := filepath.Rel(root, abs)
			if err != nil || !tracked[filepath.ToSlash(rel)] {
				return nil, fmt.Errorf("%s is not a tracked file in this repository", r)
			}
			rels = append(rels, filepath.ToSlash(rel))
		}
	}

	var files []string
	for _, rel := range rels {
		full := filepath.Join(root, filepath.FromSlash(rel))
		info, err := os.Lstat(full)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		files = append(files, full)
	}
	return files, nil
}

type keyHolder struct {
	rsa  *rsa.PrivateKey
	ecdh *ecdh.PrivateKey
	hash string
}

func loadKey(path string) (*keyHolder, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	raw, err := ssh.ParseRawPrivateKey(data)
	if err != nil {
		var pm *ssh.PassphraseMissingError
		if errors.As(err, &pm) {
			return nil, errors.New("passphrase-protected keys are not supported")
		}
		return nil, err
	}

	h := &keyHolder{}
	var pub any
	switch k := raw.(type) {
	case *rsa.PrivateKey:
		h.rsa, pub = k, &k.PublicKey
	case *ecdsa.PrivateKey:
		e, err := k.ECDH()
		if err != nil {
			return nil, err
		}
		h.ecdh, pub = e, &k.PublicKey
	case *ed25519.PrivateKey:
		return ed25519Holder(*k)
	case ed25519.PrivateKey:
		return ed25519Holder(k)
	default:
		return nil, fmt.Errorf("unsupported key type %T", raw)
	}
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(der)
	h.hash = base64.StdEncoding.EncodeToString(sum[:])
	return h, nil
}

func ed25519Holder(k ed25519.PrivateKey) (*keyHolder, error) {
	seed := sha512.Sum512(k.Seed())
	x, err := ecdh.X25519().NewPrivateKey(seed[:32])
	if err != nil {
		return nil, err
	}
	der, err := x509.MarshalPKIXPublicKey(k.Public())
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(der)
	return &keyHolder{ecdh: x, hash: base64.StdEncoding.EncodeToString(sum[:])}, nil
}

func deriveKey(shared []byte) []byte {
	sum := sha256.Sum256(append([]byte("git-encrypt/v1\x00"), shared...))
	return sum[:]
}

func (h *keyHolder) seal(plaintext []byte) ([]byte, error) {
	var header, key []byte
	if h.rsa != nil {
		key = make([]byte, 32)
		if _, err := rand.Read(key); err != nil {
			return nil, err
		}
		wrapped, err := rsa.EncryptOAEP(sha256.New(), rand.Reader, &h.rsa.PublicKey, key, nil)
		if err != nil {
			return nil, err
		}
		header = wrapped
	} else {
		eph, err := h.ecdh.Curve().GenerateKey(rand.Reader)
		if err != nil {
			return nil, err
		}
		shared, err := eph.ECDH(h.ecdh.PublicKey())
		if err != nil {
			return nil, err
		}
		key, header = deriveKey(shared), eph.PublicKey().Bytes()
	}

	gcm, err := newGCM(key)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}

	var out bytes.Buffer
	out.Write(magic)
	var l [2]byte
	binary.BigEndian.PutUint16(l[:], uint16(len(header)))
	out.Write(l[:])
	out.Write(header)
	out.Write(nonce)
	out.Write(gcm.Seal(nil, nonce, plaintext, magic))
	return out.Bytes(), nil
}

func (h *keyHolder) open(blob []byte) ([]byte, error) {
	if !bytes.HasPrefix(blob, magic) || len(blob) < len(magic)+2 {
		return nil, errors.New("not a git-encrypt file")
	}
	rest := blob[len(magic):]
	hlen := int(binary.BigEndian.Uint16(rest[:2]))
	rest = rest[2:]
	if len(rest) < hlen {
		return nil, errors.New("truncated header")
	}
	header, rest := rest[:hlen], rest[hlen:]

	var key []byte
	if h.rsa != nil {
		k, err := rsa.DecryptOAEP(sha256.New(), nil, h.rsa, header, nil)
		if err != nil {
			return nil, errors.New("key does not match this file")
		}
		key = k
	} else {
		pub, err := h.ecdh.Curve().NewPublicKey(header)
		if err != nil {
			return nil, errors.New("key does not match this file")
		}
		shared, err := h.ecdh.ECDH(pub)
		if err != nil {
			return nil, err
		}
		key = deriveKey(shared)
	}

	gcm, err := newGCM(key)
	if err != nil {
		return nil, err
	}
	if len(rest) < gcm.NonceSize() {
		return nil, errors.New("truncated file")
	}
	plain, err := gcm.Open(nil, rest[:gcm.NonceSize()], rest[gcm.NonceSize():], magic)
	if err != nil {
		return nil, errors.New("authentication failed: wrong key or corrupted file")
	}
	return plain, nil
}

func newGCM(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func rewrite(path string, data []byte) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".git-encrypt-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), info.Mode().Perm()); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

func encryptFiles(root string, files []string, h *keyHolder, verbose bool, out io.Writer) (int, error) {
	metaPath := filepath.Join(root, metadataName)
	if _, err := os.Stat(metaPath); err == nil {
		return 0, errors.New("repository already has encryption metadata; decrypt first")
	}
	n := 0
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			return n, err
		}
		if bytes.HasPrefix(data, magic) {
			continue
		}
		sealed, err := h.seal(data)
		if err != nil {
			return n, fmt.Errorf("%s: %w", f, err)
		}
		if err := rewrite(f, sealed); err != nil {
			return n, fmt.Errorf("%s: %w", f, err)
		}
		n++
		if verbose {
			fmt.Fprintf(out, "Encrypted: %s\n", f)
		}
	}
	meta := EncryptionMetadata{Version: "1.0", Timestamp: time.Now().UTC(), FileCount: n, KeyHash: h.hash}
	b, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return n, err
	}
	return n, os.WriteFile(metaPath, append(b, '\n'), 0o644)
}

func decryptFiles(root string, files []string, h *keyHolder, verbose bool, out io.Writer) (int, error) {
	metaPath := filepath.Join(root, metadataName)
	b, err := os.ReadFile(metaPath)
	if err != nil {
		return 0, errors.New("no encryption metadata found; repository may not be encrypted")
	}
	var meta EncryptionMetadata
	if err := json.Unmarshal(b, &meta); err != nil {
		return 0, fmt.Errorf("reading metadata: %w", err)
	}
	if meta.KeyHash != h.hash {
		return 0, errors.New("key mismatch: wrong decryption key provided")
	}
	n := 0
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			return n, err
		}
		if !bytes.HasPrefix(data, magic) {
			continue
		}
		plain, err := h.open(data)
		if err != nil {
			return n, fmt.Errorf("%s: %w", f, err)
		}
		if err := rewrite(f, plain); err != nil {
			return n, fmt.Errorf("%s: %w", f, err)
		}
		n++
		if verbose {
			fmt.Fprintf(out, "Decrypted: %s\n", f)
		}
	}
	return n, os.Remove(metaPath)
}
