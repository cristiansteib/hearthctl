package cli

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/cristiansteib/hearthctl/internal/api"
	"github.com/cristiansteib/hearthctl/internal/config"
	"github.com/cristiansteib/hearthctl/internal/runtime"
	"github.com/cristiansteib/hearthctl/internal/safefs"
	"github.com/cristiansteib/hearthctl/internal/secrets"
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
	log := slog.New(slog.NewJSONHandler(e.err, &slog.HandlerOptions{Level: level}))

	if e2eCrashDaemon == "1" {
		log.Error("e2e crash hook")
		return newErr(api.CodeInternal, "", "e2e crash hook: daemon exits on purpose (test build)")
	}

	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	store := e.store()
	if paths.Secrets == config.DefaultSecretsDir {
		adoptLegacyCredentials(legacyCredsDir, store, log)
	}
	mgr := runtime.NewManager(runtime.ManagerOptions{
		Paths: paths, Secrets: store, Log: log, DryRun: dry, Version: e.version,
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

// adoptLegacyCredentials copies secrets the daemon can still read from the
// old location (/etc/hearthctl/credentials) into its store when the store
// lacks them. It covers a self-update from an older release, which replaces
// only the binary: `sudo hearthctl install` then moves the files for good and
// removes the old directory. Runs as the daemon user; best effort.
func adoptLegacyCredentials(legacy string, store secrets.Store, log *slog.Logger) {
	d, err := safefs.OpenDir(legacy)
	if err != nil {
		return
	}
	defer d.Close()
	names, err := d.Names()
	if err != nil {
		return
	}
	for _, n := range names {
		if strings.HasPrefix(n, ".") {
			continue
		}
		if _, err := store.Stat(n); !errors.Is(err, secrets.ErrNotFound) {
			continue // present (or invalid name)
		}
		b, err := d.ReadFile(n, safefs.MaxSmallFile)
		if err != nil {
			log.Warn("cannot adopt legacy credential", "name", n, "err", err)
			continue
		}
		if err := store.Put(n, b); err != nil {
			log.Warn("cannot adopt legacy credential", "name", n, "err", err)
			continue
		}
		log.Info("adopted credential from the old location; run `sudo hearthctl install` to finish the move", "name", n, "from", legacy)
	}
}
