package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	execpkg "os/exec"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/cristiansteib/hearthctl/internal/api"
	"github.com/cristiansteib/hearthctl/internal/config"
	"github.com/cristiansteib/hearthctl/internal/controllers/selfupdate"
	"github.com/cristiansteib/hearthctl/internal/safefs"
	"github.com/cristiansteib/hearthctl/internal/update"
)

// Seams for tests.
var (
	selfUpdateGeteuid    = os.Geteuid
	selfUpdateExecutable = os.Executable
	selfUpdateBinPath    = update.DefaultBinPath
	// selfUpdateRefreshUnits rewrites the units from the installed binary.
	// hearthctl-update.service sees /etc read-only, so the work runs in a
	// transient unit of its own (root, outside that sandbox).
	selfUpdateRefreshUnits = func(ctx context.Context) error {
		out, err := execpkg.CommandContext(ctx, "systemd-run", "--wait", "--collect", "--quiet",
			"--unit=hearthctl-refresh-units", "--description=hearthctl: refresh service units",
			"--", selfUpdateBinPath, "install", "--refresh-units").CombinedOutput()
		if err != nil {
			return fmt.Errorf("%v: %s", err, strings.TrimSpace(string(out)))
		}
		return nil
	}
	selfUpdateStateDir = update.DefaultStateDir
	selfUpdateLockPath = update.DefaultLockPath
	// selfUpdateRequestOwner is the uid that must own the request dir (the
	// hearthctl user); -1 skips the check (no such user: dev machine).
	selfUpdateRequestOwner = func() int {
		if uid, _, ok := serviceIDs(); ok {
			return uid
		}
		return -1
	}
	selfUpdateRun update.Runner // nil = real processes
)

// SelfUpdateOutput is the JSON shape of `hearthctl self-update`.
type SelfUpdateOutput struct {
	Current         string         `json:"current"`
	Latest          string         `json:"latest,omitempty"`
	Target          string         `json:"target,omitempty"`
	UpdateAvailable bool           `json:"updateAvailable"`
	DevBuild        bool           `json:"devBuild"`
	Updated         bool           `json:"updated"`
	Message         string         `json:"message,omitempty"`
	Result          *update.Result `json:"result,omitempty"`
}

type selfUpdateFlags struct {
	check, allowDowngrade, force, fromRequest, recover bool
	version                                            string
}

func newSelfUpdateCmd(e *cliEnv) *cobra.Command {
	var f selfUpdateFlags
	cmd := &cobra.Command{
		Use:   "self-update",
		Short: "Check for / install the latest signed hearthctl release (install needs root)",
		Long: `Without flags: download the latest release, verify its ed25519 signature and
sha256, replace /usr/local/bin/hearthctl, restart the daemon and roll back if
it does not become healthy and stay stable. --check only reports and needs no
root. --recover restores the previous binary after an interrupted update (run
at boot by hearthctl-update-recover.service).`,
		Args: cobra.NoArgs,
		RunE: e.runE(func(cmd *cobra.Command, args []string) error {
			return e.selfUpdate(cmd.Context(), f)
		}),
	}
	fl := cmd.Flags()
	fl.BoolVar(&f.check, "check", false, "only report current/latest versions (no root needed)")
	fl.StringVar(&f.version, "version", "", "install this release tag (vX.Y.Z) instead of the latest")
	fl.BoolVar(&f.allowDowngrade, "allow-downgrade", false, "allow installing an older version")
	fl.BoolVar(&f.force, "force", false, "reinstall the same version, replace a dev build, ignore bad-versions.jsonc, or run from a non-standard binary path")
	fl.BoolVar(&f.fromRequest, "from-request", false, "take the target from the daemon's update request file and delete it when done (used by hearthctl-update.service)")
	fl.BoolVar(&f.recover, "recover", false, "if an update was interrupted (power loss, killed), restore the previous binary and mark the target bad (used by hearthctl-update-recover.service)")
	return annotate(cmd, "optional", true, "SelfUpdateOutput")
}

