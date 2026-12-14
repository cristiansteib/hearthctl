// Package safefs holds symlink-safe filesystem primitives for code that runs
// as root on paths inside directories that a less privileged user can write
// (the daemon user, or members of the hearthctl group).
//
// Every entry is opened relative to an already open directory, never by a
// path that is resolved again later: directories with O_NOFOLLOW|O_DIRECTORY,
// files with O_NOFOLLOW|O_NONBLOCK (a planted FIFO cannot block us). After
// opening, the type (and, for files, a link count of 1, so a hard link to a
// foreign file is refused) is checked on the descriptor, and chmod/chown go
// through the descriptor. A symlink or an unexpected file is reported as an
// error wrapping ErrUnsafe instead of being "fixed".
//
// OpenDir trusts every component of its path except the last one: call it
// only on paths whose parents are owned by root (like /etc or /var/lib).
package safefs

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/cristiansteib/hearthctl/internal/jsonc"
)

// ErrUnsafe marks a symlink, a file of an unexpected type, owner or link
// count, found where root expected one of hearthctl's own files.
var ErrUnsafe = errors.New("unsafe filesystem entry")

// MaxSmallFile bounds reads of hearthctl's own small state, marker and
// credential files.
const MaxSmallFile = 64 << 10

// ErrLocked is returned by Lock when another process holds the lock.
var ErrLocked = errors.New("locked by another process")

// UnsafeError describes what was found at Path.
type UnsafeError struct {
	Path   string
	Reason string
}

func (e *UnsafeError) Error() string        { return e.Path + ": " + e.Reason }
func (e *UnsafeError) Is(target error) bool { return target == ErrUnsafe }

func unsafeErr(path, format string, a ...any) error {
	return &UnsafeError{Path: path, Reason: fmt.Sprintf(format, a...)}
}

// Info is the result of a stat on a descriptor or a no-follow stat.
type Info struct {
	Name    string
	Mode    fs.FileMode
	UID     int
	GID     int
	Nlink   uint64
	Size    int64
	ModTime time.Time
}

func (i Info) IsDir() bool     { return i.Mode.IsDir() }
func (i Info) IsRegular() bool { return i.Mode.IsRegular() }

func infoFrom(name string, st *unix.Stat_t) Info {
	m := fs.FileMode(st.Mode & 0o777)
	switch st.Mode & unix.S_IFMT {
	case unix.S_IFDIR:
		m |= fs.ModeDir
	case unix.S_IFLNK:
		m |= fs.ModeSymlink
	case unix.S_IFIFO:
		m |= fs.ModeNamedPipe
	case unix.S_IFSOCK:
		m |= fs.ModeSocket
	case unix.S_IFCHR:
		m |= fs.ModeDevice | fs.ModeCharDevice
	case unix.S_IFBLK:
		m |= fs.ModeDevice
	}
	if st.Mode&unix.S_ISUID != 0 {
		m |= fs.ModeSetuid
	}
	if st.Mode&unix.S_ISGID != 0 {
		m |= fs.ModeSetgid
	}
	if st.Mode&unix.S_ISVTX != 0 {
		m |= fs.ModeSticky
	}
	return Info{
		Name: name, Mode: m, UID: int(st.Uid), GID: int(st.Gid), Nlink: uint64(st.Nlink), Size: st.Size,
		ModTime: time.Unix(int64(st.Mtim.Sec), int64(st.Mtim.Nsec)),
	}
}

func kind(m fs.FileMode) string {
	switch {
	case m&fs.ModeSymlink != 0:
		return "a symbolic link"
	case m.IsDir():
		return "a directory"
	case m.IsRegular():
		return "a regular file"
	case m&fs.ModeNamedPipe != 0:
		return "a named pipe"
	case m&fs.ModeSocket != 0:
		return "a socket"
	case m&fs.ModeDevice != 0:
		return "a device"
	}
	return "an unknown file type"
}

// Stat returns Info for an open file (fstat).
func Stat(f *os.File) (Info, error) {
	var st unix.Stat_t
	if err := control(f, func(fd int) error { return unix.Fstat(fd, &st) }); err != nil {
		return Info{}, &fs.PathError{Op: "fstat", Path: f.Name(), Err: err}
	}
	return infoFrom(filepath.Base(f.Name()), &st), nil
}

func control(f *os.File, fn func(fd int) error) error {
	rc, err := f.SyscallConn()
	if err != nil {
		return err
	}
	var ferr error
	if err := rc.Control(func(fd uintptr) { ferr = fn(int(fd)) }); err != nil {
		return err
	}
	return ferr
}

// Dir is a directory opened without following a symlink.
type Dir struct{ f *os.File }

