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

const (
	SourceFile              = "file"
	SourceSystemdCredential = "systemd-credential"
)

// validName prevents path traversal: names are plain [a-z0-9-] file names.
var validName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)

// ErrInvalidName is returned for names outside [a-z0-9-].
var ErrInvalidName = errors.New("invalid secret name (want lowercase letters, digits, '-')")

// maxSecretSize bounds what Get reads (tokens are tiny).
const maxSecretSize = 64 << 10

// FileStore stores each secret as <dir>/<name> (0600, dir 0700). Reads check
// $CREDENTIALS_DIRECTORY (systemd LoadCredential=) first; those are read-only.
//
// The directory is opened without following a symlink and every file is
// opened relative to it with O_NOFOLLOW (safefs), so root (the `auth`
// fallback when the daemon is down) never reads, writes or chowns through a
// link the daemon user planted. The directory's parent must not be writable
// by anyone less trusted than the caller.
type FileStore struct {
	dir string
	fix func(*os.File) error
}

var _ Store = (*FileStore)(nil)

func NewFileStore(dir string) *FileStore { return &FileStore{dir: dir} }

// WithFix returns a copy of s that calls fix on the open directory and on
// every file Put writes, before it is renamed into place (root uses it to
// fchown them to the service user).
func (s *FileStore) WithFix(fix func(*os.File) error) *FileStore {
	c := *s
	c.fix = fix
	return &c
}

// openDir opens the secrets directory; with create it is made (0700, and its
// missing parents 0700) when absent.
func (s *FileStore) openDir(create bool) (*safefs.Dir, error) {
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

// ErrReadOnly is returned (wrapped) when a secret cannot be written because
// it is provided by systemd LoadCredential=.
var ErrReadOnly = errors.New("secret is provided by systemd LoadCredential=")

// credPath returns the systemd credential path for name if it exists.
func credPath(name string) (string, fs.FileInfo, bool) {
	d := os.Getenv("CREDENTIALS_DIRECTORY")
	if d == "" {
		return "", nil, false
	}
	p := filepath.Join(d, name)
	fi, err := os.Stat(p)
	if err != nil || !fi.Mode().IsRegular() {
		return "", nil, false
	}
	return p, fi, true
}

// Get returns the secret value with trailing newlines trimmed (files written
// by hand or by `echo` usually end with one).
func (s *FileStore) Get(name string) ([]byte, error) {
	if err := checkName(name); err != nil {
		return nil, err
	}
	var b []byte
	var err error
	if cp, _, ok := credPath(name); ok {
		b, err = os.ReadFile(cp)
	} else {
		var d *safefs.Dir
		if d, err = s.openDir(false); err == nil {
			b, err = d.ReadFile(name, maxSecretSize)
			d.Close()
		}
	}
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return bytes.TrimRight(b, "\r\n"), nil
}

// Put writes atomically (exclusive temp + fsync + rename) with mode 0600,
// creating the directory with 0700 and tightening it if it is looser.
func (s *FileStore) Put(name string, value []byte) error {
	if err := checkName(name); err != nil {
		return err
	}
	if _, _, ok := credPath(name); ok {
		return fmt.Errorf("%w: %q; change it there", ErrReadOnly, name)
	}
	d, err := s.openDir(true)
	if err != nil {
		return err
	}
	defer d.Close()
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
		if err := s.fix(d.File()); err != nil {
			return err
		}
	}
	return d.WriteFile(name, value, 0o600, s.fix)
}

// Delete removes the file-backed secret. Systemd credentials cannot be
// deleted from here.
func (s *FileStore) Delete(name string) error {
	if err := checkName(name); err != nil {
		return err
	}
	d, err := s.openDir(false)
	if err == nil {
		err = d.Remove(name)
		d.Close()
	}
	if errors.Is(err, fs.ErrNotExist) {
		if _, _, ok := credPath(name); ok {
			return fmt.Errorf("secret %q is a systemd credential (LoadCredential=); remove it from the unit instead", name)
		}
		return ErrNotFound
	}
	return err
}

func (s *FileStore) Stat(name string) (Info, error) {
	if err := checkName(name); err != nil {
		return Info{}, err
	}
	if p, fi, ok := credPath(name); ok {
		return Info{Name: name, Source: SourceSystemdCredential, Path: p, Modified: fi.ModTime()}, nil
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

func (s *FileStore) statIn(d *safefs.Dir, name string) (Info, error) {
	fi, err := d.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return Info{}, ErrNotFound
	}
	if err != nil {
		return Info{}, err
	}
	p := filepath.Join(s.dir, name)
	if !fi.IsRegular() {
		return Info{}, &safefs.UnsafeError{Path: p, Reason: "is not a regular file"}
	}
	return Info{Name: name, Source: SourceFile, Path: p, Modified: fi.ModTime}, nil
}

// List returns all secrets sorted by name; a systemd credential shadows a
// file of the same name (as in Get).
func (s *FileStore) List() ([]Info, error) {
	seen := map[string]bool{}
	var out []Info
	add := func(n string, stat func(string) (Info, error)) {
		if seen[n] || strings.HasPrefix(n, ".") || !validName.MatchString(n) {
			return
		}
		if info, err := stat(n); err == nil {
			seen[n] = true
			out = append(out, info)
		}
	}
	if cd := os.Getenv("CREDENTIALS_DIRECTORY"); cd != "" {
		ents, err := os.ReadDir(cd)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		for _, e := range ents {
			if e.Type().IsRegular() {
				add(e.Name(), s.Stat)
			}
		}
	}
	d, err := s.openDir(false)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return nil, err
	default:
		defer d.Close()
		names, err := d.Names()
		if err != nil {
			return nil, err
		}
		for _, n := range names {
			add(n, func(n string) (Info, error) { return s.statIn(d, n) })
		}
	}
	slices.SortFunc(out, func(a, b Info) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}
