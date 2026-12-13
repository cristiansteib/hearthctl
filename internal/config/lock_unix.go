//go:build unix

package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"github.com/cristiansteib/hearthctl/internal/safefs"
)

// lockConfig takes an exclusive flock on "<path>.lock" (created 0660, group
// of the config or its directory) and returns the unlock func. It serializes
// read-modify-write cycles across processes, including non-root group members.
func lockConfig(path string) (func(), error) {
	dir, name := filepath.Split(filepath.Clean(path))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	d, err := safefs.OpenDir(dir)
	if err != nil {
		return nil, fmt.Errorf("open config lock: %w", err)
	}
	defer d.Close()
	// The directory is group-writable: safefs refuses anything planted there
	// that is not a plain file of its own (symlink, FIFO, device, hard link to
	// another file) before root changes its mode or group.
	lp := filepath.Join(dir, name+".lock")
	f, err := d.OpenFile(name+".lock", os.O_RDWR|os.O_CREATE, 0o660)
	if errors.Is(err, safefs.ErrUnsafe) {
		return nil, fmt.Errorf("config lock %s is not a plain file; inspect and remove it", lp)
	}
	if err != nil {
		return nil, fmt.Errorf("open config lock: %w", err)
	}
	info, err := safefs.Stat(f)
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("stat config lock: %w", err)
	}
	if info.Mode.Perm() != 0o660 {
		_ = f.Chmod(0o660) // best effort (only the owner can)
	}
	if ci, err := d.Lstat(name); err == nil && ci.IsRegular() {
		_ = f.Chown(-1, ci.GID) // best effort: keep the config's group
	}
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
		if err != syscall.EINTR {
			break
		}
	}
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("lock config: %w", err)
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		f.Close()
	}, nil
}
