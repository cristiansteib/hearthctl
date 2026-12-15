package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	execpkg "os/exec"
	"os/signal"
	goruntime "runtime"
	"runtime/debug"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/cristiansteib/hearthctl/internal/api"
	"github.com/cristiansteib/hearthctl/internal/config"
	"github.com/cristiansteib/hearthctl/internal/runtime"
	"github.com/cristiansteib/hearthctl/internal/systemd"
)

// e2eCrashDaemon is a TEST-ONLY hook for the end-to-end crash-rollback
// scenario. It is set at build time only
// (-ldflags "-X github.com/cristiansteib/hearthctl/internal/cli.e2eCrashDaemon=1"),
// never in release builds. When it equals "1", `hearthctl daemon` logs
// "e2e crash hook" and exits with status 1 right away, before starting the
// manager or sending READY=1, so a self-update to such a binary fails its
// health check and must roll back. Other commands (e.g. `version --json`) are
// unaffected.
var e2eCrashDaemon string

func newDaemonCmd(e *cliEnv) *cobra.Command {
	var dry bool
	cmd := &cobra.Command{
		Use:   "daemon",
		Short: "Run the controller manager and control API (for systemd Type=notify)",
		Args:  cobra.NoArgs,
		RunE: e.runE(func(cmd *cobra.Command, args []string) error {
			return e.runDaemon(cmd.Context(), dry)
		}),
	}
	cmd.Flags().BoolVar(&dry, "dry-run", false, "force every controller into dry-run (observe and report only)")
	return annotate(cmd, "no", false, "")
}

func parseLogLevel(s string) (slog.Level, error) {
	var l slog.Level
	if s == "" {
		return slog.LevelInfo, nil
	}
	if err := l.UnmarshalText([]byte(strings.ToLower(s))); err != nil {
		return l, newErr(api.CodeInvalidArgument, "use one of debug, info, warn, error", "invalid log level %q", s)
	}
	return l, nil
}

type compResult struct {
	name string
	err  error
}

func (e *cliEnv) runDaemon(ctx context.Context, dry bool) error {
	if err := noDump(); err != nil {
		return fmt.Errorf("protect the daemon's memory: %w", err)
	}
	paths := e.paths()
	lvlStr := e.logLevel
	if lvlStr == "" {
		if cfg, err := config.Load(paths.Config); err == nil {
			lvlStr = cfg.Daemon.LogLevel
		}
	}
	level, err := parseLogLevel(lvlStr)
	if err != nil {
		return err
	}
	lv := new(slog.LevelVar)
	lv.Set(level)
	log := slog.New(slog.NewJSONHandler(e.err, &slog.HandlerOptions{Level: lv}))

	if e2eCrashDaemon == "1" {
		log.Error("e2e crash hook")
		return newErr(api.CodeInternal, "", "e2e crash hook: daemon exits on purpose (test build)")
	}

	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	store := e.store()
	if k, err := e.keyLoader().DataKey(); err != nil {
		log.Warn("data key unavailable: stored secrets cannot be read or written", "err", err)
	} else {
		clear(k)
	}
	// Controller processes are isolated from the data key and the secrets
	// files when the host allows it (see sandbox_linux.go).
	var isolation string
	if hide := hiddenFromControllers(paths.Secrets); len(hide) > 0 {
		if err := e.probeSandbox(ctx, hide); err != nil {
			isolation = "controller processes are not isolated from the data key: " + err.Error() +
				" (it needs user namespaces; an older service unit is refreshed automatically a few minutes after an update)"
			log.Warn("controller isolation unavailable", "err", err)
		} else {
			e.sandboxHide = hide
			log.Info("controller processes isolated", "hidden", hide)
		}
	}
	mgr := runtime.NewManager(runtime.ManagerOptions{
		Paths: paths, Secrets: store, Log: log, DryRun: dry, Version: e.version,
		LogLevel: lv, Spawn: e.spawnController, StartProcess: startSandboxed, StartupWarning: isolation,
	})
	srv := api.NewServer(paths.Socket, mgr, e.version, log)

	errc := make(chan compResult, 2)
	go func() { errc <- compResult{"manager", mgr.Run(runCtx)} }()
	go func() { errc <- compResult{"api", srv.Serve(runCtx)} }()

	go func() {
		if waitDaemonUp(runCtx, mgr, paths.Socket, 15*time.Second) {
			log.Info("daemon ready", "socket", paths.Socket, "config", paths.Config)
		} else if runCtx.Err() != nil {
			return
		} else {
			log.Warn("daemon not fully up after 15s (config error?); signalling ready anyway")
		}
		if _, err := systemd.Notify("READY=1"); err != nil {
			log.Warn("sd_notify READY failed", "err", err)
		}
	}()

	var firstErr error
	pending := 2
	record := func(r compResult) {
		pending--
		if r.err != nil && !errors.Is(r.err, context.Canceled) {
			log.Error("component stopped", "component", r.name, "err", r.err)
			if firstErr == nil {
				firstErr = fmt.Errorf("%s: %w", r.name, r.err)
			}
		}
	}
	select {
	case <-ctx.Done():
		log.Info("shutting down", "reason", "signal")
	case r := <-errc:
		record(r)
	}
	_, _ = systemd.Notify("STOPPING=1")
	cancel()
	timeout := time.After(10 * time.Second)
	for pending > 0 {
		select {
		case r := <-errc:
			record(r)
		case <-timeout:
			log.Warn("shutdown timed out; exiting")
			pending = 0
		}
	}
	return firstErr
}

