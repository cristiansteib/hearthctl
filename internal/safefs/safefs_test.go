package safefs

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"time"
)

func mustOpen(t *testing.T, p string) *Dir {
	t.Helper()
	d, err := OpenDir(p)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	return d
}

func TestOpenDirRefusesSymlinkAndFile(t *testing.T) {
	base := t.TempDir()
	os.Mkdir(filepath.Join(base, "real"), 0o755)
	os.Symlink(filepath.Join(base, "real"), filepath.Join(base, "link"))
	os.WriteFile(filepath.Join(base, "file"), nil, 0o600)
	for _, n := range []string{"link", "file"} {
		if _, err := OpenDir(filepath.Join(base, n)); !errors.Is(err, ErrUnsafe) {
			t.Errorf("%s: %v", n, err)
		}
	}
	if _, err := OpenDir(filepath.Join(base, "none")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("missing: %v", err)
	}
	d := mustOpen(t, base)
	if _, err := d.OpenDir("link"); !errors.Is(err, ErrUnsafe) {
		t.Errorf("openat link: %v", err)
	}
	for _, bad := range []string{"", ".", "..", "a/b"} {
		if _, err := d.OpenDir(bad); err == nil {
			t.Errorf("name %q accepted", bad)
		}
	}
	if _, _, err := d.MkdirOpen("link", 0o700); !errors.Is(err, ErrUnsafe) {
		t.Errorf("mkdir over link: %v", err)
	}
}

func TestOpenFileRefusesLinksFifosAndHardlinks(t *testing.T) {
	base := t.TempDir()
	victim := filepath.Join(t.TempDir(), "victim")
	os.WriteFile(victim, []byte("secret"), 0o600)
	os.Symlink(victim, filepath.Join(base, "sym"))
	os.Link(victim, filepath.Join(base, "hard"))
	if err := syscall.Mkfifo(filepath.Join(base, "fifo"), 0o600); err != nil {
		t.Fatal(err)
	}
	os.Mkdir(filepath.Join(base, "dir"), 0o700)
	d := mustOpen(t, base)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for _, n := range []string{"sym", "hard", "fifo", "dir"} {
			if _, err := d.OpenFile(n, os.O_RDONLY, 0); !errors.Is(err, ErrUnsafe) {
				t.Errorf("%s: %v", n, err)
			}
			if _, err := d.ReadFile(n, 100); !errors.Is(err, ErrUnsafe) {
				t.Errorf("read %s: %v", n, err)
			}
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("open blocked (FIFO)")
	}
	// Writing through the symlink must not touch the victim either.
	if err := d.WriteFile("sym", []byte("x"), 0o640, nil); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(victim); string(b) != "secret" {
		t.Fatal("write followed a symlink")
	}
	if fi, _ := os.Lstat(filepath.Join(base, "sym")); !fi.Mode().IsRegular() || fi.Mode().Perm() != 0o640 {
		t.Fatalf("replaced entry: %v", fi.Mode())
	}
}

func TestReadWriteRemove(t *testing.T) {
	base := t.TempDir()
	d := mustOpen(t, base)
	var fixed string
	if err := d.WriteFile("a", []byte("hello"), 0o644, func(f *os.File) error { fixed = f.Name(); return nil }); err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(fixed) != base || filepath.Base(fixed) == "a" {
		t.Fatalf("fix hook ran on %q, want the temp file", fixed)
	}
	if b, err := d.ReadFile("a", 5); err != nil || string(b) != "hello" {
		t.Fatalf("%q %v", b, err)
	}
	if _, err := d.ReadFile("a", 4); err == nil {
		t.Fatal("size limit ignored")
	}
	names, _ := d.Names()
	if !slices.Equal(names, []string{"a"}) {
		t.Fatalf("temp files left: %v", names)
	}
	if err := d.Remove("a"); err != nil {
		t.Fatal(err)
	}
	if err := d.Remove("a"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing remove: %v", err)
	}
}

