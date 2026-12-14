package cli

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/cristiansteib/hearthctl/internal/api"
	"github.com/cristiansteib/hearthctl/internal/secrets"
)

func TestInstallSealsDataKey(t *testing.T) {
	f := newFakeSystem(t)
	f.has["systemd-creds"] = true
	out, err := f.installer().Install(context.Background(), installOpts{})
	if err != nil {
		t.Fatal(err)
	}
	a := actionFor(out, "data-key", "")
	if a == nil || !a.Changed || a.Target != installSealedKey || a.Detail != "sealed with systemd-creds (host)" {
		t.Fatalf("data-key: %+v", a)
	}
	for _, c := range []struct {
		path string
		mode os.FileMode
	}{{installCredstoreDir, 0o700 | os.ModeDir}, {installSealedKey, 0o600}} {
		fi, err := os.Stat(f.path(c.path))
		if err != nil || fi.Mode()&(os.ModePerm|os.ModeDir|os.ModeSetgid) != c.mode || f.owners[f.path(c.path)] != [2]int{0, 0} {
			t.Fatalf("%s: %v %v owner %v", c.path, fi.Mode(), err, f.owners[f.path(c.path)])
		}
	}
	if _, err := os.Stat(f.path(installPlainKey)); !os.IsNotExist(err) {
		t.Fatal("plain key written next to the sealed one")
	}
	key := f.dataKey(t)
	if len(key) != secrets.KeySize {
		t.Fatalf("key %d bytes", len(key))
	}
	// The key only ever went through stdin, never argv.
	hexKey := hex.EncodeToString(key)
	for _, c := range f.cmds {
		if strings.Contains(c, hexKey) || strings.Contains(c, string(key)) {
			t.Fatalf("key in argv: %q", c)
		}
	}
	if !slices.Contains(f.cmds, "systemd-creds encrypt --with-key=auto --tpm2-pcrs= --name=hearthctl-data-key - -") {
		t.Fatalf("cmds: %v", f.cmds)
	}
	if b, _ := os.ReadFile(f.path(dataKeyDropIn)); !strings.Contains(string(b), "\nLoadCredentialEncrypted=hearthctl-data-key:/etc/hearthctl/credstore.encrypted/hearthctl-data-key\n") {
		t.Fatalf("drop-in:\n%s", b)
	}

	// Re-run: kept, unchanged; TPM2 is reported when present.
	f.tpm2 = true
	f.cmds = nil
	out, err = f.installer().Install(context.Background(), installOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if a := actionFor(out, "data-key", ""); a.Changed || a.Detail != "sealed with systemd-creds (tpm2)" || f.ran("systemd-creds encrypt") != 0 {
		t.Fatalf("re-run: %+v %v", a, f.cmds)
	}
	if !bytes.Equal(f.dataKey(t), key) {
		t.Fatal("key replaced on re-run")
	}
}

func TestInstallKeyFileFallbackAndUpgrade(t *testing.T) {
	f := newFakeSystem(t)
	f.has["systemd-creds"] = true
	f.credsErr = errors.New("no host key")
	out, err := f.installer().Install(context.Background(), installOpts{})
	if err != nil {
		t.Fatal(err)
	}
	a := actionFor(out, "data-key", "")
	if a.Target != installPlainKey || !strings.HasPrefix(a.Detail, "key file (systemd-creds unavailable: ") || !strings.Contains(a.Detail, "no host key") {
		t.Fatalf("fallback: %+v", a)
	}
	key := f.dataKey(t)
	if err := f.store(t).Put(secrets.CloudflareToken, []byte("tok")); err != nil {
		t.Fatal(err)
	}

	// systemd-creds works now: the same key gets sealed, the key file goes.
	f.credsErr = nil
	f.cmds = nil
	out, err = f.installer().Install(context.Background(), installOpts{})
	if err != nil {
		t.Fatal(err)
	}
	a = actionFor(out, "data-key", "")
	if !a.Changed || a.Target != installSealedKey || !strings.HasPrefix(a.Detail, "sealed with systemd-creds (host)") {
		t.Fatalf("upgrade: %+v", a)
	}
	if _, err := os.Stat(f.path(installPlainKey)); !os.IsNotExist(err) {
		t.Fatal("key file kept after sealing")
	}
	if !bytes.Equal(f.dataKey(t), key) {
		t.Fatal("key changed while sealing")
	}
	if v, err := f.store(t).Get(secrets.CloudflareToken); err != nil || string(v) != "tok" {
		t.Fatalf("secret after sealing: %q %v", v, err)
	}
	if f.ran("systemctl restart hearthctl.service") != 1 {
		t.Fatalf("daemon not restarted for the new drop-in: %v", f.cmds)
	}
}

func TestInstallRefusesForeignKeyFile(t *testing.T) {
	f := newFakeSystem(t)
	if _, err := f.installer().Install(context.Background(), installOpts{NoStart: true}); err != nil {
		t.Fatal(err)
	}
	// A group member replaced data.key with one of their own.
	f.owners[f.path(installPlainKey)] = [2]int{1000, f.groups[ServiceUser]}
	f.has["systemd-creds"] = true
	_, err := f.installer().Install(context.Background(), installOpts{NoStart: true})
	var ae *api.Error
	if !errors.As(normalize(err), &ae) || ae.Code != api.CodePermissionDenied {
		t.Fatalf("err = %v", err)
	}
}

func TestRotateKey(t *testing.T) {
	for _, sealed := range []bool{false, true} {
		t.Run(map[bool]string{false: "key file", true: "sealed"}[sealed], func(t *testing.T) {
			f := newFakeSystem(t)
			f.has["systemd-creds"] = sealed
			in := f.installer()
			if _, err := in.Install(context.Background(), installOpts{}); err != nil {
				t.Fatal(err)
			}
			old := f.dataKey(t)
			st := f.store(t)
			st.Put(secrets.CloudflareToken, []byte("tok-a"))
			st.Put("other", []byte("tok-b"))
			f.cmds = nil

			out, err := in.RotateKey(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			nk := f.dataKey(t)
			if bytes.Equal(nk, old) || out.Rotated != 2 || !out.Restarted || out.KeyID != secrets.KeyID(nk) {
				t.Fatalf("%+v", out)
			}
			if sealed != strings.HasPrefix(out.KeyStorage, "sealed") {
				t.Fatalf("storage %q", out.KeyStorage)
			}
			if f.ran("systemctl stop hearthctl.service") != 1 || f.ran("systemctl start hearthctl.service") != 1 {
				t.Fatalf("cmds: %v", f.cmds)
			}
			for n, want := range map[string]string{secrets.CloudflareToken: "tok-a", "other": "tok-b"} {
				if v, err := f.store(t).Get(n); err != nil || string(v) != want {
					t.Fatalf("%s: %q %v", n, v, err)
				}
			}
			if _, err := secrets.NewEncryptedStore(f.path(installCredsDir), secrets.StaticKey(old)).Get("other"); !errors.Is(err, secrets.ErrWrongKey) {
				t.Fatalf("old key still decrypts: %v", err)
			}
			// No ".next" or temp leftovers.
			for _, d := range []string{installConfigDir, installCredstoreDir, installCredsDir} {
				ents, _ := os.ReadDir(f.path(d))
				for _, e := range ents {
					if strings.Contains(e.Name(), ".next") || strings.Contains(e.Name(), ".tmp-") {
						t.Fatalf("leftover %s/%s", d, e.Name())
					}
				}
			}
		})
	}
}

func TestRotateKeyResumesInterruptedRun(t *testing.T) {
	f := newFakeSystem(t)
	in := f.installer()
	if _, err := in.Install(context.Background(), installOpts{NoStart: true}); err != nil {
		t.Fatal(err)
	}
	f.store(t).Put("a", []byte("va"))
	f.store(t).Put("b", []byte("vb"))
	// Crash mid-swap: data.key.next exists and "b" is already under it.
	next, _ := secrets.NewDataKey()
	nextPath := f.path(installPlainKey + nextSuffix)
	os.WriteFile(nextPath, next, 0o400)
	f.owners[nextPath] = [2]int{f.users[ServiceUser], f.groups[ServiceUser]}
	secrets.NewEncryptedStore(f.path(installCredsDir), secrets.StaticKey(next)).Put("b", []byte("vb"))

	out, err := in.RotateKey(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if out.Rotated != 2 || out.Restarted {
		t.Fatalf("%+v", out)
	}
	for n, want := range map[string]string{"a": "va", "b": "vb"} {
		if v, err := f.store(t).Get(n); err != nil || string(v) != want {
			t.Fatalf("%s: %q %v", n, v, err)
		}
	}
	if _, err := os.Stat(nextPath); !os.IsNotExist(err) {
		t.Fatal(".next key left behind")
	}
}

func TestRotateKeyFailureLeavesStoreUntouched(t *testing.T) {
	f := newFakeSystem(t)
	in := f.installer()
	if _, err := in.Install(context.Background(), installOpts{}); err != nil {
		t.Fatal(err)
	}
	f.store(t).Put("a", []byte("va"))
	other, _ := secrets.NewDataKey() // a secret under a key nobody has
	secrets.NewEncryptedStore(f.path(installCredsDir), secrets.StaticKey(other)).Put("lost", []byte("x"))
	before := f.dataKey(t)
	f.cmds = nil
	if _, err := in.RotateKey(context.Background()); !errors.Is(err, secrets.ErrWrongKey) {
		t.Fatalf("err = %v", err)
	}
	if !bytes.Equal(f.dataKey(t), before) {
		t.Fatal("key replaced after a failed rotation")
	}
	if v, err := f.store(t).Get("a"); err != nil || string(v) != "va" {
		t.Fatalf("a: %q %v", v, err)
	}
	if _, err := os.Stat(f.path(installPlainKey + nextSuffix)); !os.IsNotExist(err) {
		t.Fatal(".next key left after a failed rotation")
	}
	if f.ran("systemctl start hearthctl.service") != 1 {
		t.Fatalf("daemon not started again: %v", f.cmds)
	}
}

func TestRotateKeyCommand(t *testing.T) {
	setupEnv(t)
	f := newFakeSystem(t)
	old := newInstaller
	newInstaller = func(*cliEnv) *Installer { in := f.installer(); in.Euid = 1000; return in }
	t.Cleanup(func() { newInstaller = old })
	r := exec(t, "", "auth", "rotate-key", "--json")
	if e := r.errDoc(t); r.code != 5 || e.Hint != "sudo hearthctl auth rotate-key" {
		t.Fatalf("non-root: %+v %+v", r, e)
	}
	newInstaller = func(*cliEnv) *Installer { return f.installer() }
	if r = exec(t, "", "auth", "rotate-key", "--json"); r.code != 3 {
		t.Fatalf("not installed: %+v", r)
	}
	if _, err := f.installer().Install(context.Background(), installOpts{NoStart: true}); err != nil {
		t.Fatal(err)
	}
	var out AuthRotateKeyOutput
	r = exec(t, "", "auth", "rotate-key", "--json")
	r.decode(t, &out)
	if r.code != 0 || out.KeyID == "" || out.KeyStorage != "key file (systemd-creds unavailable)" {
		t.Fatalf("%+v %+v", r, out)
	}
	if _, err := os.Stat(filepath.Join(f.root, installPlainKey)); err != nil {
		t.Fatal(err)
	}
}

func TestInstallBothKeyFormsLeftByInterruptedRotation(t *testing.T) {
	f := newFakeSystem(t)
	f.has["systemd-creds"] = true
	if _, err := f.installer().Install(context.Background(), installOpts{NoStart: true}); err != nil {
		t.Fatal(err)
	}
	sealedKey := f.dataKey(t)
	plainPath := f.path(installPlainKey)
	put := func(k []byte) {
		os.Remove(plainPath)
		os.WriteFile(plainPath, k, 0o400)
		f.owners[plainPath] = [2]int{f.users[ServiceUser], f.groups[ServiceUser]}
	}
	// Different keys: refuse, keep both.
	other, _ := secrets.NewDataKey()
	put(other)
	_, err := f.installer().Install(context.Background(), installOpts{NoStart: true})
	var ae *api.Error
	if !errors.As(normalize(err), &ae) || ae.Code != CodeConflict || !strings.Contains(ae.Hint, "rotate-key") {
		t.Fatalf("err = %v", err)
	}
	if _, err := os.Stat(plainPath); err != nil {
		t.Fatal("key file removed although it differs")
	}
	// Same key: the redundant key file goes.
	put(sealedKey)
	if _, err := f.installer().Install(context.Background(), installOpts{NoStart: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(plainPath); !os.IsNotExist(err) {
		t.Fatal("redundant key file kept")
	}
}
