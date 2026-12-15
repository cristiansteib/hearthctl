package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	osexec "os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/cristiansteib/hearthctl/deploy"
	"github.com/cristiansteib/hearthctl/internal/api"
	"github.com/cristiansteib/hearthctl/internal/config"
	"github.com/cristiansteib/hearthctl/internal/safefs"
	"github.com/cristiansteib/hearthctl/internal/secrets"
	"github.com/cristiansteib/hearthctl/internal/update"
)

// Fixed system locations (see docs/DESIGN.md, "Users and permissions").
//
// /etc/hearthctl is writable by the hearthctl group and /var/lib/hearthctl by
// the daemon user, so everything install and uninstall do below them goes
// through safefs: no symlink, FIFO or hard link planted there is followed;
// they are refused with permission_denied instead.
const (
	installBinPath        = "/usr/local/bin/hearthctl"
	installUnitDir        = "/etc/systemd/system"
	installConfigDir      = "/etc/hearthctl"
	installCredsDir       = config.DefaultSecretsDir // /var/lib/hearthctl/credentials
	installStateDir       = "/var/lib/hearthctl"
	installUpdateDir      = update.DefaultRequestDir // /var/lib/hearthctl/update (daemon-owned)
	installUpdateStateDir = update.DefaultStateDir   // /var/lib/hearthctl-update (root-only)

	// Data key: sealed credential (root:root 0600 in a root:root 0700 credstore)
	// or the fallback key file (hearthctl:hearthctl 0400), both in /etc/hearthctl,
	// and the drop-in that hands it to the daemon as a systemd credential.
	installCredstoreDir = installConfigDir + "/" + secrets.SealedDirName
	installSealedKey    = installCredstoreDir + "/" + secrets.DataKeyName
	installPlainKey     = installConfigDir + "/" + secrets.PlainKeyName
	dataKeyDropIn       = installUnitDir + "/hearthctl.service.d/data-key.conf"

	daemonUnit     = "hearthctl.service"
	updatePathUnit = "hearthctl-update.path"
	rebootPathUnit = "hearthctl-reboot.path"
	recoverUnit    = "hearthctl-update-recover.service"
)

// InstallAction is one step of install/uninstall and whether it changed anything.
type InstallAction struct {
	Step    string `json:"step"`
	Target  string `json:"target,omitempty"`
	Changed bool   `json:"changed"`
	Detail  string `json:"detail,omitempty"`
}

// InstallOutput is the JSON shape of `hearthctl install`.
type InstallOutput struct {
	Changed   bool            `json:"changed"`
	Version   string          `json:"version"`
	Started   bool            `json:"started"`
	Admins    []string        `json:"admins"`
	Actions   []InstallAction `json:"actions"`
	NextSteps []string        `json:"nextSteps"`
}

// UninstallOutput is the JSON shape of `hearthctl uninstall`.
type UninstallOutput struct {
	Changed bool            `json:"changed"`
	Purged  bool            `json:"purged"`
	Actions []InstallAction `json:"actions"`
	Kept    []string        `json:"kept"`
}

// Installer performs the privileged system setup. Everything that touches the
// outside world is a field, so tests run it against a temp "root" with a fake
// command runner and fake user database.
type Installer struct {
	Root    string // path prefix for every filesystem path ("" = real system)
	Euid    int
	Exe     string // path of the running executable
	Version string
	Env     func(string) string

	// Run executes a command (name + explicit args) and returns its combined output.
	Run func(ctx context.Context, name string, args ...string) ([]byte, error)
	// Pipe executes a command with stdin and returns its stdout only (stderr
	// goes into the error). Key material only ever travels through it, never
	// through argv, the environment or a temp file.
	Pipe func(ctx context.Context, stdin []byte, name string, args ...string) ([]byte, error)
	// Has reports whether a command is available.
	Has func(name string) bool

	LookupUser func(name string) (uid, gid int, ok bool)
	// LookupHome returns a user's home directory (nil: the agent-skill step is skipped).
	LookupHome  func(name string) (home string, ok bool)
	LookupGroup func(name string) (gid int, ok bool)
	// Chown and Owner work on an open file or directory (fchown/fstat), never
	// on a path that could be swapped for a symlink in between.
	Chown func(f *os.File, uid, gid int) error
	Owner func(f *os.File) (uid, gid int, ok bool)
}

func newSystemInstaller(version string) *Installer {
	exe, _ := os.Executable()
	return &Installer{
		Euid:    os.Geteuid(),
		Exe:     exe,
		Version: version,
		Env:     os.Getenv,
		Run: func(ctx context.Context, name string, args ...string) ([]byte, error) {
			return osexec.CommandContext(ctx, name, args...).CombinedOutput()
		},
		Pipe: pipeCommand,
		Has:  func(name string) bool { _, err := osexec.LookPath(name); return err == nil },
		LookupUser: func(name string) (int, int, bool) {
			u, err := user.Lookup(name)
			if err != nil {
				return 0, 0, false
			}
			uid, e1 := strconv.Atoi(u.Uid)
			gid, e2 := strconv.Atoi(u.Gid)
			return uid, gid, e1 == nil && e2 == nil
		},
		LookupHome: func(name string) (string, bool) {
			u, err := user.Lookup(name)
			if err != nil || u.HomeDir == "" {
				return "", false
			}
			return u.HomeDir, true
		},
		LookupGroup: func(name string) (int, bool) {
			g, err := user.LookupGroup(name)
			if err != nil {
				return 0, false
			}
			gid, err := strconv.Atoi(g.Gid)
			return gid, err == nil
		},
		Chown: func(f *os.File, uid, gid int) error { return f.Chown(uid, gid) },
		Owner: func(f *os.File) (int, int, bool) {
			info, err := safefs.Stat(f)
			return info.UID, info.GID, err == nil
		},
	}
}