func TestRemoveAllDoesNotFollow(t *testing.T) {
	base := t.TempDir()
	outside := t.TempDir()
	os.WriteFile(filepath.Join(outside, "keep"), []byte("k"), 0o600)
	os.MkdirAll(filepath.Join(base, "tree", "sub"), 0o755)
	os.WriteFile(filepath.Join(base, "tree", "sub", "f"), nil, 0o600)
	os.Symlink(outside, filepath.Join(base, "tree", "link"))
	os.Symlink(outside, filepath.Join(base, "toplink"))
	d := mustOpen(t, base)
	for _, n := range []string{"tree", "toplink", "missing"} {
		if err := d.RemoveAll(n); err != nil {
			t.Fatalf("%s: %v", n, err)
		}
	}
	if _, err := os.Stat(filepath.Join(outside, "keep")); err != nil {
		t.Fatal("followed a symlink")
	}
	if names, _ := d.Names(); len(names) != 0 {
		t.Fatalf("left: %v", names)
	}
}

func TestEnsureOwnDir(t *testing.T) {
	base := t.TempDir()
	sub, err := EnsureOwnDirPath(filepath.Join(base, "state"), 0o755)
	if err != nil {
		t.Fatal(err)
	}
	priv, err := sub.EnsureOwnDir("private", 0o700)
	if err != nil {
		t.Fatal(err)
	}
	priv.Close()
	sub.Close()
	if fi, _ := os.Stat(filepath.Join(base, "state", "private")); fi.Mode().Perm() != 0o700 {
		t.Fatal(fi.Mode())
	}
	os.Chmod(filepath.Join(base, "state"), 0o777)
	sub, err = EnsureOwnDirPath(filepath.Join(base, "state"), 0o755)
	if err != nil {
		t.Fatal(err)
	}
	sub.Close()
	if fi, _ := os.Stat(filepath.Join(base, "state")); fi.Mode().Perm() != 0o755 {
		t.Fatal("mode not fixed", fi.Mode())
	}
	os.Symlink(base, filepath.Join(base, "ln"))
	if _, err := EnsureOwnDirPath(filepath.Join(base, "ln"), 0o755); !errors.Is(err, ErrUnsafe) {
		t.Fatal(err)
	}
}

func TestLock(t *testing.T) {
	p := filepath.Join(t.TempDir(), "x.lock")
	unlock, err := Lock(p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Lock(p); !errors.Is(err, ErrLocked) {
		t.Fatalf("second lock: %v", err)
	}
	if fi, _ := os.Stat(p); fi.Mode().Perm() != 0o600 {
		t.Fatal(fi.Mode())
	}
	unlock()
	unlock2, err := Lock(p)
	if err != nil {
		t.Fatal(err)
	}
	unlock2()
	link := filepath.Join(t.TempDir(), "link.lock")
	os.Symlink(filepath.Join(t.TempDir(), "target"), link)
	if _, err := Lock(link); !errors.Is(err, ErrUnsafe) {
		t.Fatalf("symlink lock: %v", err)
	}
}

func TestWriteFileAtomic(t *testing.T) {
	base := t.TempDir()
	p := filepath.Join(base, "f.json")
	// A symlink at the target is replaced, never followed.
	victim := filepath.Join(base, "victim")
	os.WriteFile(victim, []byte("keep"), 0o600)
	os.Symlink(victim, p)
	if err := WriteFileAtomic(p, []byte("new"), 0o640, nil); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(victim); string(b) != "keep" {
		t.Fatalf("followed the symlink: victim = %q", b)
	}
	fi, err := os.Lstat(p)
	if err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm() != 0o640 {
		t.Fatalf("target %v %v", fi, err)
	}
	if b, _ := os.ReadFile(p); string(b) != "new" {
		t.Fatalf("content %q", b)
	}
	// The parent directory must not be a symlink.
	other := t.TempDir()
	os.Symlink(base, filepath.Join(other, "l"))
	if err := WriteFileAtomic(filepath.Join(other, "l", "g"), nil, 0o600, nil); !errors.Is(err, ErrUnsafe) {
		t.Fatalf("symlinked parent: %v", err)
	}
	if names, _ := mustOpen(t, base).Names(); len(names) != 2 {
		t.Fatalf("leftovers: %v", names)
	}
}