// OpenDir opens path, which must be a directory and not a symlink. Its parent
// components are trusted (see the package doc).
func OpenDir(path string) (*Dir, error) {
	path = filepath.Clean(path)
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, openErr(path, err, true)
	}
	return &Dir{f: os.NewFile(uintptr(fd), path)}, nil
}

func openErr(path string, err error, dir bool) error {
	switch {
	case errors.Is(err, unix.ELOOP):
		return unsafeErr(path, "is a symbolic link")
	case dir && errors.Is(err, unix.ENOTDIR):
		return unsafeErr(path, "is not a directory")
	case errors.Is(err, unix.ENXIO):
		return unsafeErr(path, "is not a regular file")
	}
	return &fs.PathError{Op: "open", Path: path, Err: err}
}

// Name is the path the directory was opened as.
func (d *Dir) Name() string { return d.f.Name() }

// File is the directory's *os.File (for fchmod/fchown through hooks).
func (d *Dir) File() *os.File { return d.f }

func (d *Dir) Close() error { return d.f.Close() }

// Stat returns Info for the directory itself.
func (d *Dir) Stat() (Info, error) { return Stat(d.f) }

// Chmod changes the directory's mode (including setgid) through its descriptor.
func (d *Dir) Chmod(mode fs.FileMode) error { return d.f.Chmod(mode) }

// Chown changes the directory's owner through its descriptor.
func (d *Dir) Chown(uid, gid int) error { return d.f.Chown(uid, gid) }

// Sync flushes the directory (makes renames in it durable).
func (d *Dir) Sync() error { return d.f.Sync() }

func (d *Dir) path(name string) string { return filepath.Join(d.f.Name(), name) }

func (d *Dir) fd(fn func(fd int) error) error { return control(d.f, fn) }

func checkName(name string) error {
	if name == "" || name == "." || name == ".." || strings.ContainsRune(name, '/') {
		return fmt.Errorf("invalid file name %q", name)
	}
	return nil
}

// Lstat stats name without following a symlink.
func (d *Dir) Lstat(name string) (Info, error) {
	if err := checkName(name); err != nil {
		return Info{}, err
	}
	var st unix.Stat_t
	err := d.fd(func(fd int) error { return unix.Fstatat(fd, name, &st, unix.AT_SYMLINK_NOFOLLOW) })
	if err != nil {
		return Info{}, &fs.PathError{Op: "lstat", Path: d.path(name), Err: err}
	}
	return infoFrom(name, &st), nil
}

