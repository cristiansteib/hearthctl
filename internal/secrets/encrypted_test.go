package secrets

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cristiansteib/hearthctl/internal/safefs"
)

func testKey(t *testing.T) []byte {
	t.Helper()
	k, err := NewDataKey()
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func TestEncryptedStoreRoundTripAndPerms(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "creds")
	s := NewEncryptedStore(dir, StaticKey(testKey(t)))
	if _, err := s.Get(CloudflareToken); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v", err)
	}
	const tok = "tok-ZmFrZS10b2tlbi12YWx1ZQ"
	if err := s.Put(CloudflareToken, []byte(tok+"\n")); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(dir); fi.Mode().Perm() != 0o700 {
		t.Fatalf("dir mode %v", fi.Mode())
	}
	file := filepath.Join(dir, CloudflareToken+".enc")
	fi, err := os.Stat(file)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("file %v %v", fi, err)
	}
	raw, _ := os.ReadFile(file)
	if bytes.Contains(raw, []byte(tok)) || bytes.Contains(raw, []byte("ZmFrZS10b2tlbi12YWx1ZQ")) {
		t.Fatal("plaintext token on disk")
	}
	var env map[string]any
	if err := json.Unmarshal(raw, &env); err != nil || env["v"] != 1.0 || env["alg"] != "AES-256-GCM" {
		t.Fatalf("envelope %s %v", raw, err)
	}
	if v, err := s.Get(CloudflareToken); err != nil || string(v) != tok {
		t.Fatalf("%q %v", v, err)
	}
	info, err := s.Stat(CloudflareToken)
	if err != nil || info.Source != SourceFile || info.Path != file {
		t.Fatalf("%+v %v", info, err)
	}
	// Loose dir perms are tightened on write.
	os.Chmod(dir, 0o755)
	s.Put("other", []byte("x"))
	if fi, _ := os.Stat(dir); fi.Mode().Perm() != 0o700 {
		t.Fatalf("dir not tightened: %v", fi.Mode())
	}
	// Plaintext or stray files are not secrets.
	os.WriteFile(filepath.Join(dir, "plain-token"), []byte("x"), 0o600)
	os.WriteFile(filepath.Join(dir, ".x.enc.tmp-1"), []byte("x"), 0o600)
	list, _ := s.List()
	if len(list) != 2 || list[0].Name != CloudflareToken || list[1].Name != "other" {
		t.Fatalf("list %+v", list)
	}
	if err := s.Delete(CloudflareToken); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(CloudflareToken); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second delete: %v", err)
	}
}

func TestEnvelopeBindsNameKeyAndContent(t *testing.T) {
	k := testKey(t)
	dir := t.TempDir()
	s := NewEncryptedStore(dir, StaticKey(k))
	s.Put("a", []byte("value-a"))
	s.Put("b", []byte("value-b"))
	// Swapping files between names fails authentication.
	a, _ := os.ReadFile(filepath.Join(dir, "a.enc"))
	os.WriteFile(filepath.Join(dir, "b.enc"), a, 0o600)
	if _, err := s.Get("b"); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("swapped file: %v", err)
	}
	// Tampered ciphertext.
	var env envelope
	json.Unmarshal(a, &env)
	ct, _ := base64.StdEncoding.DecodeString(env.CT)
	ct[0] ^= 1
	env.CT = base64.StdEncoding.EncodeToString(ct)
	tb, _ := json.Marshal(env)
	if _, err := Open(k, "a", tb); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("tampered ciphertext: %v", err)
	}
	// Wrong version in the envelope.
	json.Unmarshal(a, &env)
	env.V = 2
	vb, _ := json.Marshal(env)
	if _, err := Open(k, "a", vb); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("v2: %v", err)
	}
	// Another key.
	other := NewEncryptedStore(dir, StaticKey(testKey(t)))
	if _, err := other.Get("a"); !errors.Is(err, ErrWrongKey) || !strings.Contains(err.Error(), "rotate-key") {
		t.Fatalf("wrong key: %v", err)
	}
	// Nonces differ between two seals of the same value.
	x1, _ := Seal(k, "a", []byte("same"))
	x2, _ := Seal(k, "a", []byte("same"))
	if bytes.Equal(x1, x2) {
		t.Fatal("nonce reuse")
	}
	if _, err := Seal(k[:16], "a", nil); !errors.Is(err, ErrBadKey) {
		t.Fatalf("short key: %v", err)
	}
}

