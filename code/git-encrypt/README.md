# git-encrypt

A Go CLI from **Tanglement.ai** for key-based encryption of the tracked files in a git working tree. Encryption is AES-256-GCM; the data key comes from ECDH (ECDSA and Ed25519 keys) or is wrapped with RSA-OAEP (RSA keys). Each file carries a small self-describing header.

Part of the [Tanglement.ai showcase](../../).

## Keys
Standard `ssh-keygen` keys work as they are (OpenSSH format), as do PEM keys. Supported types: RSA, ECDSA, Ed25519. Passphrase-protected keys are not supported.

```bash
ssh-keygen -t ed25519 -N "" -f ./demo-key
```

## Safety
- Run it from the **root of a git repository**; it refuses anywhere else.
- It only rewrites **tracked files** (`git ls-files`). Untracked files and anything outside the repository are never touched. Pass explicit paths to narrow it further.
- It rewrites files in place. Commit or back up first.

## Build, test, run
```bash
go build -o git-encrypt .
go test ./...

cd /path/to/repo
git-encrypt --key ~/demo-key --operation encrypt            # all tracked files
git-encrypt --key ~/demo-key --operation encrypt path/a.txt # named tracked files only
git-encrypt --key ~/demo-key --operation decrypt
```

`encrypt` writes `.encrypted_metadata.json` (key fingerprint, file count); `decrypt` checks the fingerprint, restores the files and removes it. The tests cover a round trip for RSA, ECDSA and Ed25519 keys, refusal outside a repo root, and untracked files staying untouched.

Dependency: `golang.org/x/crypto/ssh` for OpenSSH key parsing; everything else is the standard library.
