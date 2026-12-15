package cli

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/cristiansteib/hearthctl/deploy"
	"github.com/cristiansteib/hearthctl/internal/api"
	"github.com/cristiansteib/hearthctl/internal/config"
	"github.com/cristiansteib/hearthctl/internal/secrets"
)

// fakeSystem is an in-memory user database + command runner. Files live in a
// real temp "root"; ownership is tracked in a map instead of calling chown.
type fakeSystem struct {
	t       *testing.T
	root    string
	users   map[string]int // name -> uid (gid = group "hearthctl" for the service user)
	groups  map[string]int
	members map[string][]string // user -> supplementary groups
	nextID  int
	cmds    []string
	has     map[string]bool
	active  bool
	owners  map[string][2]int
	env     map[string]string
	exe     string
	// systemd-creds fake: has["systemd-creds"] enables it; credsErr makes
	// encrypt fail; tpm2 makes has-tpm2 succeed.
	credsErr error
	tpm2     bool
	stdins   [][]byte // what went through Pipe (never argv)
}

func newFakeSystem(t *testing.T) *fakeSystem {
	t.Helper()
	dir := t.TempDir()
	exe := filepath.Join(dir, "src", "hearthctl")
	os.MkdirAll(filepath.Dir(exe), 0o755)
	os.WriteFile(exe, []byte("binary-v1"), 0o755)
	f := &fakeSystem{
		t: t, root: filepath.Join(dir, "root"), exe: exe,
		users:   map[string]int{"alice": 1000, "bob": 1001},
		groups:  map[string]int{},
		members: map[string][]string{},
		nextID:  900,
		has:     map[string]bool{"groupadd": true, "useradd": true, "usermod": true, "userdel": true, "groupdel": true, "systemctl": true},
		owners:  map[string][2]int{},
		env:     map[string]string{},
	}
	return f
}

func (f *fakeSystem) installer() *Installer {
	return &Installer{
		Root: f.root, Euid: 0, Exe: f.exe, Version: "vtest",
		Env:  func(k string) string { return f.env[k] },
		Has:  func(n string) bool { return f.has[n] },
		Run:  f.run,
		Pipe: f.pipe,
		LookupUser: func(n string) (int, int, bool) {
			uid, ok := f.users[n]
			gid := f.groups[ServiceUser]
			if n != ServiceUser {
				gid = uid
			}
			return uid, gid, ok
		},
		LookupGroup: func(n string) (int, bool) { g, ok := f.groups[n]; return g, ok },
		Chown: func(fl *os.File, uid, gid int) error {
			f.owners[fl.Name()] = [2]int{uid, gid}
			return nil
		},
		Owner: func(fl *os.File) (int, int, bool) { o, ok := f.owners[fl.Name()]; return o[0], o[1], ok },
	}
}

func (f *fakeSystem) run(_ context.Context, name string, args ...string) ([]byte, error) {
	line := name + " " + strings.Join(args, " ")
	f.cmds = append(f.cmds, strings.TrimSpace(line))
	switch name {
	case "groupadd":
		f.nextID++
		f.groups[args[len(args)-1]] = f.nextID
	case "addgroup":
		f.nextID++
		f.groups[args[len(args)-1]] = f.nextID
	case "useradd", "adduser":
		if name == "adduser" && len(args) == 2 { // busybox: adduser USER GROUP
			f.members[args[0]] = append(f.members[args[0]], args[1])
			return nil, nil
		}
		f.nextID++
		f.users[args[len(args)-1]] = f.nextID
	case "usermod": // usermod -aG hearthctl USER
		f.members[args[2]] = append(f.members[args[2]], args[1])
	case "id":
		return []byte(strings.Join(f.members[args[1]], " ")), nil
	case "userdel":
		delete(f.users, args[0])
	case "groupdel":
		delete(f.groups, args[0])
	case "systemd-creds":
		if args[0] == "has-tpm2" && !f.tpm2 {
			return []byte("partial"), errors.New("exit status 1")
		}
	case "systemctl":
		switch args[0] {
		case "is-active":
			if !f.active {
				return nil, errors.New("inactive")
			}
		case "enable":
			f.active = true
		case "disable":
			f.active = false
		}
	default:
		return nil, fmt.Errorf("unexpected command %q", name)
	}
	return nil, nil
}

