package secrets

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/cristiansteib/hearthctl/internal/safefs"
)

// SourceFile is Info.Source for a secret stored in the encrypted store.
const SourceFile = "file"

// validName prevents path traversal: names are plain [a-z0-9-] file names.
var validName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)

// ErrInvalidName is returned for names outside [a-z0-9-].
var ErrInvalidName = errors.New("invalid secret name (want lowercase letters, digits, '-')")

// maxSecretFile bounds what Get reads (tokens are tiny; base64 + JSON overhead).
const maxSecretFile = 64 << 10

// KeySource yields the data key. Each call returns a fresh copy that the
// caller zeroes (clear) after use.
type KeySource interface {
	DataKey() ([]byte, error)
}

// KeyFunc adapts a function to KeySource.
type KeyFunc func() ([]byte, error)

func (f KeyFunc) DataKey() ([]byte, error) { return f() }

// StaticKey is a KeySource holding key in memory (tests, rotation).
func StaticKey(key []byte) KeySource {
	k := bytes.Clone(key)
	return KeyFunc(func() ([]byte, error) { return bytes.Clone(k), nil })
}

// EncryptedStore stores each secret as <dir>/<name>.enc (0600, dir 0700),
// encrypted with the data key from keys (see envelope.go).
//
// The directory is opened without following a symlink and every file is
// opened relative to it with O_NOFOLLOW (safefs), so root (the `auth`
// fallback when the daemon is down, `auth rotate-key`) never reads, writes or
// chowns through a link the daemon user planted. The directory's parent must
// not be writable by anyone less trusted than the caller.
type EncryptedStore struct {
	dir  string
	keys KeySource
	fix  func(*os.File) error
}

var _ Store = (*EncryptedStore)(nil)

// NewEncryptedStore returns the store for dir. keys may be nil for
// metadata-only use (Stat, List, Delete); Get and Put then fail.
func NewEncryptedStore(dir string, keys KeySource) *EncryptedStore {
	return &EncryptedStore{dir: dir, keys: keys}
}

// WithFix returns a copy of s that calls fix on the open directory and on
// every file it writes, before it is renamed into place (root uses it to
// fchown them to the service user).
func (s *EncryptedStore) WithFix(fix func(*os.File) error) *EncryptedStore {
	c := *s
	c.fix = fix
	return &c
}

// Dir is the store's directory.
func (s *EncryptedStore) Dir() string { return s.dir }

func fileName(name string) string { return name + FileSuffix }

// openDir opens the secrets directory; with create it is made (0700, and its
// missing parents 0700) when absent.
func (s *EncryptedStore) openDir(create bool) (*safefs.Dir, error) {
	d, err := safefs.OpenDir(s.dir)
	if err == nil || !create || !errors.Is(err, fs.ErrNotExist) {
		return d, err
	}
	parent := filepath.Dir(filepath.Clean(s.dir))
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return nil, err
	}
	p, err := safefs.OpenDir(parent)
	if err != nil {
		return nil, err
	}
	defer p.Close()
	d, _, err = p.MkdirOpen(filepath.Base(filepath.Clean(s.dir)), 0o700)
	return d, err
}

func checkName(name string) error {
	if !validName.MatchString(name) {
		return fmt.Errorf("%w: %q", ErrInvalidName, name)
	}
	return nil
}

func (s *EncryptedStore) key() ([]byte, error) {
	if s.keys == nil {
		return nil, ErrNoDataKey
	}
	return s.keys.DataKey()
}

// Get decrypts the secret and returns it with trailing newlines trimmed.
func (s *EncryptedStore) Get(name string) ([]byte, error) {
	if err := checkName(name); err != nil {
		return nil, err
	}
	d, err := s.openDir(false)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	data, err := d.ReadFile(fileName(name), maxSecretFile)
	d.Close()
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	key, err := s.key()
	if err != nil {
		return nil, err
	}
	defer clear(key)
	pt, err := Open(key, name, data)
	if err != nil {
		if errors.Is(err, ErrWrongKey) {
			return nil, fmt.Errorf("secret %q: %w; if `hearthctl auth rotate-key` was interrupted, run it again", name, err)
		}
		return nil, fmt.Errorf("secret %q: %w", name, err)
	}
	trimmed := bytes.TrimRight(pt, "\r\n")
	out := bytes.Clone(trimmed)
	clear(pt)
	return out, nil
}

// Put encrypts value and writes it atomically (exclusive temp + fsync +
// rename + dir fsync) with mode 0600, creating the directory with 0700 and
// tightening it if it is looser.
func (s *EncryptedStore) Put(name string, value []byte) error {
	if err := checkName(name); err != nil {
		return err
	}
	key, err := s.key()
	if err != nil {
		return err
	}
	sealed, err := Seal(key, name, value)
	clear(key)
	if err != nil {
		return err
	}
	d, err := s.openDir(true)
	if err != nil {
		return err
	}
	defer d.Close()
	if err := s.tighten(d); err != nil {
		return err
	}
	return d.WriteFile(fileName(name), sealed, 0o600, s.fix)
}

func (s *EncryptedStore) tighten(d *safefs.Dir) error {
	info, err := d.Stat()
	if err != nil {
		return err
	}
	if info.Mode.Perm()&0o077 != 0 {
		if err := d.Chmod(0o700); err != nil {
			return err
		}
	}
	if s.fix != nil {
		return s.fix(d.File())
	}
	return nil
}

