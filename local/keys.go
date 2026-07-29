package local

import (
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// Key material on disk (DESIGN.md §9.1). Five identities are distinguished in
// the full design; v0.0.x needs two of them:
//
//	user.key     the human identity's root key, one per installation
//	replica.key  this device's operation-signing key, one per workspace
//
// The endpoint key, the separable op-signing slot, and capability certificates
// arrive with the network and identity milestones. Keeping the *files* apart
// from the start matters even before anything verifies them, because merging
// them later would mean rotating a key that already signed history.

const (
	keysDirPerm = 0o700
	keyFilePerm = 0o600
)

// identity is one loaded ed25519 keypair.
type identity struct {
	priv ed25519.PrivateKey
	pub  ed25519.PublicKey
}

// loadOrCreateKey reads an ed25519 seed from path, generating and persisting
// one if the file does not exist. The file holds the 32-byte seed rather than
// the 64-byte expanded private key: the expansion is deterministic, and a seed
// is what every other tool expects to import.
func loadOrCreateKey(path string) (identity, error) {
	if err := os.MkdirAll(filepath.Dir(path), keysDirPerm); err != nil {
		return identity{}, fmt.Errorf("local: create key directory: %w", err)
	}

	seed, err := os.ReadFile(path)
	switch {
	case err == nil:
		if len(seed) != ed25519.SeedSize {
			return identity{}, fmt.Errorf(
				"local: key file %s is %d bytes, want %d — it is truncated or is not a key. "+
					"Restore it from your encrypted export; a lost replica key cannot be recovered "+
					"and the device must re-enroll",
				path, len(seed), ed25519.SeedSize)
		}
		if err := checkKeyPermissions(path); err != nil {
			return identity{}, err
		}
	case errors.Is(err, fs.ErrNotExist):
		seed = make([]byte, ed25519.SeedSize)
		if _, err := rand.Read(seed); err != nil {
			return identity{}, fmt.Errorf("local: generate key: %w", err)
		}
		if err := writeFileAtomic(path, seed, keyFilePerm); err != nil {
			return identity{}, fmt.Errorf("local: write key %s: %w", path, err)
		}
	default:
		return identity{}, fmt.Errorf("local: read key %s: %w", path, err)
	}

	priv := ed25519.NewKeyFromSeed(seed)
	return identity{priv: priv, pub: priv.Public().(ed25519.PublicKey)}, nil
}

// checkKeyPermissions refuses a world- or group-readable private key. This is
// a hard error rather than a warning: a readable replica key is a device
// identity anyone on the machine can assume, and silently continuing would
// make the signature on every future operation meaningless.
func checkKeyPermissions(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("local: stat key %s: %w", path, err)
	}
	if mode := info.Mode().Perm(); mode&0o077 != 0 {
		return fmt.Errorf(
			"local: key file %s has mode %04o and is readable by other accounts. "+
				"Run: chmod 600 %s", path, mode, path)
	}
	return nil
}

func (i identity) replicaID() ReplicaID {
	var r ReplicaID
	copy(r[:], i.pub)
	return r
}

func (i identity) userID() UserID {
	var u UserID
	copy(u[:], i.pub)
	return u
}

// writeFileAtomic writes through a temporary file in the same directory and
// renames it into place, so a crash mid-write leaves either the old content or
// the new one — never a half-written key or a half-written index.
func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp) // no-op once the rename succeeds

	if err := f.Chmod(perm); err != nil {
		f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	// fsync before rename: rename is atomic with respect to the directory
	// entry, but not with respect to the file's contents reaching the disk.
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	return syncDir(dir)
}

// syncDir flushes the directory entry, without which the rename above can be
// lost across a power failure even though the file's contents survived.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	// Directory fsync is not supported on every filesystem; a failure here is
	// not worth failing the write over, because the rename itself has already
	// succeeded in the page cache.
	_ = d.Sync()
	return nil
}