func TestEncryptedStoreRejectsTraversal(t *testing.T) {
	s := NewEncryptedStore(t.TempDir(), StaticKey(testKey(t)))
	for _, n := range []string{"../etc/passwd", "a/b", "", ".hidden", "UPPER", "x y", "..", "a\x00b"} {
		if err := s.Put(n, []byte("x")); !errors.Is(err, ErrInvalidName) {
			t.Errorf("Put(%q) = %v", n, err)
		}
		if _, err := s.Get(n); !errors.Is(err, ErrInvalidName) {
			t.Errorf("Get(%q) = %v", n, err)
		}
	}
}

func TestEncryptedStoreNoKey(t *testing.T) {
	dir := t.TempDir()
	if err := NewEncryptedStore(dir, nil).Put("a", []byte("x")); !errors.Is(err, ErrNoDataKey) {
		t.Fatalf("Put without key: %v", err)
	}
	if ents, _ := os.ReadDir(dir); len(ents) != 0 {
		t.Fatalf("wrote without a key: %v", ents)
	}
}

func TestEncryptedStoreRefusesSymlinks(t *testing.T) {
	base := t.TempDir()
	victimDir := t.TempDir()
	os.Chmod(victimDir, 0o755)
	victim := filepath.Join(victimDir, "shadow")
	os.WriteFile(victim, []byte("root:x"), 0o644)

	dir := filepath.Join(base, "creds")
	s := NewEncryptedStore(dir, StaticKey(testKey(t)))
	s.Put("other", []byte("x"))
	os.Symlink(victim, filepath.Join(dir, CloudflareToken+".enc"))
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
	link := filepath.Join(base, "linkdir")
	os.Symlink(victimDir, link)
	ls := NewEncryptedStore(link, StaticKey(testKey(t)))
	if err := ls.Put(CloudflareToken, []byte("t")); !errors.Is(err, safefs.ErrUnsafe) {
		t.Fatalf("Put into symlinked dir: %v", err)
	}
	if fi, _ := os.Stat(victimDir); fi.Mode().Perm() == 0o700 {
		t.Fatal("chmodded the symlink target")
	}
}

func TestReencrypt(t *testing.T) {
	dir := t.TempDir()
	k1, k2, k3 := testKey(t), testKey(t), testKey(t)
	s1 := NewEncryptedStore(dir, StaticKey(k1))
	s1.Put("a", []byte("va"))
	s1.Put("b", []byte("vb"))
	os.WriteFile(filepath.Join(dir, ".a.enc.tmp-dead"), []byte("junk"), 0o600) // interrupted write

	// Missing key for a file: nothing changes, no temp files left.
	if _, err := s1.Reencrypt([][]byte{k3}, k2); !errors.Is(err, ErrWrongKey) {
		t.Fatalf("wrong old key: %v", err)
	}
	if v, err := s1.Get("a"); err != nil || string(v) != "va" {
		t.Fatalf("store changed after a failed rotation: %q %v", v, err)
	}
	ents, _ := os.ReadDir(dir)
	if len(ents) != 2 {
		t.Fatalf("leftovers after failed rotation: %v", ents)
	}

	var fixed int
	n, err := s1.WithFix(func(*os.File) error { fixed++; return nil }).Reencrypt([][]byte{k1}, k2)
	if err != nil || n != 2 || fixed != 2 {
		t.Fatalf("Reencrypt = %d %v (fixed %d)", n, err, fixed)
	}
	s2 := NewEncryptedStore(dir, StaticKey(k2))
	for n, want := range map[string]string{"a": "va", "b": "vb"} {
		if v, err := s2.Get(n); err != nil || string(v) != want {
			t.Fatalf("%s after rotation: %q %v", n, v, err)
		}
	}
	if _, err := s1.Get("a"); !errors.Is(err, ErrWrongKey) {
		t.Fatalf("old key still works: %v", err)
	}

	// Half-rotated directory (interrupted run): one file under k2, one under k3.
	NewEncryptedStore(dir, StaticKey(k3)).Put("b", []byte("vb"))
	n, err = s2.Reencrypt([][]byte{k2, k3}, k1)
	if err != nil || n != 2 {
		t.Fatalf("mixed keys: %d %v", n, err)
	}
	if v, err := s1.Get("b"); err != nil || string(v) != "vb" {
		t.Fatalf("b: %q %v", v, err)
	}
	if n, err := NewEncryptedStore(filepath.Join(dir, "none"), nil).Reencrypt(nil, k1); n != 0 || err != nil {
		t.Fatalf("missing dir: %d %v", n, err)
	}
}

