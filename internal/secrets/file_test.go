package secrets

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cristiansteib/hearthctl/internal/safefs"
)

func TestFileStorePermsAndRoundTrip(t *testing.T) {
	t.Setenv("CREDENTIALS_DIRECTORY", "")
	dir := filepath.Join(t.TempDir(), "creds")
	s := NewFileStore(dir)
	if _, err := s.Get(CloudflareToken); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v", err)
	}
	if err := s.Put(CloudflareToken, []byte("tok\n")); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(dir); fi.Mode().Perm() != 0o700 {
		t.Fatalf("dir mode %v", fi.Mode())
	}
	if fi, _ := os.Stat(filepath.Join(dir, CloudflareToken)); fi.Mode().Perm() != 0o600 {
		t.Fatalf("file mode %v", fi.Mode())
	}
	if v, err := s.Get(CloudflareToken); err != nil || string(v) != "tok" {
		t.Fatalf("%q %v", v, err)
	}
	info, err := s.Stat(CloudflareToken)
	if err != nil || info.Source != SourceFile {
		t.Fatalf("%+v %v", info, err)
	}
	// Loose dir perms are tightened on write.
	os.Chmod(dir, 0o755)
	s.Put("other", []byte("x"))
	if fi, _ := os.Stat(dir); fi.Mode().Perm() != 0o700 {
		t.Fatalf("dir not tightened: %v", fi.Mode())
	}
	list, _ := s.List()
	if len(list) != 2 || list[0].Name != CloudflareToken {
		t.Fatalf("list %+v", list)
	}
	if err := s.Delete(CloudflareToken); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(CloudflareToken); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second delete: %v", err)
	}
}

func TestFileStoreRejectsTraversal(t *testing.T) {
	s := NewFileStore(t.TempDir())
	for _, n := range []string{"../etc/passwd", "a/b", "", ".hidden", "UPPER", "x y", "..", "a\x00b"} {
		if err := s.Put(n, []byte("x")); !errors.Is(err, ErrInvalidName) {
			t.Errorf("Put(%q) = %v", n, err)
		}
		if _, err := s.Get(n); !errors.Is(err, ErrInvalidName) {
			t.Errorf("Get(%q) = %v", n, err)
		}
	}
}

func TestFileStoreSystemdCredential(t *testing.T) {
	cred := t.TempDir()
	t.Setenv("CREDENTIALS_DIRECTORY", cred)
	os.WriteFile(filepath.Join(cred, CloudflareToken), []byte("from-systemd\n"), 0o400)
	s := NewFileStore(t.TempDir())
	s.Put(CloudflareToken, []byte("from-file"))
	if v, _ := s.Get(CloudflareToken); string(v) != "from-systemd" {
		t.Fatalf("got %q", v)
	}
	if info, _ := s.Stat(CloudflareToken); info.Source != SourceSystemdCredential {
		t.Fatalf("source %q", info.Source)
	}
	if list, _ := s.List(); len(list) != 1 || list[0].Source != SourceSystemdCredential {
		t.Fatalf("list %+v", list)
	}
}

func TestFileStoreRefusesSymlinks(t *testing.T) {
	t.Setenv("CREDENTIALS_DIRECTORY", "")
	base := t.TempDir()
	victimDir := t.TempDir()
	os.Chmod(victimDir, 0o755)
	victim := filepath.Join(victimDir, "shadow")
	os.WriteFile(victim, []byte("root:x"), 0o644)

	// A symlinked secret file is neither read nor written through.
	dir := filepath.Join(base, "creds")
	s := NewFileStore(dir)
	s.Put("other", []byte("x"))
	os.Symlink(victim, filepath.Join(dir, CloudflareToken))
	if _, err := s.Get(CloudflareToken); !errors.Is(err, safefs.ErrUnsafe) {
		t.Fatalf("Get through symlink: %v", err)
	}
	if _, err := s.Stat(CloudflareToken); !errors.Is(err, safefs.ErrUnsafe) {
		t.Fatalf("Stat through symlink: %v", err)
	}
	if list, _ := s.List(); len(list) != 1 || list[0].Name != "other" {
		t.Fatalf("list %+v", list)
	}
	var fixed []string
	fs := s.WithFix(func(f *os.File) error { fixed = append(fixed, f.Name()); return nil })
	if err := fs.Put(CloudflareToken, []byte("tok")); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(victim); string(b) != "root:x" {
		t.Fatal("Put wrote through a symlink")
	}
	if len(fixed) != 2 || fixed[0] != dir {
		t.Fatalf("fix hook: %v", fixed)
	}

	// A symlinked directory is refused, and its target is not chmodded.
	link := filepath.Join(base, "linkdir")
	os.Symlink(victimDir, link)
	ls := NewFileStore(link)
	if err := ls.Put(CloudflareToken, []byte("t")); !errors.Is(err, safefs.ErrUnsafe) {
		t.Fatalf("Put into symlinked dir: %v", err)
	}
	if _, err := ls.Get("shadow"); !errors.Is(err, safefs.ErrUnsafe) {
		t.Fatalf("Get from symlinked dir: %v", err)
	}
	if fi, _ := os.Stat(victimDir); fi.Mode().Perm() == 0o700 {
		t.Fatal("chmodded the symlink target")
	}
}

func TestFileStorePutRefusesSystemdCredential(t *testing.T) {
	cred := t.TempDir()
	t.Setenv("CREDENTIALS_DIRECTORY", cred)
	os.WriteFile(filepath.Join(cred, CloudflareToken), []byte("from-systemd\n"), 0o400)
	dir := t.TempDir()
	err := NewFileStore(dir).Put(CloudflareToken, []byte("x"))
	if !errors.Is(err, ErrReadOnly) || !strings.Contains(err.Error(), "LoadCredential=") {
		t.Fatalf("Put = %v", err)
	}
	if ents, _ := os.ReadDir(dir); len(ents) != 0 {
		t.Fatalf("wrote despite credential: %v", ents)
	}
}