// pipe fakes `systemd-creds encrypt|decrypt --name=... - -`: "sealing" is a
// reversible encoding, so tests can unseal what install wrote.
func (f *fakeSystem) pipe(_ context.Context, stdin []byte, name string, args ...string) ([]byte, error) {
	f.cmds = append(f.cmds, strings.TrimSpace(name+" "+strings.Join(args, " ")))
	f.stdins = append(f.stdins, slices.Clone(stdin))
	if name != "systemd-creds" || !slices.Contains(args, "--name="+secrets.DataKeyName) || !slices.Equal(args[len(args)-2:], []string{"-", "-"}) {
		return nil, fmt.Errorf("unexpected pipe %s %v", name, args)
	}
	switch args[0] {
	case "encrypt":
		if f.credsErr != nil {
			return nil, f.credsErr
		}
		return append([]byte("SEALED:"), hex.EncodeToString(stdin)...), nil
	case "decrypt":
		rest, ok := strings.CutPrefix(string(stdin), "SEALED:")
		if !ok {
			return nil, errors.New("not a credential")
		}
		return hex.DecodeString(rest)
	}
	return nil, fmt.Errorf("unexpected systemd-creds %v", args)
}

// dataKey returns the installed key (sealed or plain) as the daemon would get it.
func (f *fakeSystem) dataKey(t *testing.T) []byte {
	t.Helper()
	if b, err := os.ReadFile(f.path(installSealedKey)); err == nil {
		k, err := f.pipe(context.Background(), b, "systemd-creds", "decrypt", "--name="+secrets.DataKeyName, "-", "-")
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	k, err := os.ReadFile(f.path(installPlainKey))
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func (f *fakeSystem) store(t *testing.T) *secrets.EncryptedStore {
	return secrets.NewEncryptedStore(f.path(installCredsDir), secrets.StaticKey(f.dataKey(t)))
}

func (f *fakeSystem) ran(prefix string) int {
	n := 0
	for _, c := range f.cmds {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

func (f *fakeSystem) path(p string) string { return filepath.Join(f.root, p) }

func actionFor(out *InstallOutput, step, target string) *InstallAction {
	for i := range out.Actions {
		if out.Actions[i].Step == step && (target == "" || out.Actions[i].Target == target) {
			return &out.Actions[i]
		}
	}
	return nil
}

func TestInstallFresh(t *testing.T) {
	f := newFakeSystem(t)
	in := f.installer()
	out, err := in.Install(context.Background(), installOpts{Admins: []string{"alice"}})
	if err != nil {
		t.Fatal(err)
	}
	if !out.Changed || !out.Started || len(out.Admins) != 1 || out.Admins[0] != "alice" {
		t.Fatalf("%+v", out)
	}
	for _, step := range []string{"group", "user", "admin", "binary", "config"} {
		if a := actionFor(out, step, ""); a == nil || !a.Changed {
			t.Errorf("step %s not changed: %+v", step, a)
		}
	}
	// group before user; user creation explicit args
	if f.ran("groupadd --system hearthctl") != 1 || f.ran("useradd --system --gid hearthctl --home-dir /var/lib/hearthctl --no-create-home --shell /usr/sbin/nologin hearthctl") != 1 {
		t.Fatalf("cmds: %v", f.cmds)
	}
	if f.ran("usermod -aG hearthctl alice") != 1 {
		t.Fatalf("cmds: %v", f.cmds)
	}
	if !slices.Contains(f.cmds, "systemctl daemon-reload") || !slices.Contains(f.cmds, "systemctl enable --now hearthctl.service hearthctl-update.path hearthctl-reboot.path") ||
		!slices.Contains(f.cmds, "systemctl enable hearthctl-update-recover.service") {
		t.Fatalf("cmds: %v", f.cmds)
	}

	gid := f.groups["hearthctl"]
	uid := f.users["hearthctl"]
	checks := []struct {
		path string
		mode os.FileMode
		own  [2]int
	}{
		{installConfigDir, 0o770 | os.ModeSetgid, [2]int{0, gid}},
		{installCredsDir, 0o700, [2]int{uid, gid}},
		{installStateDir, 0o750, [2]int{uid, gid}},
		{installUpdateDir, 0o750, [2]int{uid, gid}},
		{installUpdateStateDir, 0o755, [2]int{0, 0}},
		{installUpdateStateDir + "/private", 0o700, [2]int{0, 0}},
		{config.DefaultConfigPath, 0o660, [2]int{0, gid}},
	}
	if installCredsDir != "/var/lib/hearthctl/credentials" {
		t.Fatalf("credentials dir %s", installCredsDir)
	}
	if _, err := os.Stat(f.path("/etc/hearthctl/credentials")); !os.IsNotExist(err) {
		t.Fatal("credentials dir created under /etc/hearthctl")
	}
	// No systemd-creds here: the key file fallback.
	a := actionFor(out, "data-key", "")
	if a == nil || !a.Changed || a.Target != installPlainKey || a.Detail != "key file (systemd-creds unavailable)" {
		t.Fatalf("data-key: %+v", a)
	}
	checks = append(checks, struct {
		path string
		mode os.FileMode
		own  [2]int
	}{installPlainKey, 0o400, [2]int{uid, gid}})
	if k := f.dataKey(t); len(k) != secrets.KeySize {
		t.Fatalf("key length %d", len(k))
	}
	if b, _ := os.ReadFile(f.path(dataKeyDropIn)); !strings.Contains(string(b), "\nLoadCredential=hearthctl-data-key:/etc/hearthctl/data.key\n") {
		t.Fatalf("drop-in:\n%s", b)
	}
	for _, c := range checks {
		fi, err := os.Stat(f.path(c.path))
		if err != nil {
			t.Fatalf("%s: %v", c.path, err)
		}
		if got := fi.Mode() & (os.ModePerm | os.ModeSetgid); got != c.mode {
			t.Errorf("%s mode %v want %v", c.path, got, c.mode)
		}
		if got := f.owners[f.path(c.path)]; got != c.own {
			t.Errorf("%s owner %v want %v", c.path, got, c.own)
		}
	}
	if fi, err := os.Stat(f.path(installBinPath)); err != nil || fi.Mode().Perm() != 0o755 {
		t.Fatalf("binary: %v %v", fi, err)
	}
	if b, _ := os.ReadFile(f.path(installBinPath)); string(b) != "binary-v1" {
		t.Fatalf("binary content %q", b)
	}
	cfg, _ := os.ReadFile(f.path(config.DefaultConfigPath))
	if !strings.Contains(string(cfg), "selfupdate:") || !strings.Contains(string(cfg), "auto: true") {
		t.Fatalf("config lacks selfupdate defaults:\n%s", cfg)
	}
	names, _ := unitNames()
	if len(names) != 6 {
		t.Fatalf("units: %v", names)
	}
	for _, n := range names {
		want, _ := deploy.Systemd.ReadFile("systemd/" + n)
		got, err := os.ReadFile(f.path(filepath.Join(installUnitDir, n)))
		if err != nil || string(got) != string(want) {
			t.Fatalf("unit %s mismatch: %v", n, err)
		}
	}
	if !strings.Contains(strings.Join(out.NextSteps, "\n"), "newgrp hearthctl") {
		t.Fatalf("next steps: %v", out.NextSteps)
	}
}

func TestInstallIdempotent(t *testing.T) {
	f := newFakeSystem(t)
	in := f.installer()
	if _, err := in.Install(context.Background(), installOpts{Admins: []string{"alice"}}); err != nil {
		t.Fatal(err)
	}
	cfgPath := f.path(config.DefaultConfigPath)
	if err := os.WriteFile(cfgPath, []byte("apiVersion: hearthctl/v1\n# mine\n"), 0o660); err != nil {
		t.Fatal(err)
	}
	f.cmds = nil
	out, err := in.Install(context.Background(), installOpts{Admins: []string{"alice"}})
	if err != nil {
		t.Fatal(err)
	}
	if out.Changed {
		for _, a := range out.Actions {
			if a.Changed {
				t.Errorf("changed on re-run: %+v", a)
			}
		}
	}
	for _, p := range []string{"groupadd", "useradd", "usermod", "systemctl restart"} {
		if f.ran(p) != 0 {
			t.Errorf("re-run executed %s: %v", p, f.cmds)
		}
	}
	if b, _ := os.ReadFile(cfgPath); !strings.Contains(string(b), "# mine") {
		t.Fatal("existing config was overwritten")
	}
	if strings.Contains(strings.Join(out.NextSteps, "\n"), "newgrp") {
		t.Fatal("re-login hint repeated although nothing was added")
	}
}

func TestInstallUpgradeRestartsRunningDaemon(t *testing.T) {
	f := newFakeSystem(t)
	in := f.installer()
	if _, err := in.Install(context.Background(), installOpts{}); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(f.exe, []byte("binary-v2"), 0o755)
	f.cmds = nil
	out, err := in.Install(context.Background(), installOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if a := actionFor(out, "binary", ""); a == nil || !a.Changed {
		t.Fatalf("binary not updated: %+v", out.Actions)
	}
	if f.ran("systemctl restart hearthctl.service") != 1 {
		t.Fatalf("cmds: %v", f.cmds)
	}
	if b, _ := os.ReadFile(f.path(installBinPath)); string(b) != "binary-v2" {
		t.Fatalf("binary content %q", b)
	}
	// leftovers of the atomic write must not remain
	ents, _ := os.ReadDir(filepath.Dir(f.path(installBinPath)))
	if len(ents) != 1 {
		t.Fatalf("temp files left: %v", ents)
	}
}

func TestInstallSudoUserDefaultAndNoStart(t *testing.T) {
	f := newFakeSystem(t)
	f.env["SUDO_USER"] = "bob"
	out, err := f.installer().Install(context.Background(), installOpts{NoStart: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Admins) != 1 || out.Admins[0] != "bob" || f.ran("usermod -aG hearthctl bob") != 1 {
		t.Fatalf("%+v %v", out, f.cmds)
	}
	if out.Started || f.ran("systemctl enable") != 0 || f.ran("systemctl daemon-reload") != 1 {
		t.Fatalf("--no-start misbehaved: %+v %v", out, f.cmds)
	}
	// SUDO_USER=root is not an admin
	f2 := newFakeSystem(t)
	f2.env["SUDO_USER"] = "root"
	out, err = f2.installer().Install(context.Background(), installOpts{NoStart: true})
	if err != nil || len(out.Admins) != 0 {
		t.Fatalf("%+v %v", out, err)
	}
}

func TestInstallErrors(t *testing.T) {
	f := newFakeSystem(t)
	in := f.installer()
	in.Euid = 1000
	_, err := in.Install(context.Background(), installOpts{})
	var ae *api.Error
	if !errors.As(err, &ae) || ae.Code != api.CodePermissionDenied || ae.Hint != "sudo hearthctl install" {
		t.Fatalf("%v", err)
	}
	in.Euid = 0
	if _, err = in.Install(context.Background(), installOpts{Admins: []string{"ghost"}}); !errors.As(err, &ae) || ae.Code != api.CodeInvalidArgument {
		t.Fatalf("%v", err)
	}
	if f.ran("groupadd") != 0 {
		t.Fatal("changed the system before validating --admin")
	}
	f.has["systemctl"] = false
	if _, err = in.Install(context.Background(), installOpts{}); !errors.As(err, &ae) || ae.Code != api.CodeUnavailable || !strings.Contains(ae.Hint, "--no-start") {
		t.Fatalf("%v", err)
	}
}

func TestInstallBusyboxFallback(t *testing.T) {
	f := newFakeSystem(t)
	f.has = map[string]bool{"addgroup": true, "adduser": true, "systemctl": true}
	out, err := f.installer().Install(context.Background(), installOpts{Admins: []string{"alice"}})
	if err != nil {
		t.Fatal(err)
	}
	if f.ran("addgroup -S hearthctl") != 1 || f.ran("adduser -S -G hearthctl") != 1 || f.ran("adduser alice hearthctl") != 1 {
		t.Fatalf("cmds: %v (%+v)", f.cmds, out)
	}
}

func TestInstallHandsExistingCredentialsToServiceUser(t *testing.T) {
	f := newFakeSystem(t)
	creds := f.path(installCredsDir)
	os.MkdirAll(creds, 0o755)
	os.WriteFile(filepath.Join(creds, "cloudflare-token"), []byte("t"), 0o644)
	if _, err := f.installer().Install(context.Background(), installOpts{NoStart: true}); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(creds, "cloudflare-token")
	if fi, _ := os.Stat(p); fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", fi.Mode())
	}
	if f.owners[p] != [2]int{f.users[ServiceUser], f.groups[ServiceUser]} {
		t.Fatalf("owner %v", f.owners[p])
	}
}

func TestUninstall(t *testing.T) {
	f := newFakeSystem(t)
	in := f.installer()
	if _, err := in.Install(context.Background(), installOpts{}); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(f.path("/var/lib/hearthctl/status.jsonc"), []byte("{}"), 0o640)

	out, err := in.Uninstall(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	if !out.Changed || out.Purged || len(out.Kept) != 3 {
		t.Fatalf("%+v", out)
	}
	for _, p := range []string{installBinPath, filepath.Join(installUnitDir, "hearthctl.service"), filepath.Join(installUnitDir, "hearthctl-update.path"), dataKeyDropIn} {
		if _, err := os.Stat(f.path(p)); !os.IsNotExist(err) {
			t.Errorf("%s not removed", p)
		}
	}
	for _, p := range []string{config.DefaultConfigPath, "/var/lib/hearthctl/status.jsonc", installPlainKey} {
		if _, err := os.Stat(f.path(p)); err != nil {
			t.Errorf("%s was removed without --purge", p)
		}
	}
	if _, ok := f.users[ServiceUser]; !ok || f.ran("userdel") != 0 {
		t.Fatal("user removed without --purge")
	}

	// idempotent
	if out, err = in.Uninstall(context.Background(), false); err != nil || out.Changed {
		t.Fatalf("second uninstall: %+v %v", out, err)
	}
	// purge
	out, err = in.Uninstall(context.Background(), true)
	if err != nil || !out.Changed || !out.Purged {
		t.Fatalf("%+v %v", out, err)
	}
	for _, p := range []string{installConfigDir, installStateDir, installUpdateStateDir} {
		if _, err := os.Stat(f.path(p)); !os.IsNotExist(err) {
			t.Errorf("%s not purged", p)
		}
	}
	if _, ok := f.users[ServiceUser]; ok {
		t.Error("user not removed by --purge")
	}
	if _, ok := f.groups[ServiceUser]; ok {
		t.Error("group not removed by --purge")
	}
	// uninstall of an unrelated tree is not attempted: only our paths are touched
	in.Euid = 1
	if _, err := in.Uninstall(context.Background(), false); err == nil {
		t.Fatal("uninstall must require root")
	}
}

func TestInstallCommandRequiresRoot(t *testing.T) {
	setupEnv(t)
	f := newFakeSystem(t)
	old := newInstaller
	newInstaller = func(*cliEnv) *Installer { in := f.installer(); in.Euid = 1000; return in }
	t.Cleanup(func() { newInstaller = old })
	for _, cmd := range []string{"install", "uninstall"} {
		r := exec(t, "", cmd, "--json")
		e := r.errDoc(t)
		if r.code != 5 || e.Code != api.CodePermissionDenied || e.Hint != "sudo hearthctl "+cmd {
			t.Fatalf("%s: %+v %+v", cmd, r, e)
		}
	}
}

func TestInstallCommandJSON(t *testing.T) {
	setupEnv(t)
	f := newFakeSystem(t)
	old := newInstaller
	newInstaller = func(*cliEnv) *Installer { return f.installer() }
	t.Cleanup(func() { newInstaller = old })

	r := exec(t, "", "install", "--admin", "alice", "--no-start", "--json")
	var out InstallOutput
	r.decode(t, &out)
	if r.code != 0 || !out.Changed || out.Started || len(out.Actions) == 0 || out.Admins[0] != "alice" {
		t.Fatalf("%+v %+v", r, out)
	}
	r = exec(t, "", "install", "--admin", "alice", "--no-start", "--json")
	out = InstallOutput{}
	r.decode(t, &out)
	if r.code != 0 || out.Changed {
		t.Fatalf("second run changed something: %+v", out)
	}
	r = exec(t, "", "uninstall", "--json")
	var un UninstallOutput
	r.decode(t, &un)
	if r.code != 0 || !un.Changed || un.Purged {
		t.Fatalf("%+v %+v", r, un)
	}
	// human output works too
	if r = exec(t, "", "install", "--no-start"); r.code != 0 || !strings.Contains(r.out, "STEP") {
		t.Fatalf("%+v", r)
	}
}

// A member of group hearthctl (who can write /etc/hearthctl) or the daemon
// user (who owns /var/lib/hearthctl) plants links; a root-run install must
// refuse instead of chmod/chown-ing or reading through them.
func TestInstallRefusesPlantedLinks(t *testing.T) {
	victimDir := t.TempDir()
	os.Chmod(victimDir, 0o755)
	victim := filepath.Join(victimDir, "shadow")
	os.WriteFile(victim, []byte("root:x:..."), 0o600)

	cases := map[string]func(f *fakeSystem){
		"config symlink": func(f *fakeSystem) {
			os.Remove(f.path(config.DefaultConfigPath))
			os.Symlink(victim, f.path(config.DefaultConfigPath))
		},
		"config hardlink": func(f *fakeSystem) {
			os.Remove(f.path(config.DefaultConfigPath))
			if err := os.Link(victim, f.path(config.DefaultConfigPath)); err != nil {
				t.Skip("hard links not permitted here:", err)
			}
		},
		"config fifo": func(f *fakeSystem) {
			os.Remove(f.path(config.DefaultConfigPath))
			syscall.Mkfifo(f.path(config.DefaultConfigPath), 0o600)
		},
		"credentials dir symlink": func(f *fakeSystem) {
			os.RemoveAll(f.path(installCredsDir))
			os.Symlink(victimDir, f.path(installCredsDir))
		},
		"credential file symlink": func(f *fakeSystem) {
			os.Symlink(victim, f.path(filepath.Join(installCredsDir, "cloudflare-token")))
		},
		"data key symlink": func(f *fakeSystem) {
			os.Remove(f.path(installPlainKey))
			os.Symlink(victim, f.path(installPlainKey))
		},
		"credstore symlink": func(f *fakeSystem) {
			os.RemoveAll(f.path(installCredstoreDir))
			os.Symlink(victimDir, f.path(installCredstoreDir))
		},
		"update dir symlink": func(f *fakeSystem) {
			os.RemoveAll(f.path(installUpdateDir))
			os.Symlink(victimDir, f.path(installUpdateDir))
		},
		"config dir symlink": func(f *fakeSystem) {
			os.RemoveAll(f.path(installConfigDir))
			os.Symlink(victimDir, f.path(installConfigDir))
		},
	}
	for name, plant := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFakeSystem(t)
			in := f.installer()
			if _, err := in.Install(context.Background(), installOpts{NoStart: true}); err != nil {
				t.Fatal(err)
			}
			plant(f)
			f.owners = map[string][2]int{}
			done := make(chan error, 1)
			go func() { _, err := in.Install(context.Background(), installOpts{NoStart: true}); done <- err }()
			var err error
			select {
			case err = <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("install blocked")
			}
			var ae *api.Error
			if !errors.As(normalize(err), &ae) || ae.Code != api.CodePermissionDenied || !strings.Contains(ae.Hint, "symlink or unexpected file") {
				t.Fatalf("err = %v", err)
			}
			if fi, _ := os.Stat(victim); fi.Mode().Perm() != 0o600 {
				t.Fatalf("victim file mode changed: %v", fi.Mode())
			}
			if fi, _ := os.Stat(victimDir); fi.Mode().Perm() != 0o755 {
				t.Fatalf("victim dir mode changed: %v", fi.Mode())
			}
			if b, _ := os.ReadFile(victim); string(b) != "root:x:..." {
				t.Fatal("victim modified")
			}
			for p := range f.owners {
				if strings.HasPrefix(p, victimDir) {
					t.Fatalf("chowned %s", p)
				}
			}
			if ents, _ := os.ReadDir(victimDir); len(ents) != 1 {
				t.Fatalf("wrote into the victim dir: %v", ents)
			}
		})
	}
}

func TestUninstallPurgeDoesNotFollowSymlinks(t *testing.T) {
	f := newFakeSystem(t)
	in := f.installer()
	if _, err := in.Install(context.Background(), installOpts{}); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	os.WriteFile(filepath.Join(outside, "keep"), []byte("k"), 0o600)
	os.Symlink(outside, f.path("/var/lib/hearthctl/link"))
	os.Symlink(outside, f.path("/etc/hearthctl/link"))
	if _, err := in.Uninstall(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(outside, "keep")); err != nil {
		t.Fatal("purge followed a symlink")
	}
}