func TestKeyLoaderOrderAndChecks(t *testing.T) {
	root := t.TempDir()
	files := KeyFilesIn(filepath.Join(root, "etc"))
	os.MkdirAll(filepath.Dir(files.Sealed), 0o700)
	l := &KeyLoader{Files: files}
	if _, err := l.DataKey(); !errors.Is(err, ErrNoDataKey) {
		t.Fatalf("no key: %v", err)
	}

	// Development: created once, then reused.
	l.CreatePlain = true
	k1, err := l.DataKey()
	if err != nil || len(k1) != KeySize {
		t.Fatalf("create: %v", err)
	}
	if fi, _ := os.Stat(files.Plain); fi.Mode().Perm() != 0o400 {
		t.Fatalf("plain key mode %v", fi.Mode())
	}
	k2, _ := l.DataKey()
	if !bytes.Equal(k1, k2) {
		t.Fatal("key not reused")
	}

	// Sealed wins over plain when it can be unsealed.
	sealedKey := testKey(t)
	os.WriteFile(files.Sealed, []byte("SEALED"), 0o600)
	l.Unseal = func(b []byte) ([]byte, error) {
		if string(b) != "SEALED" {
			t.Fatalf("unseal input %q", b)
		}
		return bytes.Clone(sealedKey), nil
	}
	if k, err := l.DataKey(); err != nil || !bytes.Equal(k, sealedKey) {
		t.Fatalf("sealed: %v", err)
	}
	// Unseal failure is reported, not silently skipped.
	l.Unseal = func([]byte) ([]byte, error) { return nil, errors.New("tpm says no") }
	if _, err := l.DataKey(); err == nil || !strings.Contains(err.Error(), "tpm says no") {
		t.Fatalf("unseal error: %v", err)
	}
	// $CREDENTIALS_DIRECTORY wins over everything.
	cred := t.TempDir()
	credKey := testKey(t)
	os.WriteFile(filepath.Join(cred, DataKeyName), credKey, 0o400)
	l.CredentialsDir = cred
	if k, err := l.DataKey(); err != nil || !bytes.Equal(k, credKey) {
		t.Fatalf("credentials dir: %v", err)
	}
	os.Remove(filepath.Join(cred, DataKeyName))
	os.WriteFile(filepath.Join(cred, DataKeyName), []byte("short"), 0o400)
	if _, err := l.DataKey(); !errors.Is(err, ErrBadKey) {
		t.Fatalf("short key: %v", err)
	}

	// A sealed key without an unsealer (non-root) is a permission error.
	l2 := &KeyLoader{Files: KeyFiles{Sealed: files.Sealed}}
	if _, err := l2.DataKey(); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("sealed, no unseal: %v", err)
	}

	// Symlinks and foreign owners are refused.
	os.Remove(files.Plain)
	os.Symlink(files.Sealed, files.Plain)
	l3 := &KeyLoader{Files: KeyFiles{Plain: files.Plain}}
	if _, err := l3.DataKey(); !errors.Is(err, safefs.ErrUnsafe) {
		t.Fatalf("symlinked key: %v", err)
	}
	os.Remove(files.Plain)
	os.WriteFile(files.Plain, testKey(t), 0o400)
	l3.TrustedUIDs = []int{os.Getuid() + 1}
	if _, err := l3.DataKey(); !errors.Is(err, safefs.ErrUnsafe) {
		t.Fatalf("foreign owner: %v", err)
	}
	l3.TrustedUIDs = []int{os.Getuid()}
	if _, err := l3.DataKey(); err != nil {
		t.Fatalf("trusted owner: %v", err)
	}
}