// spawnController runs a controller in its own process: this same binary
// as `hearthctl controller-host <name>`. /proc/self/exe is the running
// binary even after a self-update replaced the file on disk, so the parent
// and its controllers always speak the same protocol.
func (e *cliEnv) spawnController(name string) *execpkg.Cmd {
	exe := "/proc/self/exe"
	if _, err := os.Stat(exe); err != nil {
		if p, err := os.Executable(); err == nil {
			exe = p
		}
	}
	args := []string{"controller-host", name}
	if e.configFlag != "" {
		args = append([]string{"--config", e.configFlag}, args...)
	}
	for _, d := range e.sandboxHide {
		args = append(args, "--"+sandboxHideFlag+"="+d)
	}
	cmd := execpkg.Command(exe, args...)
	if len(e.sandboxHide) > 0 {
		cmd.SysProcAttr = sandboxAttr()
	}
	cmd.Args[0] = "hearthctl" // ps shows `hearthctl controller-host <name>`, not /proc/self/exe
	cmd.Stderr = e.err
	// The process asks the daemon for the secrets its spec refers to; it
	// is not told where the data key is.
	cmd.Env = slices.DeleteFunc(os.Environ(), func(kv string) bool { return strings.HasPrefix(kv, "CREDENTIALS_DIRECTORY=") })
	return cmd
}

func newControllerHostCmd(e *cliEnv) *cobra.Command {
	var hide []string
	var sandboxed string
	var probe bool
	cmd := &cobra.Command{
		Use:    "controller-host NAME",
		Short:  "Run one controller for the daemon (started by the daemon, never by hand)",
		Args:   cobra.ExactArgs(1),
		Hidden: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(hide) > 0 {
				return enterSandbox(hide) // re-executes itself; returns only on error
			}
			if sandboxed != "" {
				if err := checkSandboxed(strings.Split(sandboxed, ":")); err != nil {
					return err
				}
			}
			if probe {
				if sandboxed == "" {
					return errors.New("not isolated")
				}
				return nil
			}
			// The daemon ends this process by closing stdin (or the kernel
			// kills it when the daemon dies). systemd's stop signal reaches the
			// whole cgroup; ignoring it lets the daemon stop controllers in order.
			signal.Ignore(syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
			if err := noDump(); err != nil {
				return fmt.Errorf("protect the controller's memory: %w", err)
			}
			// A controller waits on the network and keeps a small heap: one
			// CPU and an earlier GC keep its memory close to what it uses
			// (the host also returns freed memory after each reconcile).
			goruntime.GOMAXPROCS(1)
			debug.SetGCPercent(50)
			out := os.Stdout
			os.Stdout = os.Stderr // stray prints must never corrupt the protocol
			return runtime.ServeHost(context.Background(), runtime.HostOptions{In: os.Stdin, Out: out, Log: e.err})
		},
	}
	cmd.Flags().StringArrayVar(&hide, sandboxHideFlag, nil, "directory to hide from the controller (set by the daemon)")
	cmd.Flags().StringVar(&sandboxed, sandboxedFlag, "", "set on the isolated process (by the sandbox)")
	cmd.Flags().BoolVar(&probe, "sandbox-probe", false, "only check that isolation works")
	for _, f := range []string{sandboxHideFlag, sandboxedFlag, "sandbox-probe"} {
		_ = cmd.Flags().MarkHidden(f)
	}
	return annotate(cmd, "no", false, "")
}

// hiddenFromControllers lists what controller processes must not see: the
// directory systemd hands the data key in, and the encrypted secrets.
func hiddenFromControllers(secretsDir string) []string {
	var out []string
	for _, d := range []string{os.Getenv("CREDENTIALS_DIRECTORY"), secretsDir} {
		if d == "" {
			continue
		}
		if fi, err := os.Stat(d); err == nil && fi.IsDir() {
			out = append(out, d)
		}
	}
	return out
}

// probeSandbox starts one isolated process that checks itself and exits.
func (e *cliEnv) probeSandbox(ctx context.Context, hide []string) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	args := []string{"controller-host", "--sandbox-probe"}
	for _, d := range hide {
		args = append(args, "--"+sandboxHideFlag+"="+d)
	}
	cmd := execpkg.CommandContext(ctx, "/proc/self/exe", append(args, "probe")...)
	cmd.Args[0] = "hearthctl"
	cmd.SysProcAttr = sandboxAttr()
	cmd.Env = slices.DeleteFunc(os.Environ(), func(kv string) bool { return strings.HasPrefix(kv, "CREDENTIALS_DIRECTORY=") })
	var buf bytes.Buffer
	cmd.Stdout, cmd.Stderr = &buf, &buf
	err := startSandboxed(cmd)
	if err == nil {
		err = cmd.Wait()
	}
	out := buf.Bytes()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if i := strings.LastIndex(msg, "\n"); i >= 0 {
			msg = msg[i+1:]
		}
		if msg == "" {
			msg = err.Error()
		}
		return errors.New(msg)
	}
	return nil
}

// waitDaemonUp waits until the manager has loaded config and the API socket accepts connections.
func waitDaemonUp(ctx context.Context, mgr *runtime.Manager, socket string, max time.Duration) bool {
	deadline := time.Now().Add(max)
	for time.Now().Before(deadline) {
		if !mgr.Health().ConfigLoaded.IsZero() {
			if c, err := net.DialTimeout("unix", socket, 200*time.Millisecond); err == nil {
				_ = c.Close()
				return true
			}
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(100 * time.Millisecond):
		}
	}
	return false
}