func (e *cliEnv) selfUpdateSpec() selfupdate.Spec {
	s := selfupdate.DefaultSpec()
	if cfg, err := config.Load(e.paths().Config); err == nil {
		if err := config.DecodeSpec(cfg.Controller(selfupdate.Name), &s); err != nil || s.Validate() != nil {
			s = selfupdate.DefaultSpec()
		}
	}
	return s
}

func (e *cliEnv) selfUpdate(ctx context.Context, f selfUpdateFlags) error {
	paths := e.paths()
	spec := e.selfUpdateSpec()
	cur := e.version
	out := SelfUpdateOutput{Current: cur, DevBuild: update.IsDevBuild(cur)}
	requestDir := filepath.Join(paths.State, "update")
	in := &update.Installer{
		Repo:     spec.Repo,
		StateDir: selfUpdateStateDir,
		LockPath: selfUpdateLockPath,
		BinPath:  selfUpdateBinPath,
		Run:      selfUpdateRun,
		Log:      slog.New(slog.NewTextHandler(e.err, nil)),
		Health: func(ctx context.Context) (update.Health, error) {
			h, err := api.NewClient(paths.Socket).Health(ctx)
			return update.Health{Version: h.Version, StartedAt: h.StartedAt, ConfigError: h.ConfigError, Controllers: h.Controllers, ReconcilesOK: h.ReconcilesOK}, err
		},
	}
	results := in.Results()
	failed := func(target string, err error) error {
		if errors.Is(err, update.ErrBusy) {
			return newErr(api.CodeUnavailable, "another update is running; wait for it (`systemctl status hearthctl-update.service`) and retry", "%v", err)
		}
		if errors.Is(err, safefs.ErrUnsafe) {
			return err // normalize: permission_denied with an inspect hint
		}
		hint := fmt.Sprintf("details in %s/%s and `journalctl -u hearthctl-update`", results, update.ResultFile)
		var se *update.StepError
		if errors.As(err, &se) && se.Step == "download" {
			return newErr(api.CodeUnavailable, hint, "self-update to %s failed: %v", target, err)
		}
		return newErr(api.CodeInternal, hint, "self-update to %s failed: %v", target, err)
	}
	latest := func() (string, error) {
		l, err := update.Discovery{}.Latest(ctx, spec.Repo, spec.Prerelease, "")
		if err != nil {
			if errors.Is(err, update.ErrNoRelease) {
				return "", newErr(api.CodeNotFound, "", "%s: %v", spec.Repo, err)
			}
			return "", newErr(api.CodeUnavailable, "check network access to api.github.com (GitHub allows 60 unauthenticated requests/hour)", "%v", err)
		}
		return l.Tag, nil
	}
	human := func(w io.Writer) {
		// Only show what is known: "latest" when GitHub was queried, the
		// resolved target when one was chosen (--version, --from-request).
		rows := []string{"current", out.Current}
		if out.Latest != "" {
			rows = append(rows, "latest", out.Latest)
		}
		if out.Target != "" && out.Target != out.Latest {
			rows = append(rows, "target", out.Target)
		}
		if f.check || (out.Target != "" && !out.Updated) {
			rows = append(rows, "update available", yesNo(out.UpdateAvailable))
		}
		kv(w, rows...)
		if out.Message != "" {
			fmt.Fprintln(w, out.Message)
		}
	}

	if f.check {
		l, err := latest()
		if err != nil {
			return err
		}
		out.Latest = l
		out.UpdateAvailable = !out.DevBuild && update.CompareVersions(l, cur) > 0
		if out.DevBuild {
			out.Message = "dev build: never auto-updated"
		}
		return e.p().emit(out, human)
	}

	if selfUpdateGeteuid() != 0 {
		hint := "sudo hearthctl self-update"
		if f.recover {
			hint += " --recover"
		}
		return newErr(api.CodePermissionDenied, hint, "self-update replaces %s and needs root (use --check to only look)", selfUpdateBinPath)
	}
	if f.recover {
		res, ok, err := in.Recover(ctx)
		if err != nil {
			return failed(res.Version, err)
		}
		out.Message = "no interrupted update to recover"
		if ok {
			out.Target, out.Result = res.Version, &res
			out.Message = res.Error
		}
		return e.p().emit(out, human)
	}
	if !f.force {
		exe, err := selfUpdateExecutable()
		if err == nil {
			if real, rerr := filepath.EvalSymlinks(exe); rerr == nil {
				exe = real
			}
		}
		if err != nil || exe != selfUpdateBinPath {
			return newErr(api.CodeInvalidArgument, "this copy is managed elsewhere (e.g. mise): run `mise upgrade hearthctl`; or pass --force to update "+selfUpdateBinPath,
				"running binary %q is not %s", exe, selfUpdateBinPath)
		}
	}

	// Resolve the target.
	target := f.version
	var consumed bool // the request was handled (not left for a running update)
	if f.fromRequest {
		rd, err := update.OpenRequestDir(requestDir, selfUpdateRequestOwner())
		if errors.Is(err, fs.ErrNotExist) {
			out.Message = "no pending update request"
			return e.p().emit(out, human)
		}
		if err != nil {
			return err
		}
		defer rd.Close()
		req, err := rd.Read()
		if errors.Is(err, fs.ErrNotExist) {
			out.Message = "no pending update request"
			return e.p().emit(out, human)
		}
		consumed = true
		defer func() {
			if consumed {
				_ = rd.Remove()
			}
		}()
		if errors.Is(err, safefs.ErrUnsafe) {
			return err
		}
		if err != nil {
			return newErr(api.CodeInvalidArgument, "", "bad update request: %v", err)
		}
		if req.RefreshUnits {
			if err := selfUpdateRefreshUnits(ctx); err != nil {
				return newErr(api.CodeInternal, "check `journalctl -u hearthctl-refresh-units`", "refresh the service units: %v", err)
			}
			out.Message = "service units refreshed"
			return e.p().emit(out, human)
		}
		target = req.Version
		if results.IsBad(target) && !f.force {
			out.Target, out.Message = target, target+" is listed in bad-versions.jsonc; skipped"
			return e.p().emit(out, human)
		}
	}
	if target == "" {
		l, err := latest()
		if err != nil {
			return err
		}
		target, out.Latest = l, l
	}
	out.Target = target
	if update.IsDevBuild(target) {
		return newErr(api.CodeInvalidArgument, "pass a release tag like v1.2.3", "%q is not a release version", target)
	}
	if out.DevBuild && !f.force {
		return newErr(api.CodeInvalidArgument, "pass --force to replace this dev build with "+target, "running a dev build (%s); refusing to replace it", cur)
	}
	switch c := update.CompareVersions(target, cur); {
	case c == 0 && !f.force:
		out.Message = "already up to date"
		return e.p().emit(out, human)
	case c < 0 && !f.allowDowngrade:
		return newErr(api.CodeInvalidArgument, "pass --allow-downgrade to install an older version", "%s is older than the running %s", target, cur)
	}
	out.UpdateAvailable = true

	if e.interactive() && !confirm(e, fmt.Sprintf("Update hearthctl %s -> %s? [y/N] ", cur, target)) {
		return newErr(api.CodeInvalidArgument, "re-run with --yes to skip the prompt", "aborted")
	}

	res, err := in.Install(ctx, target, cur)
	if err != nil {
		if errors.Is(err, update.ErrBusy) {
			consumed = false // the running update may still need it
		}
		return failed(target, err)
	}
	out.Updated, out.Result = true, &res
	out.Message = "updated to " + target
	return e.p().emit(out, human)
}

func confirm(e *cliEnv, prompt string) bool {
	fmt.Fprint(e.err, prompt)
	line, _ := bufio.NewReader(e.in).ReadString('\n')
	a := strings.ToLower(strings.TrimSpace(line))
	return a == "y" || a == "yes"
}
