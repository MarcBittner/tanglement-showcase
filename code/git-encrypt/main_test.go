package main

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
)

func pemBytes(t *testing.T, typ string, der []byte) []byte {
	t.Helper()
	return pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: der})
}

func keyFixtures(t *testing.T) map[string][]byte {
	t.Helper()
	rk, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	ek, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ecDER, err := x509.MarshalECPrivateKey(ek)
	if err != nil {
		t.Fatal(err)
	}
	_, edk, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	blk, err := ssh.MarshalPrivateKey(edk, "")
	if err != nil {
		t.Fatal(err)
	}
	blkEC, err := ssh.MarshalPrivateKey(ek, "")
	if err != nil {
		t.Fatal(err)
	}
	return map[string][]byte{
		"rsa-pem":         pemBytes(t, "RSA PRIVATE KEY", x509.MarshalPKCS1PrivateKey(rk)),
		"ec-pem":          pemBytes(t, "EC PRIVATE KEY", ecDER),
		"ed25519-openssh": pem.EncodeToMemory(blk),
		"ecdsa-openssh":   pem.EncodeToMemory(blkEC),
	}
}

func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func inDir(t *testing.T, dir string) {
	t.Helper()
	old, _ := os.Getwd()
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chdir(old) })
}

func write(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestRoundTripAllKeyTypes(t *testing.T) {
	for name, keyData := range keyFixtures(t) {
		t.Run(name, func(t *testing.T) {
			base := t.TempDir()
			repo := filepath.Join(base, "repo")
			sibling := filepath.Join(base, "sibling")
			big := bytes.Repeat([]byte("0123456789abcdef"), 4096)
			write(t, filepath.Join(repo, "a.txt"), []byte("secret a\n"))
			write(t, filepath.Join(repo, "sub", "b.bin"), big)
			write(t, filepath.Join(repo, "untracked.txt"), []byte("not tracked\n"))
			write(t, filepath.Join(sibling, "other.txt"), []byte("outside\n"))
			keyPath := filepath.Join(base, "key")
			write(t, keyPath, keyData)

			git(t, repo, "init", "-q")
			git(t, repo, "add", "a.txt", "sub/b.bin")
			inDir(t, repo)

			var out, errb bytes.Buffer
			if err := run([]string{"--key", keyPath, "--operation", "encrypt"}, &out, &errb); err != nil {
				t.Fatalf("encrypt: %v", err)
			}
			enc, _ := os.ReadFile(filepath.Join(repo, "a.txt"))
			if !bytes.HasPrefix(enc, magic) || bytes.Contains(enc, []byte("secret a")) {
				t.Fatal("a.txt not encrypted")
			}
			if got, _ := os.ReadFile(filepath.Join(repo, "untracked.txt")); string(got) != "not tracked\n" {
				t.Fatal("untracked file was modified")
			}
			if got, _ := os.ReadFile(filepath.Join(sibling, "other.txt")); string(got) != "outside\n" {
				t.Fatal("file outside the repo was modified")
			}

			if err := run([]string{"--key", keyPath, "--operation", "decrypt"}, &out, &errb); err != nil {
				t.Fatalf("decrypt: %v", err)
			}
			if got, _ := os.ReadFile(filepath.Join(repo, "a.txt")); string(got) != "secret a\n" {
				t.Fatalf("a.txt = %q", got)
			}
			if got, _ := os.ReadFile(filepath.Join(repo, "sub", "b.bin")); !bytes.Equal(got, big) {
				t.Fatal("b.bin differs after round trip")
			}
			if _, err := os.Stat(filepath.Join(repo, metadataName)); !os.IsNotExist(err) {
				t.Fatal("metadata file left behind")
			}
		})
	}
}

func TestExplicitPathListOnlyTouchesNamedFiles(t *testing.T) {
	keys := keyFixtures(t)
	base := t.TempDir()
	repo := filepath.Join(base, "repo")
	write(t, filepath.Join(repo, "a.txt"), []byte("a\n"))
	write(t, filepath.Join(repo, "b.txt"), []byte("b\n"))
	keyPath := filepath.Join(base, "key")
	write(t, keyPath, keys["ed25519-openssh"])
	git(t, repo, "init", "-q")
	git(t, repo, "add", ".")
	inDir(t, repo)

	var out, errb bytes.Buffer
	if err := run([]string{"--key", keyPath, "--operation", "encrypt", "a.txt"}, &out, &errb); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(filepath.Join(repo, "b.txt")); string(got) != "b\n" {
		t.Fatal("b.txt should be untouched")
	}
	if got, _ := os.ReadFile(filepath.Join(repo, "a.txt")); !bytes.HasPrefix(got, magic) {
		t.Fatal("a.txt should be encrypted")
	}
}

func TestRefusesOutsideRepoAndNonRoot(t *testing.T) {
	keys := keyFixtures(t)
	base := t.TempDir()
	keyPath := filepath.Join(base, "key")
	write(t, keyPath, keys["ec-pem"])
	write(t, filepath.Join(base, "plain", "x.txt"), []byte("x\n"))

	var out, errb bytes.Buffer
	inDir(t, filepath.Join(base, "plain"))
	err := run([]string{"--key", keyPath, "--operation", "encrypt"}, &out, &errb)
	if err == nil || !strings.Contains(err.Error(), "not inside a git repository") {
		t.Fatalf("expected refusal outside a repo, got %v", err)
	}
	if got, _ := os.ReadFile(filepath.Join(base, "plain", "x.txt")); string(got) != "x\n" {
		t.Fatal("file modified despite refusal")
	}

	repo := filepath.Join(base, "repo")
	write(t, filepath.Join(repo, "sub", "y.txt"), []byte("y\n"))
	git(t, repo, "init", "-q")
	git(t, repo, "add", ".")
	inDir(t, filepath.Join(repo, "sub"))
	err = run([]string{"--key", keyPath, "--operation", "encrypt"}, &out, &errb)
	if err == nil || !strings.Contains(err.Error(), "repository root") {
		t.Fatalf("expected refusal below the root, got %v", err)
	}
}

func TestWrongKeyIsRejected(t *testing.T) {
	keys := keyFixtures(t)
	base := t.TempDir()
	repo := filepath.Join(base, "repo")
	write(t, filepath.Join(repo, "a.txt"), []byte("a\n"))
	k1, k2 := filepath.Join(base, "k1"), filepath.Join(base, "k2")
	write(t, k1, keys["ec-pem"])
	write(t, k2, keys["ed25519-openssh"])
	git(t, repo, "init", "-q")
	git(t, repo, "add", ".")
	inDir(t, repo)

	var out, errb bytes.Buffer
	if err := run([]string{"--key", k1, "--operation", "encrypt"}, &out, &errb); err != nil {
		t.Fatal(err)
	}
	err := run([]string{"--key", k2, "--operation", "decrypt"}, &out, &errb)
	if err == nil || !strings.Contains(err.Error(), "key mismatch") {
		t.Fatalf("expected key mismatch, got %v", err)
	}
}
