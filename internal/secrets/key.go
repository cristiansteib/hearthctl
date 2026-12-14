package secrets

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"

	"golang.org/x/sys/unix"

	"github.com/cristiansteib/hearthctl/internal/safefs"
)

// Data key locations (see docs/DESIGN.md "Storage").
const (
	// DataKeyName is the systemd credential name of the data key, and the
	// file name inside $CREDENTIALS_DIRECTORY and the credstore.
	DataKeyName = "hearthctl-data-key"
	// SealedDirName is the credstore below the config directory
	// (/etc/hearthctl/credstore.encrypted, root:root 0700).
	SealedDirName = "credstore.encrypted"
	// PlainKeyName is the fallback key file in the config directory
	// (/etc/hearthctl/data.key, hearthctl:hearthctl 0400), used when
	// systemd-creds is unavailable.
	PlainKeyName = "data.key"
)

// ErrNoDataKey: no data key exists (or none this process may read).
var ErrNoDataKey = errors.New("no data key: run `sudo hearthctl install` to create it")

// KeyFiles are the two on-disk forms of the data key.
type KeyFiles struct {
	Sealed string // systemd-creds credential (encrypted with the host key and/or TPM2)
	Plain  string // fallback: raw 32-byte key file
}

// KeyFilesIn returns the key files below configDir (/etc/hearthctl).
func KeyFilesIn(configDir string) KeyFiles {
	return KeyFiles{
		Sealed: filepath.Join(configDir, SealedDirName, DataKeyName),
		Plain:  filepath.Join(configDir, PlainKeyName),
	}
}

// KeyLoader finds the data key, in this order:
//
//  1. $CREDENTIALS_DIRECTORY/hearthctl-data-key (CredentialsDir): the daemon
//     under systemd (LoadCredentialEncrypted= or LoadCredential=; a tmpfs only
//     the service sees);
//  2. Files.Sealed, unsealed with Unseal (root: `systemd-creds decrypt`);
//  3. Files.Plain (the fallback key file);
//  4. with CreatePlain (development checkouts only), a new Files.Plain.
//
// Files are opened symlink-safe; with TrustedUIDs set, a key file owned by
// anyone else is refused (a group member could plant one in the
// group-writable /etc/hearthctl). A key that exists but cannot be read by
// this process is reported as a permission error (fs.ErrPermission).
type KeyLoader struct {
	Files          KeyFiles
	CredentialsDir string
	Unseal         func(sealed []byte) ([]byte, error)
	CreatePlain    bool
	TrustedUIDs    []int
}

var _ KeySource = (*KeyLoader)(nil)

func (l *KeyLoader) DataKey() ([]byte, error) {
	if l.CredentialsDir != "" {
		k, err := os.ReadFile(filepath.Join(l.CredentialsDir, DataKeyName))
		if err == nil {
			return checkKey(k, "$CREDENTIALS_DIRECTORY/"+DataKeyName)
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
	}
	var denied error
	if l.Files.Sealed != "" {
		sealed, err := l.readKeyFile(l.Files.Sealed)
		switch {
		case err == nil && l.Unseal != nil:
			k, err := l.Unseal(sealed)
			if err != nil {
				return nil, fmt.Errorf("unseal the data key %s: %w", l.Files.Sealed, err)
			}
			return checkKey(k, l.Files.Sealed)
		case err == nil:
			denied = fmt.Errorf("the data key %s is sealed with systemd-creds; only root or the daemon can use it: %w", l.Files.Sealed, fs.ErrPermission)
		case errors.Is(err, fs.ErrPermission):
			denied = fmt.Errorf("the data key is readable only by root and the daemon: %w", err)
		case !errors.Is(err, fs.ErrNotExist):
			return nil, err
		}
	}
	if l.Files.Plain != "" {
		k, err := l.readKeyFile(l.Files.Plain)
		switch {
		case err == nil:
			return checkKey(k, l.Files.Plain)
		case errors.Is(err, fs.ErrPermission):
			denied = fmt.Errorf("the data key is readable only by root and the daemon: %w", err)
		case !errors.Is(err, fs.ErrNotExist):
			return nil, err
		}
	}
	if denied != nil {
		return nil, denied
	}
	if l.CreatePlain && l.Files.Plain != "" {
		return l.createPlain()
	}
	return nil, ErrNoDataKey
}

func checkKey(k []byte, where string) ([]byte, error) {
	if len(k) != KeySize {
		clear(k)
		return nil, fmt.Errorf("data key %s: %w (got %d)", where, ErrBadKey, len(k))
	}
	return k, nil
}

// readKeyFile reads a small key file symlink-safe (its directory's parents
// are trusted, see safefs) and checks its owner against TrustedUIDs.
func (l *KeyLoader) readKeyFile(path string) ([]byte, error) {
	d, err := safefs.OpenDir(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	defer d.Close()
	f, err := d.OpenFile(filepath.Base(path), unix.O_RDONLY, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := safefs.Stat(f)
	if err != nil {
		return nil, err
	}
	if l.TrustedUIDs != nil && !slices.Contains(l.TrustedUIDs, info.UID) {
		return nil, &safefs.UnsafeError{Path: path, Reason: fmt.Sprintf("is owned by uid %d, expected root or the hearthctl user", info.UID)}
	}
	if info.Size > maxKeyFile {
		return nil, fmt.Errorf("%s is larger than %d bytes", path, maxKeyFile)
	}
	return io.ReadAll(io.LimitReader(f, maxKeyFile))
}

// maxKeyFile bounds key file reads (a sealed credential is a few hundred bytes).
const maxKeyFile = 64 << 10

// createPlain makes a new fallback key file (development only), never
// replacing one another process created meanwhile.
func (l *KeyLoader) createPlain() ([]byte, error) {
	dir := filepath.Dir(l.Files.Plain)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	d, err := safefs.OpenDir(dir)
	if err != nil {
		return nil, err
	}
	defer d.Close()
	k, err := NewDataKey()
	if err != nil {
		return nil, err
	}
	err = d.WriteFileExclusive(filepath.Base(l.Files.Plain), k, 0o400, nil)
	if errors.Is(err, fs.ErrExist) {
		clear(k)
		if k, err = l.readKeyFile(l.Files.Plain); err != nil {
			return nil, err
		}
		return checkKey(k, l.Files.Plain)
	}
	if err != nil {
		clear(k)
		return nil, err
	}
	return k, nil
}