// OpenDir opens the subdirectory name; a symlink or non-directory is refused.
func (d *Dir) OpenDir(name string) (*Dir, error) {
	if err := checkName(name); err != nil {
		return nil, err
	}
	var nfd int
	err := d.fd(func(fd int) (err error) {
		nfd, err = unix.Openat(fd, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		return err
	})
	if err != nil {
		return nil, openErr(d.path(name), err, true)
	}
	return &Dir{f: os.NewFile(uintptr(nfd), d.path(name))}, nil
}

// MkdirOpen opens the subdirectory name, creating it with perm (subject to
// umask; callers fix the mode with Chmod) when missing. created reports
// whether it was made by this call.
func (d *Dir) MkdirOpen(name string, perm fs.FileMode) (sub *Dir, created bool, err error) {
	if err := checkName(name); err != nil {
		return nil, false, err
	}
	err = d.fd(func(fd int) error { return unix.Mkdirat(fd, name, uint32(perm.Perm())) })
	switch {
	case err == nil:
		created = true
	case errors.Is(err, unix.EEXIST):
	default:
		return nil, false, &fs.PathError{Op: "mkdir", Path: d.path(name), Err: err}
	}
	sub, err = d.OpenDir(name)
	return sub, created, err
}

// OpenFile opens name (flag as for os.OpenFile; O_NOFOLLOW, O_NONBLOCK and
// O_CLOEXEC are added). The result must be a regular file with exactly one
// link; anything else is closed and refused with ErrUnsafe.
func (d *Dir) OpenFile(name string, flag int, perm fs.FileMode) (*os.File, error) {
	if err := checkName(name); err != nil {
		return nil, err
	}
	p := d.path(name)
	var nfd int
	err := d.fd(func(fd int) (err error) {
		nfd, err = unix.Openat(fd, name, flag|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, uint32(perm.Perm()))
		return err
	})
	if err != nil {
		return nil, openErr(p, err, false)
	}
	var st unix.Stat_t
	if err := unix.Fstat(nfd, &st); err != nil {
		unix.Close(nfd)
		return nil, &fs.PathError{Op: "fstat", Path: p, Err: err}
	}
	if info := infoFrom(name, &st); !info.IsRegular() {
		unix.Close(nfd)
		return nil, unsafeErr(p, "is %s, expected a regular file", kind(info.Mode))
	} else if info.Nlink != 1 {
		unix.Close(nfd)
		return nil, unsafeErr(p, "has %d hard links, expected 1", info.Nlink)
	}
	if err := unix.SetNonblock(nfd, false); err != nil {
		unix.Close(nfd)
		return nil, err
	}
	return os.NewFile(uintptr(nfd), p), nil
}

// ReadFile reads the regular file name, refusing files larger than limit.
func (d *Dir) ReadFile(name string, limit int64) ([]byte, error) {
	f, err := d.OpenFile(name, unix.O_RDONLY, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := Stat(f)
	if err != nil {
		return nil, err
	}
	if info.Size > limit {
		return nil, fmt.Errorf("%s is larger than %d bytes", f.Name(), limit)
	}
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("%s is larger than %d bytes", f.Name(), limit)
	}
	return b, nil
}

// CreateTemp creates a new file ".<prefix>.tmp-<random>" exclusively.
func (d *Dir) CreateTemp(prefix string, perm fs.FileMode) (*os.File, string, error) {
	for range 10 {
		var rnd [8]byte
		_, _ = rand.Read(rnd[:])
		name := "." + prefix + ".tmp-" + hex.EncodeToString(rnd[:])
		f, err := d.OpenFile(name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL, perm)
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		return f, name, err
	}
	return nil, "", fmt.Errorf("cannot create a temp file in %s", d.Name())
}

// WriteFile atomically replaces name with data: exclusive temp file, write,
// fchmod perm, the optional fix hook (e.g. fchown), fsync, rename, dir fsync.
// A symlink at name is replaced, never followed.
func (d *Dir) WriteFile(name string, data []byte, perm fs.FileMode, fix func(*os.File) error) error {
	if err := checkName(name); err != nil {
		return err
	}
	f, tmp, err := d.CreateTemp(name, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Chmod(perm)
	}
	if err == nil && fix != nil {
		err = fix(f)
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = d.Rename(tmp, d, name)
	}
	if err != nil {
		_ = d.Remove(tmp)
		return err
	}
	_ = d.Sync()
	return nil
}

// WriteFileExclusive atomically creates name with data, like WriteFile, but
// never replaces an existing entry: the finished temp file is hard-linked to
// name (linkat fails if it exists) and then unlinked. An existing name
// returns an error matching fs.ErrExist and leaves it untouched.
func (d *Dir) WriteFileExclusive(name string, data []byte, perm fs.FileMode, fix func(*os.File) error) error {
	if err := checkName(name); err != nil {
		return err
	}
	f, tmp, err := d.CreateTemp(name, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = d.Remove(tmp) }()
	_, err = f.Write(data)
	if err == nil {
		err = f.Chmod(perm)
	}
	if err == nil && fix != nil {
		err = fix(f)
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	err = d.fd(func(fd int) error { return unix.Linkat(fd, tmp, fd, name, 0) })
	if err != nil {
		return &os.LinkError{Op: "link", Old: d.path(tmp), New: d.path(name), Err: err}
	}
	if err := d.Remove(tmp); err != nil {
		return err
	}
	return d.Sync()
}

// WriteJSONC atomically replaces name with v as JSONC (jsonc.Marshal: header
// comment lines, then indented JSON), the format of hearthctl's state files
// (see WriteFile).
func (d *Dir) WriteJSONC(name string, v any, header string, perm fs.FileMode) error {
	b, err := jsonc.Marshal(v, header)
	if err != nil {
		return err
	}
	return d.WriteFile(name, b, perm, nil)
}

// ReadJSONC reads name (ReadFile with limit) and decodes it as JSONC.
func (d *Dir) ReadJSONC(name string, limit int64, v any) error {
	b, err := d.ReadFile(name, limit)
	if err != nil {
		return err
	}
	if err := jsonc.Unmarshal(b, v); err != nil {
		return fmt.Errorf("%s: %w", d.path(name), err)
	}
	return nil
}

// WriteFileAtomic is Dir.WriteFile on filepath.Dir(path), opened like OpenDir
// (its last component must not be a symlink): exclusive temp file, write,
// fchmod perm, fix, fsync, rename, fsync of the directory.
func WriteFileAtomic(path string, data []byte, perm fs.FileMode, fix func(*os.File) error) error {
	path = filepath.Clean(path)
	d, err := OpenDir(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer d.Close()
	return d.WriteFile(filepath.Base(path), data, perm, fix)
}

// Rename renames old in d to name in to (renameat; neither side is followed).
func (d *Dir) Rename(old string, to *Dir, name string) error {
	if err := checkName(old); err != nil {
		return err
	}
	if err := checkName(name); err != nil {
		return err
	}
	err := d.fd(func(ofd int) error {
		return to.fd(func(nfd int) error { return unix.Renameat(ofd, old, nfd, name) })
	})
	if err != nil {
		return &os.LinkError{Op: "rename", Old: d.path(old), New: to.path(name), Err: err}
	}
	return nil
}

// Remove unlinks the non-directory name (a symlink itself, never its target).
// A missing name returns an error matching fs.ErrNotExist.
func (d *Dir) Remove(name string) error {
	if err := checkName(name); err != nil {
		return err
	}
	if err := d.fd(func(fd int) error { return unix.Unlinkat(fd, name, 0) }); err != nil {
		return &fs.PathError{Op: "unlink", Path: d.path(name), Err: err}
	}
	return nil
}

// RemoveDir removes the empty directory name.
func (d *Dir) RemoveDir(name string) error {
	if err := checkName(name); err != nil {
		return err
	}
	if err := d.fd(func(fd int) error { return unix.Unlinkat(fd, name, unix.AT_REMOVEDIR) }); err != nil {
		return &fs.PathError{Op: "rmdir", Path: d.path(name), Err: err}
	}
	return nil
}

// RemoveAll removes name and everything below it without following any
// symlink (a symlink is removed itself). A missing name is not an error.
func (d *Dir) RemoveAll(name string) error {
	info, err := d.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return d.Remove(name)
	}
	sub, err := d.OpenDir(name)
	if err != nil {
		return err
	}
	names, err := sub.Names()
	if err == nil {
		for _, n := range names {
			if err = sub.RemoveAll(n); err != nil {
				break
			}
		}
	}
	sub.Close()
	if err != nil {
		return err
	}
	return d.RemoveDir(name)
}

// Names lists the directory's entries (without "." and ".."), unsorted.
func (d *Dir) Names() ([]string, error) {
	var nfd int
	err := d.fd(func(fd int) (err error) {
		nfd, err = unix.Openat(fd, ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		return err
	})
	if err != nil {
		return nil, &fs.PathError{Op: "open", Path: d.Name(), Err: err}
	}
	f := os.NewFile(uintptr(nfd), d.Name())
	defer f.Close()
	return f.Readdirnames(-1)
}

// EnsureOwnDir opens the subdirectory name of d, creating it when missing,
// and sets its mode. It must be owned by the effective user (root in
// production): a directory owned by anyone else is refused with ErrUnsafe.
func (d *Dir) EnsureOwnDir(name string, mode fs.FileMode) (*Dir, error) {
	sub, _, err := d.MkdirOpen(name, 0o700)
	if err != nil {
		return nil, err
	}
	info, err := sub.Stat()
	if err == nil && info.UID != os.Geteuid() {
		err = unsafeErr(sub.Name(), "is owned by uid %d, expected %d", info.UID, os.Geteuid())
	}
	if err == nil && info.Mode&(fs.ModePerm|fs.ModeSetgid|fs.ModeSetuid|fs.ModeSticky) != mode {
		err = sub.Chmod(mode)
	}
	if err != nil {
		sub.Close()
		return nil, err
	}
	return sub, nil
}

// EnsureOwnDirPath is EnsureOwnDir on filepath.Dir(path) (which is trusted
// and must exist) and filepath.Base(path).
func EnsureOwnDirPath(path string, mode fs.FileMode) (*Dir, error) {
	parent, err := OpenDir(filepath.Dir(filepath.Clean(path)))
	if err != nil {
		return nil, err
	}
	defer parent.Close()
	return parent.EnsureOwnDir(filepath.Base(filepath.Clean(path)), mode)
}

// Lock takes an exclusive, non-blocking flock on path, creating it 0600
// (never through a symlink). The file must be a regular file owned by the
// effective user. It returns ErrLocked when another process holds the lock;
// release it with the returned func.
func Lock(path string) (unlock func(), err error) {
	fd, err := unix.Open(path, unix.O_RDWR|unix.O_CREAT|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return nil, openErr(path, err, false)
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		unix.Close(fd)
		return nil, &fs.PathError{Op: "fstat", Path: path, Err: err}
	}
	if info := infoFrom(path, &st); !info.IsRegular() {
		unix.Close(fd)
		return nil, unsafeErr(path, "is %s, expected a regular file", kind(info.Mode))
	} else if info.UID != os.Geteuid() {
		unix.Close(fd)
		return nil, unsafeErr(path, "is owned by uid %d, expected %d", info.UID, os.Geteuid())
	}
	if err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		unix.Close(fd)
		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil, fmt.Errorf("%s: %w", path, ErrLocked)
		}
		return nil, &fs.PathError{Op: "flock", Path: path, Err: err}
	}
	return func() { unix.Close(fd) }, nil
}