// newInstaller is a seam for tests.
var newInstaller = func(e *cliEnv) *Installer { return newSystemInstaller(e.version) }

func (in *Installer) p(path string) string { return filepath.Join(in.Root, path) }

func (in *Installer) requireRoot(hint string) error {
	if in.Euid != 0 {
		return newErr(api.CodePermissionDenied, hint, "this command must run as root")
	}
	return nil
}

func (in *Installer) run(ctx context.Context, name string, args ...string) error {
	out, err := in.Run(ctx, name, args...)
	if err != nil {
		return fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

// ---- Install ----

type installOpts struct {
	Admins  []string
	NoStart bool
}

// Install is idempotent: every step checks current state and only changes
// what differs, and reports it in the returned actions.
func (in *Installer) Install(ctx context.Context, o installOpts) (*InstallOutput, error) {
	if err := in.requireRoot("sudo hearthctl install"); err != nil {
		return nil, err
	}
	unlock, err := in.lockUpdates()
	if err != nil {
		return nil, err
	}
	defer unlock()
	out := &InstallOutput{Version: in.Version, NextSteps: []string{}}
	var steps actionLog
	defer func() { out.Actions, out.Changed = steps.result() }()

	admins := dedupe(o.Admins)
	if su := in.Env("SUDO_USER"); len(admins) == 0 && su != "" && su != "root" {
		admins = []string{su}
	}
	for _, a := range admins {
		if _, _, ok := in.LookupUser(a); !ok {
			return nil, newErr(api.CodeInvalidArgument, "pass an existing local user to --admin", "admin user %q does not exist", a)
		}
	}
	out.Admins = admins

	// 1. group + user
	_, groupOK := in.LookupGroup(ServiceUser)
	a, err := in.ensure(ctx, InstallAction{Step: "group", Target: ServiceUser}, !groupOK, [][]string{
		{"groupadd", "--system", ServiceUser},
		{"addgroup", "-S", ServiceUser}, // busybox
	}, "create the group by hand: groupadd --system "+ServiceUser, "cannot create group")
	if err != nil {
		return nil, err
	}
	steps.add(a)
	_, _, userOK := in.LookupUser(ServiceUser)
	a, err = in.ensure(ctx, InstallAction{Step: "user", Target: ServiceUser}, !userOK, [][]string{
		{"useradd", "--system", "--gid", ServiceUser, "--home-dir", installStateDir, "--no-create-home", "--shell", "/usr/sbin/nologin", ServiceUser},
		{"adduser", "-S", "-G", ServiceUser, "-h", installStateDir, "-H", "-s", "/sbin/nologin", ServiceUser}, // busybox
	}, "create the user by hand: useradd --system --gid "+ServiceUser+" --no-create-home "+ServiceUser, "cannot create user")
	if err != nil {
		return nil, err
	}
	steps.add(a)
	svcUID, svcGID, ok := in.LookupUser(ServiceUser)
	if !ok {
		return nil, newErr(api.CodeInternal, "", "user %s not found after creating it", ServiceUser)
	}

	// 2. admins
	var added []string
	for _, adm := range admins {
		ids, err := in.Run(ctx, "id", "-nG", adm)
		member := err == nil && slices.Contains(strings.Fields(string(ids)), ServiceUser)
		a, err := in.ensure(ctx, InstallAction{Step: "admin", Target: adm}, !member, [][]string{
			{"usermod", "-aG", ServiceUser, adm},
			{"adduser", adm, ServiceUser}, // busybox
		}, "add the user by hand: usermod -aG "+ServiceUser+" "+adm, fmt.Sprintf("cannot add %s to group %s", adm, ServiceUser))
		if err != nil {
			return nil, err
		}
		if a.Changed {
			a.Detail = "added to group " + ServiceUser
			added = append(added, adm)
		}
		steps.add(a)
	}

	// 3. binary
	binAct, err := in.ensureBinary()
	if err != nil {
		return nil, err
	}
	steps.add(binAct)

	// 4. directories, credentials, config
	acts, err := in.ensureLayout(svcUID, svcGID)
	steps.add(acts...)
	if err != nil {
		return nil, err
	}

	// 5. data key (sealed with systemd-creds, else a key file)
	keyAct, sealed, err := in.ensureDataKey(ctx, svcUID, svcGID)
	if err != nil {
		return nil, err
	}
	steps.add(keyAct)

	// 6. units (+ the drop-in that loads the data key)
	unitsChanged := false
	names, err := unitNames()
	if err != nil {
		return nil, err
	}
	for _, n := range names {
		a, err := in.ensureUnit(n)
		if err != nil {
			return nil, err
		}
		steps.add(a)
		unitsChanged = unitsChanged || a.Changed
	}
	a, err = in.ensureDataKeyDropIn(sealed)
	if err != nil {
		return nil, err
	}
	steps.add(a)
	unitsChanged = unitsChanged || a.Changed

	// 7. AppArmor: where unprivileged user namespaces are restricted (Ubuntu
	//    23.10 and later), allow them for hearthctl only, for controller
	//    isolation.
	if a, ok, err := in.ensureAppArmor(ctx); err != nil {
		return nil, err
	} else if ok {
		steps.add(a)
	}

	const journalHint = "check `journalctl -u hearthctl`"
	systemctl := func(hint string, args ...string) error {
		if err := in.run(ctx, "systemctl", args...); err != nil {
			return newErr(api.CodeInternal, hint, "%v", err)
		}
		return nil
	}
	hasSystemctl := in.Has("systemctl")
	switch {
	case o.NoStart:
		if hasSystemctl && unitsChanged {
			if err := systemctl("", "daemon-reload"); err != nil {
				return nil, err
			}
			steps.add(InstallAction{Step: "systemd-reload", Changed: true})
		}
		steps.add(InstallAction{Step: "start", Target: daemonUnit, Detail: "skipped (--no-start)"})
		out.NextSteps = append(out.NextSteps, "sudo systemctl enable "+recoverUnit+" && sudo systemctl enable --now "+daemonUnit+" "+updatePathUnit+" "+rebootPathUnit)
	case !hasSystemctl:
		return nil, newErr(api.CodeUnavailable, "install systemd, or pass --no-start to only lay down files", "systemctl not found; cannot start the service")
	default:
		wasActive := in.run(ctx, "systemctl", "is-active", "--quiet", daemonUnit) == nil
		if err := systemctl("", "daemon-reload"); err != nil {
			return nil, err
		}
		steps.add(InstallAction{Step: "systemd-reload", Changed: unitsChanged})
		// Boot-time recovery of an interrupted self-update; runs before the daemon.
		if err := systemctl("", "enable", recoverUnit); err != nil {
			return nil, err
		}
		if err := systemctl(journalHint, "enable", "--now", daemonUnit, updatePathUnit, rebootPathUnit); err != nil {
			return nil, err
		}
		steps.add(InstallAction{Step: "enable", Target: daemonUnit + " " + updatePathUnit + " " + rebootPathUnit, Changed: !wasActive})
		if wasActive && (binAct.Changed || unitsChanged) {
			if err := systemctl(journalHint, "restart", daemonUnit); err != nil {
				return nil, err
			}
			steps.add(InstallAction{Step: "restart", Target: daemonUnit, Changed: true, Detail: "binary or unit changed"})
		}
		out.Started = true
	}

	// 7. agent skill for admins who use Claude Code (never written as root).
	for _, adm := range admins {
		steps.add(in.ensureAgentSkill(ctx, adm))
	}

	if len(added) > 0 {
		out.NextSteps = append(out.NextSteps, fmt.Sprintf("%s: log out and back in (or run `newgrp %s`) so the new %s group membership takes effect", strings.Join(added, ", "), ServiceUser, ServiceUser))
	}
	if len(admins) == 0 {
		out.NextSteps = append(out.NextSteps, "no admin user was added: run `sudo usermod -aG "+ServiceUser+" <user>` so a non-root user can run hearthctl without sudo")
	}
	out.NextSteps = append(out.NextSteps,
		"hearthctl auth cloudflare          # store the Cloudflare API token (no sudo needed)",
		"hearthctl create rec <fqdn>         # zone is found automatically",
		"hearthctl check ddns && hearthctl enable ddns",
		"hearthctl status",
	)
	return out, nil
}

// actionLog collects the actions of Install or Uninstall.
type actionLog struct {
	acts    []InstallAction
	changed bool
}

func (l *actionLog) add(acts ...InstallAction) {
	for _, a := range acts {
		l.acts = append(l.acts, a)
		l.changed = l.changed || a.Changed
	}
}

// result returns the actions (never nil) and whether any changed something.
func (l *actionLog) result() ([]InstallAction, bool) {
	if l.acts == nil {
		return []InstallAction{}, l.changed
	}
	return l.acts, l.changed
}

// dedupe drops empty and repeated entries; the result is never nil.
func dedupe(in []string) []string {
	out := []string{}
	for _, s := range in {
		if s != "" && !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out
}

// ensure runs the first available of cmds when needed (creating or removing
// a system user or group, or a group membership) and reports it as act. On
// failure the error is "<what>: <cause>" with hint.
func (in *Installer) ensure(ctx context.Context, act InstallAction, needed bool, cmds [][]string, hint, what string) (InstallAction, error) {
	if !needed {
		return act, nil
	}
	if err := in.firstOf(ctx, cmds); err != nil {
		return act, newErr(api.CodeInternal, hint, "%s: %v", what, err)
	}
	act.Changed = true
	return act, nil
}

// firstOf runs the first available command line that succeeds.
func (in *Installer) firstOf(ctx context.Context, cmds [][]string) error {
	var errs []error
	for _, c := range cmds {
		if !in.Has(c[0]) {
			continue
		}
		err := in.run(ctx, c[0], c[1:]...)
		if err == nil {
			return nil
		}
		errs = append(errs, err)
	}
	if len(errs) == 0 {
		return fmt.Errorf("none of %s found", cmdNames(cmds))
	}
	return errors.Join(errs...)
}

func cmdNames(cmds [][]string) string {
	var n []string
	for _, c := range cmds {
		n = append(n, c[0])
	}
	return strings.Join(n, ", ")
}

func (in *Installer) ensureBinary() (InstallAction, error) {
	dst := in.p(installBinPath)
	act := InstallAction{Step: "binary", Target: installBinPath}
	src := in.Exe
	if src == "" {
		return act, newErr(api.CodeInternal, "", "cannot determine the running executable")
	}
	if rs, err := filepath.EvalSymlinks(src); err == nil {
		src = rs
	}
	if rd, err := filepath.EvalSymlinks(dst); err == nil && rd == src {
		if fi, err := os.Lstat(dst); err == nil && fi.Mode()&os.ModeSymlink != 0 {
			act.Detail = "symlink to the running executable, left as is"
			return act, nil
		}
		act.Detail = "already running from this path"
		return act, in.fixFile(dst, 0, 0, 0o755)
	}
	data, err := os.ReadFile(src)
	if err != nil {
		return act, err
	}
	if have, err := os.ReadFile(dst); err == nil && bytes.Equal(have, data) {
		act.Detail = "identical, kept"
		return act, in.fixFile(dst, 0, 0, 0o755)
	}
	if err := in.writeRoot(dst, data, 0o755); err != nil {
		return act, err
	}
	act.Changed = true
	return act, nil
}

// fixFile makes sure an existing file in a root-owned directory has the
// given owner and mode.
func (in *Installer) fixFile(path string, uid, gid int, mode os.FileMode) error {
	d, err := safefs.OpenDir(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer d.Close()
	_, err = in.fixFileAt(d, filepath.Base(path), uid, gid, mode)
	return err
}

// fixFileAt opens name in d without following a symlink (it must be a
// regular file with a single link) and fixes its mode and owner through the
// descriptor. changed reports whether anything was modified.
func (in *Installer) fixFileAt(d *safefs.Dir, name string, uid, gid int, mode os.FileMode) (changed bool, err error) {
	f, err := d.OpenFile(name, os.O_RDONLY, 0)
	if err != nil {
		return false, err
	}
	defer f.Close()
	info, err := safefs.Stat(f)
	if err != nil {
		return false, err
	}
	if info.Mode&(fs.ModePerm|fs.ModeSetuid|fs.ModeSetgid|fs.ModeSticky) != mode {
		if err := f.Chmod(mode); err != nil {
			return false, err
		}
		changed = true
	}
	if u, g, ok := in.Owner(f); !ok || u != uid || g != gid {
		if err := in.Chown(f, uid, gid); err != nil {
			return false, err
		}
		changed = true
	}
	return changed, nil
}

// writeRoot atomically writes data to path in a root-owned directory
// (created if missing), owned by root:root.
func (in *Installer) writeRoot(path string, data []byte, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return safefs.WriteFileAtomic(path, data, mode, func(f *os.File) error { return in.Chown(f, 0, 0) })
}

// ensureLayout creates or fixes every directory, the credentials' ownership
// and the config, all symlink-safe. It returns the actions done so far, also
// on error.
func (in *Installer) ensureLayout(svcUID, svcGID int) (acts []InstallAction, err error) {
	var closers []*safefs.Dir
	defer func() {
		for _, d := range closers {
			d.Close()
		}
	}()
	dir := func(parent *safefs.Dir, path string, uid, gid int, mode os.FileMode) *safefs.Dir {
		if err != nil {
			return nil
		}
		var d *safefs.Dir
		var a InstallAction
		if parent == nil {
			d, a, err = in.ensureTopDir(path, uid, gid, mode)
		} else {
			d, a, err = in.ensureSubDir(parent, path, uid, gid, mode)
		}
		if err == nil {
			acts = append(acts, a)
			closers = append(closers, d)
		}
		return d
	}
	etc := dir(nil, installConfigDir, 0, svcGID, 0o770|os.ModeSetgid)
	state := dir(nil, installStateDir, svcUID, svcGID, 0o750)
	creds := dir(state, installCredsDir, svcUID, svcGID, 0o700)
	dir(state, installUpdateDir, svcUID, svcGID, 0o750)
	ust := dir(nil, installUpdateStateDir, 0, 0, 0o755)
	dir(ust, filepath.Join(installUpdateStateDir, update.PrivateDir), 0, 0, 0o700)
	if err != nil {
		return acts, err
	}
	for _, f := range []func() (InstallAction, error){
		func() (InstallAction, error) { return in.ensureCredsOwnership(creds, svcUID, svcGID) },
		func() (InstallAction, error) { return in.ensureConfig(etc, svcGID) },
	} {
		a, err := f()
		if err != nil {
			return acts, err
		}
		acts = append(acts, a)
	}
	return acts, nil
}

// ensureTopDir is ensureSubDir in path's parent, a root-owned system
// directory (/etc, /var/lib) that is created if missing (temp roots in tests).
func (in *Installer) ensureTopDir(path string, uid, gid int, mode os.FileMode) (*safefs.Dir, InstallAction, error) {
	parent := in.p(filepath.Dir(path))
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return nil, InstallAction{Step: "directory", Target: path}, err
	}
	pd, err := safefs.OpenDir(parent)
	if err != nil {
		return nil, InstallAction{Step: "directory", Target: path}, err
	}
	defer pd.Close()
	return in.ensureSubDir(pd, path, uid, gid, mode)
}

// ensureSubDir opens (creating it 0700 first if missing) the directory
// filepath.Base(path) in parent, refusing a symlink or non-directory, and
// fixes its mode and owner through the descriptor.
func (in *Installer) ensureSubDir(parent *safefs.Dir, path string, uid, gid int, mode os.FileMode) (*safefs.Dir, InstallAction, error) {
	act := InstallAction{Step: "directory", Target: path}
	d, created, err := parent.MkdirOpen(filepath.Base(path), 0o700)
	if err != nil {
		return nil, act, err
	}
	act.Changed = created
	info, err := d.Stat()
	if err == nil && info.Mode&(fs.ModePerm|fs.ModeSetgid) != mode {
		err = d.Chmod(mode) // Chmod, not Mkdir: umask must not apply
		act.Changed = true
	}
	if u, g, ok := in.Owner(d.File()); err == nil && (!ok || u != uid || g != gid) {
		err = in.Chown(d.File(), uid, gid)
		act.Changed = true
	}
	if err != nil {
		d.Close()
		return nil, act, err
	}
	return d, act, nil
}

// ensureCredsOwnership hands credential files (e.g. written by root while the
// daemon was down) to the service user, so the unprivileged daemon can read
// them. Anything but a regular file is refused.
func (in *Installer) ensureCredsOwnership(creds *safefs.Dir, uid, gid int) (InstallAction, error) {
	act := InstallAction{Step: "credentials-ownership", Target: installCredsDir}
	names, err := creds.Names()
	if err != nil {
		return act, err
	}
	slices.Sort(names)
	n := 0
	for _, name := range names {
		changed, err := in.fixFileAt(creds, name, uid, gid, 0o600)
		if errors.Is(err, fs.ErrNotExist) { // renamed away by the daemon meanwhile
			continue
		}
		if err != nil {
			return act, err
		}
		if changed {
			n++
		}
	}
	if n > 0 {
		act.Changed = true
		act.Detail = fmt.Sprintf("%d file(s) handed to %s", n, ServiceUser)
	}
	return act, nil
}

func (in *Installer) ensureConfig(etc *safefs.Dir, gid int) (InstallAction, error) {
	act := InstallAction{Step: "config", Target: config.DefaultConfigPath}
	name := filepath.Base(config.DefaultConfigPath)
	// root:hearthctl 0660, so group members can edit it.
	_, err := etc.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		err = etc.WriteFile(name, []byte(defaultConfigTemplate), 0o660, func(f *os.File) error { return in.Chown(f, 0, gid) })
		if err != nil {
			return act, err
		}
		act.Changed = true
		act.Detail = "wrote default config"
		_, err = in.fixFileAt(etc, name, 0, gid, 0o660) // already right; verifies what got renamed in
		return act, err
	}
	if err != nil {
		return act, err
	}
	act.Detail = "kept existing"
	changed, err := in.fixFileAt(etc, name, 0, gid, 0o660)
	act.Changed = changed
	return act, err
}

func unitNames() ([]string, error) {
	ents, err := fs.ReadDir(deploy.Systemd, "systemd")
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range ents {
		if !e.IsDir() {
			names = append(names, e.Name())
		}
	}
	slices.Sort(names)
	return names, nil
}

func unitPaths(names []string) []string {
	out := make([]string, len(names))
	for i, n := range names {
		out[i] = filepath.Join(installUnitDir, n)
	}
	return out
}

func (in *Installer) ensureUnit(name string) (InstallAction, error) {
	act := InstallAction{Step: "unit", Target: filepath.Join(installUnitDir, name)}
	want, err := deploy.Systemd.ReadFile("systemd/" + name)
	if err != nil {
		return act, err
	}
	dst := in.p(act.Target)
	if have, err := os.ReadFile(dst); err == nil && bytes.Equal(have, want) {
		return act, in.fixFile(dst, 0, 0, 0o644)
	}
	if err := in.writeRoot(dst, want, 0o644); err != nil {
		return act, err
	}
	act.Changed = true
	return act, nil
}

// ---- Uninstall ----

// Uninstall reverses Install. Without purge it keeps /etc/hearthctl and
// /var/lib/hearthctl; with purge it also removes them and the system user and
// group. It never touches other data.
func (in *Installer) Uninstall(ctx context.Context, purge bool) (*UninstallOutput, error) {
	if err := in.requireRoot("sudo hearthctl uninstall"); err != nil {
		return nil, err
	}
	out := &UninstallOutput{Purged: purge, Kept: []string{}}
	var steps actionLog
	defer func() { out.Actions, out.Changed = steps.result() }()
	names, err := unitNames()
	if err != nil {
		return nil, err
	}

	if in.Has("systemctl") {
		// Best effort: the units may not exist (re-run) or be inactive.
		// Order matters: first the trigger, then any update it already
		// started (it restarts the daemon when it finishes), then the daemon.
		_ = in.run(ctx, "systemctl", "disable", "--now", updatePathUnit, rebootPathUnit)
		_ = in.run(ctx, "systemctl", "stop", "hearthctl-update.service")
		_ = in.run(ctx, "systemctl", "disable", "--now", daemonUnit, recoverUnit)
		steps.add(InstallAction{Step: "stop", Target: daemonUnit + " " + updatePathUnit})
	}
	removed := false
	for _, target := range append(unitPaths(names), dataKeyDropIn) {
		ch, err := removeIfExists(in.p(target))
		if err != nil {
			return nil, err
		}
		removed = removed || ch
		steps.add(InstallAction{Step: "unit", Target: target, Changed: ch})
	}
	_ = os.Remove(in.p(filepath.Dir(dataKeyDropIn))) // only if empty: an admin's own drop-ins stay
	if ch, err := removeIfExists(in.p(appArmorProfile)); err != nil {
		return nil, err
	} else if ch {
		if in.Has("apparmor_parser") {
			_ = in.run(ctx, "apparmor_parser", "-R", appArmorProfileName)
		}
		steps.add(InstallAction{Step: "apparmor", Target: appArmorProfile, Changed: true})
	}
	if removed && in.Has("systemctl") {
		if err := in.run(ctx, "systemctl", "daemon-reload"); err != nil {
			return nil, newErr(api.CodeInternal, "", "%v", err)
		}
		steps.add(InstallAction{Step: "systemd-reload", Changed: true})
	}
	ch, err := removeIfExists(in.p(installBinPath))
	if err != nil {
		return nil, err
	}
	steps.add(InstallAction{Step: "binary", Target: installBinPath, Changed: ch})

	if !purge {
		out.Kept = []string{installConfigDir, installStateDir, installUpdateStateDir}
		return out, nil
	}
	// Remove the trees without following any symlink planted inside them.
	for _, d := range []string{installConfigDir, installStateDir, installUpdateStateDir} {
		a, err := in.removeTree(d)
		if err != nil {
			return nil, err
		}
		steps.add(a)
	}
	if _, err := removeIfExists(in.p(update.DefaultLockPath)); err != nil {
		return nil, err
	}
	svcUID, _, userOK := in.LookupUser(ServiceUser)
	if userOK {
		// userdel refuses while a process of the user is still exiting.
		in.waitNoProcesses(ctx, svcUID, 15*time.Second)
	}
	a, err := in.ensure(ctx, InstallAction{Step: "user", Target: ServiceUser}, userOK,
		[][]string{{"userdel", ServiceUser}, {"deluser", ServiceUser}}, "remove it by hand: userdel "+ServiceUser, "cannot remove user")
	if err != nil {
		return nil, err
	}
	steps.add(a)
	_, groupOK := in.LookupGroup(ServiceUser)
	a, err = in.ensure(ctx, InstallAction{Step: "group", Target: ServiceUser}, groupOK,
		[][]string{{"groupdel", ServiceUser}, {"delgroup", ServiceUser}}, "remove it by hand: groupdel "+ServiceUser, "cannot remove group")
	if err != nil {
		return nil, err
	}
	steps.add(a)
	return out, nil
}

// waitNoProcesses waits up to max until no process in /proc runs as uid.
func (in *Installer) waitNoProcesses(ctx context.Context, uid int, max time.Duration) {
	deadline := time.Now().Add(max)
	for time.Now().Before(deadline) && ctx.Err() == nil && hasProcessOf(in.p("/proc"), uid) {
		time.Sleep(200 * time.Millisecond)
	}
}

// hasProcessOf reports whether any /proc/<pid> directory is owned by uid.
func hasProcessOf(proc string, uid int) bool {
	ents, err := os.ReadDir(proc)
	if err != nil {
		return false
	}
	for _, e := range ents {
		if _, err := strconv.Atoi(e.Name()); err != nil || !e.IsDir() {
			continue
		}
		if fi, err := os.Lstat(filepath.Join(proc, e.Name())); err == nil {
			if st, ok := fi.Sys().(*syscall.Stat_t); ok && int(st.Uid) == uid {
				return true
			}
		}
	}
	return false
}

// removeTree removes path (whose parent is a root-owned system directory)
// and everything below it, symlink-safe.
func (in *Installer) removeTree(path string) (InstallAction, error) {
	act := InstallAction{Step: "directory", Target: path}
	parent, err := safefs.OpenDir(in.p(filepath.Dir(path)))
	if errors.Is(err, fs.ErrNotExist) {
		return act, nil
	}
	if err != nil {
		return act, err
	}
	defer parent.Close()
	if _, err := parent.Lstat(filepath.Base(path)); errors.Is(err, fs.ErrNotExist) {
		return act, nil
	}
	act.Changed = true
	return act, parent.RemoveAll(filepath.Base(path))
}

func removeIfExists(path string) (bool, error) {
	err := os.Remove(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// ---- cobra wiring ----

func newInstallCmd(e *cliEnv) *cobra.Command {
	var admins []string
	var noStart, refreshUnits bool
	cmd := &cobra.Command{
		Use:   "install",
		Short: "Install hearthctl as a system service (root; idempotent): user, directories, binary, systemd units",
		Args:  cobra.NoArgs,
		RunE: e.runE(func(cmd *cobra.Command, args []string) error {
			in := newInstaller(e)
			ctx, cancel := context.WithTimeout(cmd.Context(), 5*time.Minute)
			defer cancel()
			var out *InstallOutput
			var err error
			if refreshUnits {
				out, err = in.RefreshUnits(ctx)
			} else {
				out, err = in.Install(ctx, installOpts{Admins: admins, NoStart: noStart})
			}
			if err != nil {
				return err
			}
			return e.p().emit(out, func(w io.Writer) {
				renderActions(w, "installed", out.Changed, out.Actions)
				renderNext(w, out.NextSteps)
			})
		}),
	}
	cmd.Flags().StringArrayVar(&admins, "admin", nil, "user to add to the hearthctl group so they can use hearthctl without sudo (repeatable; default $SUDO_USER)")
	cmd.Flags().BoolVar(&noStart, "no-start", false, "write files and units but do not enable or start the services")
	cmd.Flags().BoolVar(&refreshUnits, "refresh-units", false, "only rewrite the systemd units and the AppArmor profile, and restart the service if they changed (run by self-update)")
	_ = cmd.Flags().MarkHidden("refresh-units")
	return annotate(cmd, "no", true, "InstallOutput")
}

func newUninstallCmd(e *cliEnv) *cobra.Command {
	var purge bool
	cmd := &cobra.Command{
		Use:   "uninstall",
		Short: "Remove the service, units and binary (root); --purge also removes config, state and the system user",
		Args:  cobra.NoArgs,
		RunE: e.runE(func(cmd *cobra.Command, args []string) error {
			in := newInstaller(e)
			ctx, cancel := context.WithTimeout(cmd.Context(), 2*time.Minute)
			defer cancel()
			out, err := in.Uninstall(ctx, purge)
			if err != nil {
				return err
			}
			return e.p().emit(out, func(w io.Writer) {
				renderActions(w, "uninstalled", out.Changed, out.Actions)
				if len(out.Kept) > 0 {
					fmt.Fprintf(w, "\nkept %s (use --purge to remove them)\n", strings.Join(out.Kept, ", "))
				}
			})
		}),
	}
	cmd.Flags().BoolVar(&purge, "purge", false, "also remove /etc/hearthctl (config and the data key), /var/lib/hearthctl (state and encrypted credentials), /var/lib/hearthctl-update and the hearthctl user and group")
	return annotate(cmd, "no", true, "UninstallOutput")
}

func renderActions(w io.Writer, verb string, changed bool, acts []InstallAction) {
	if !changed {
		fmt.Fprintf(w, "nothing to do: already %s\n\n", verb)
	}
	rows := make([][]string, 0, len(acts))
	for _, a := range acts {
		state := "ok"
		if a.Changed {
			state = "changed"
		}
		rows = append(rows, []string{a.Step, dash(a.Target), state, dash(a.Detail)})
	}
	table(w, []string{"STEP", "TARGET", "STATE", "DETAIL"}, rows)
}

func renderNext(w io.Writer, steps []string) {
	if len(steps) == 0 {
		return
	}
	fmt.Fprintln(w, "\nNext steps:")
	for _, s := range steps {
		fmt.Fprintf(w, "  %s\n", s)
	}
}

// ensureAgentSkill installs the agent skill for an admin whose home has a
// ~/.claude directory, by running `hearthctl skill install` as that user
// (runuser, else su): root never writes into a user's home. Failures are
// reported in the action, never fatal.
func (in *Installer) ensureAgentSkill(ctx context.Context, adm string) InstallAction {
	act := InstallAction{Step: "agent-skill", Target: adm}
	if in.LookupHome == nil {
		act.Detail = "skipped: home directory unknown"
		return act
	}
	home, ok := in.LookupHome(adm)
	if !ok {
		act.Detail = "skipped: home directory unknown"
		return act
	}
	fi, err := os.Lstat(in.p(filepath.Join(home, ".claude")))
	switch {
	case err != nil:
		act.Detail = "skipped: no ~/.claude (run `hearthctl skill install` as " + adm + " to add it)"
		return act
	case fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir():
		act.Detail = "skipped: ~/.claude is not a plain directory (run `hearthctl skill install --dir ...` as " + adm + ")"
		return act
	}
	argv, ok := asUserArgv(in.Has, adm, installBinPath, "skill", "install", "--json", "--user", adm)
	if !ok {
		act.Detail = "skipped: neither runuser nor su found"
		return act
	}
	out, err := in.Run(ctx, argv[0], argv[1:]...)
	if err != nil {
		act.Detail = "failed: " + strings.TrimSpace(err.Error()+" "+string(out))
		return act
	}
	var res SkillInstallOutput
	if json.Unmarshal(out, &res) == nil && res.Path != "" {
		act.Changed = res.Changed
		act.Detail = "up to date: " + res.Path
		if res.Changed {
			act.Detail = "installed " + res.Path
		}
		return act
	}
	act.Detail = strings.TrimSpace(string(out))
	return act
}

const (
	appArmorProfileName = "hearthctl"
	appArmorProfile     = "/etc/apparmor.d/hearthctl"
	// appArmorUserns exists on kernels whose AppArmor can restrict
	// unprivileged user namespaces.
	appArmorUserns = "/proc/sys/kernel/apparmor_restrict_unprivileged_userns"
)

// appArmorProfileText lets hearthctl create user namespaces (one per
// controller process, to isolate it from the data key) and confines nothing
// else: the profile is unconfined, like the ones Ubuntu ships for browsers.
var appArmorProfileText = []byte(`# Installed by hearthctl install. Lets hearthctl give each controller
# process its own user namespace (isolation from the data key), where
# unprivileged user namespaces are otherwise restricted.
abi <abi/4.0>,
include <tunables/global>

profile ` + appArmorProfileName + ` ` + installBinPath + ` flags=(unconfined) {
  userns,

  include if exists <local/` + appArmorProfileName + `>
}
`)

// ensureAppArmor installs and loads the profile when the host restricts
// unprivileged user namespaces with AppArmor; ok is false when not needed.
func (in *Installer) ensureAppArmor(ctx context.Context) (InstallAction, bool, error) {
	act := InstallAction{Step: "apparmor", Target: appArmorProfile}
	if _, err := os.Stat(appArmorUserns); err != nil {
		return act, false, nil
	}
	if fi, err := os.Stat(in.p("/etc/apparmor.d")); err != nil || !fi.IsDir() || !in.Has("apparmor_parser") {
		act.Detail = "AppArmor restricts user namespaces but apparmor_parser or /etc/apparmor.d is missing: controllers run without isolation"
		return act, true, nil
	}
	dst := in.p(appArmorProfile)
	if have, err := os.ReadFile(dst); err != nil || !bytes.Equal(have, appArmorProfileText) {
		if err := in.writeRoot(dst, appArmorProfileText, 0o644); err != nil {
			return act, true, err
		}
		act.Changed = true
	}
	if err := in.run(ctx, "apparmor_parser", "-r", "-W", dst); err != nil {
		return act, true, newErr(api.CodeInternal, "check `apparmor_parser -r "+appArmorProfile+"`", "load the AppArmor profile: %v", err)
	}
	return act, true, nil
}

// lockUpdates takes the self-update lock, so that install never restarts
// the daemon during an update's stability window (the update would take
// the restart for a failure and roll back).
func (in *Installer) lockUpdates() (func(), error) {
	p := in.p(update.DefaultLockPath)
	if _, err := os.Stat(filepath.Dir(p)); err != nil {
		return func() {}, nil // no /run (a test root): nothing can be updating
	}
	unlock, err := safefs.Lock(p)
	if errors.Is(err, safefs.ErrLocked) {
		return nil, newErr(api.CodeUnavailable, "wait for it to finish (`journalctl -fu hearthctl-update`) and retry", "a self-update is in progress")
	}
	if err != nil {
		return nil, newErr(api.CodeInternal, "", "lock %s: %v", p, err)
	}
	return unlock, nil
}

// RefreshUnits rewrites the systemd units and the AppArmor profile from
// this binary, reloads systemd and restarts the daemon if anything changed.
// self-update runs it once the new version has settled, so that updates
// need no `sudo hearthctl install`.
func (in *Installer) RefreshUnits(ctx context.Context) (*InstallOutput, error) {
	if err := in.requireRoot("sudo hearthctl install"); err != nil {
		return nil, err
	}
	unlock, err := in.lockUpdates()
	if err != nil {
		return nil, err
	}
	defer unlock()
	out := &InstallOutput{Version: in.Version, NextSteps: []string{}}
	var steps actionLog
	defer func() { out.Actions, out.Changed = steps.result() }()
	names, err := unitNames()
	if err != nil {
		return nil, err
	}
	changed := false
	for _, n := range names {
		a, err := in.ensureUnit(n)
		if err != nil {
			return nil, err
		}
		steps.add(a)
		changed = changed || a.Changed
	}
	if a, ok, err := in.ensureAppArmor(ctx); err != nil {
		return nil, err
	} else if ok {
		steps.add(a)
		changed = changed || a.Changed
	}
	if !changed || !in.Has("systemctl") {
		return out, nil
	}
	if err := in.run(ctx, "systemctl", "daemon-reload"); err != nil {
		return nil, newErr(api.CodeInternal, "", "%v", err)
	}
	steps.add(InstallAction{Step: "systemd-reload", Changed: true})
	// Triggers a new version brings (enable is a no-op for enabled ones).
	if err := in.run(ctx, "systemctl", "enable", "--now", updatePathUnit, rebootPathUnit); err != nil {
		return nil, newErr(api.CodeInternal, "", "%v", err)
	}
	if err := in.run(ctx, "systemctl", "try-restart", daemonUnit); err != nil {
		return nil, newErr(api.CodeInternal, "check `journalctl -u hearthctl`", "%v", err)
	}
	steps.add(InstallAction{Step: "restart", Target: daemonUnit, Changed: true})
	return out, nil
}