// Delete removes the secret.
func (s *EncryptedStore) Delete(name string) error {
	if err := checkName(name); err != nil {
		return err
	}
	d, err := s.openDir(false)
	if err == nil {
		err = d.Remove(fileName(name))
		if err == nil {
			_ = d.Sync()
		}
		d.Close()
	}
	if errors.Is(err, fs.ErrNotExist) {
		return ErrNotFound
	}
	return err
}

func (s *EncryptedStore) Stat(name string) (Info, error) {
	if err := checkName(name); err != nil {
		return Info{}, err
	}
	d, err := s.openDir(false)
	if errors.Is(err, fs.ErrNotExist) {
		return Info{}, ErrNotFound
	}
	if err != nil {
		return Info{}, err
	}
	defer d.Close()
	return s.statIn(d, name)
}

func (s *EncryptedStore) statIn(d *safefs.Dir, name string) (Info, error) {
	fi, err := d.Lstat(fileName(name))
	if errors.Is(err, fs.ErrNotExist) {
		return Info{}, ErrNotFound
	}
	if err != nil {
		return Info{}, err
	}
	p := filepath.Join(s.dir, fileName(name))
	if !fi.IsRegular() {
		return Info{}, &safefs.UnsafeError{Path: p, Reason: "is not a regular file"}
	}
	return Info{Name: name, Source: SourceFile, Path: p, Modified: fi.ModTime}, nil
}

// secretNames returns the names of the <name>.enc files in d, sorted.
func secretNames(d *safefs.Dir) ([]string, error) {
	files, err := d.Names()
	if err != nil {
		return nil, err
	}
	var out []string
	for _, f := range files {
		if n, ok := strings.CutSuffix(f, FileSuffix); ok && validName.MatchString(n) {
			out = append(out, n)
		}
	}
	slices.Sort(out)
	return out, nil
}

// List returns all secrets sorted by name.
func (s *EncryptedStore) List() ([]Info, error) {
	d, err := s.openDir(false)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer d.Close()
	names, err := secretNames(d)
	if err != nil {
		return nil, err
	}
	var out []Info
	for _, n := range names {
		if info, err := s.statIn(d, n); err == nil {
			out = append(out, info)
		}
	}
	return out, nil
}

// Reencrypt re-encrypts every secret under newKey (key rotation). Each file
// is decrypted with the key in keys whose KeyID matches its envelope, so a
// directory left half-rotated by an interrupted run is handled too.
//
// It is all-or-nothing up to the commit point: every new envelope is first
// written to a temp file in the same directory (fchmod 0600, fix, fsync);
// any failure removes them and leaves the store untouched. Then each temp
// file is renamed over its secret and the directory is fsynced. Leftover temp
// files of an earlier interrupted write are removed first. Writers must be
// stopped meanwhile (rotate-key stops the daemon). It returns the number of
// secrets re-encrypted.
func (s *EncryptedStore) Reencrypt(keys [][]byte, newKey []byte) (int, error) {
	if len(newKey) != KeySize {
		return 0, ErrBadKey
	}
	d, err := s.openDir(false)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	defer d.Close()
	all, err := d.Names()
	if err != nil {
		return 0, err
	}
	for _, f := range all {
		if strings.HasPrefix(f, ".") && strings.Contains(f, ".tmp-") {
			if err := d.Remove(f); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return 0, err
			}
		}
	}
	names, err := secretNames(d)
	if err != nil {
		return 0, err
	}
	byID := map[string][]byte{}
	for _, k := range keys {
		byID[KeyID(k)] = k
	}
	type staged struct{ name, tmp string }
	var temps []staged
	cleanup := func() {
		for _, t := range temps {
			_ = d.Remove(t.tmp)
		}
	}
	for _, n := range names {
		if err := s.stage(d, n, byID, newKey, func(tmp string) { temps = append(temps, staged{n, tmp}) }); err != nil {
			cleanup()
			return 0, err
		}
	}
	for i, t := range temps {
		if err := d.Rename(t.tmp, d, fileName(t.name)); err != nil {
			for _, r := range temps[i:] {
				_ = d.Remove(r.tmp)
			}
			_ = d.Sync()
			return i, fmt.Errorf("re-encrypt: %d of %d secrets switched to the new key before: %w", i, len(temps), err)
		}
	}
	return len(temps), d.Sync()
}

// stage decrypts secret n with its key and writes it, sealed under newKey,
// to a durable temp file in d (reported through add before anything else can
// fail, so the caller can always clean it up).
func (s *EncryptedStore) stage(d *safefs.Dir, n string, byID map[string][]byte, newKey []byte, add func(tmp string)) error {
	data, err := d.ReadFile(fileName(n), maxSecretFile)
	if err != nil {
		return err
	}
	kid, err := EnvelopeKeyID(data)
	if err != nil {
		return fmt.Errorf("secret %q: %w", n, err)
	}
	key, ok := byID[kid]
	if !ok {
		return fmt.Errorf("secret %q: %w (key id %s); it cannot be recovered: remove it and store it again", n, ErrWrongKey, kid)
	}
	pt, err := Open(key, n, data)
	if err != nil {
		return fmt.Errorf("secret %q: %w", n, err)
	}
	sealed, err := Seal(newKey, n, pt)
	clear(pt)
	if err != nil {
		return err
	}
	f, tmp, err := d.CreateTemp(fileName(n), 0o600)
	if err != nil {
		return err
	}
	add(tmp)
	_, err = f.Write(sealed)
	if err == nil {
		err = f.Chmod(0o600)
	}
	if err == nil && s.fix != nil {
		err = s.fix(f)
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}
