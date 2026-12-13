package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/spf13/cobra"

	"github.com/cristiansteib/hearthctl/internal/api"
	"github.com/cristiansteib/hearthctl/internal/runtime"
)

// StatusOutput is the JSON shape of `hearthctl status`.
type StatusOutput struct {
	Health api.Health `json:"health"`
	// Ready is true when every enabled controller is Phase=Ready.
	Ready       bool                       `json:"ready"`
	Controllers []runtime.ControllerStatus `json:"controllers"`
}

func allReady(cs []runtime.ControllerStatus) bool {
	for _, c := range cs {
		if c.Enabled && c.Phase != runtime.PhaseReady {
			return false
		}
	}
	return true
}

func newStatusCmd(e *cliEnv) *cobra.Command {
	var check bool
	var waitReady time.Duration
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Show daemon health and all controllers (--check: exit 7 unless all enabled controllers are Ready)",
		Args:  cobra.NoArgs,
		RunE: e.runE(func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			cl := e.client()
			deadline := time.Now().Add(waitReady)
			var out StatusOutput
			for {
				var err error
				out, err = fetchStatus(ctx, cl)
				var ae *api.Error
				daemonDown := errors.As(err, &ae) && ae.Code == api.CodeUnavailable
				// --wait-ready also waits for a daemon that is still starting.
				if err != nil && (!daemonDown || waitReady <= 0 || time.Now().After(deadline)) {
					return err
				}
				if err == nil && (waitReady <= 0 || out.Ready || time.Now().After(deadline)) {
					break
				}
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(time.Second):
				}
			}
			if err := e.p().emit(out, func(w io.Writer) { renderStatus(w, out) }); err != nil {
				return err
			}
			if (check || waitReady > 0) && !out.Ready {
				if !e.jsonOut {
					fmt.Fprintln(e.err, "not ready: at least one enabled controller is not Ready")
				}
				return &exitError{code: ExitNotReady}
			}
			return nil
		}),
	}
	cmd.Flags().BoolVar(&check, "check", false, "exit 7 unless all enabled controllers are Ready")
	cmd.Flags().DurationVar(&waitReady, "wait-ready", 0, "poll up to this long for the daemon to be up and all enabled controllers Ready (exit 7 on failure)")
	return annotate(cmd, "yes", false, "StatusOutput")
}

func fetchStatus(ctx context.Context, cl api.Client) (StatusOutput, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	h, err := cl.Health(ctx)
	if err != nil {
		return StatusOutput{}, err
	}
	cs, err := cl.ListControllers(ctx)
	if err != nil {
		return StatusOutput{}, err
	}
	if cs == nil {
		cs = []runtime.ControllerStatus{}
	}
	return StatusOutput{Health: h, Ready: allReady(cs), Controllers: cs}, nil
}

func renderStatus(w io.Writer, s StatusOutput) {
	h := s.Health
	kv(w,
		"Daemon", fmt.Sprintf("%s (version %s, up %s)", h.Status, h.Version, shortDur(time.Since(h.StartedAt))),
		"Config", h.ConfigPath,
		"Dry-run", yesNo(h.DryRun),
	)
	if h.ConfigError != "" {
		fmt.Fprintf(w, "Config error: %s (previous config still active)\n", h.ConfigError)
	}
	fmt.Fprintln(w)
	controllerTable(w, s.Controllers)
}

func controllerTable(w io.Writer, cs []runtime.ControllerStatus) {
	rows := make([][]string, 0, len(cs))
	for _, c := range cs {
		rows = append(rows, []string{
			c.Name, yesNo(c.Enabled), string(c.Phase), yesNo(c.DryRun),
			ago(c.LastSuccessTime), fmt.Sprint(c.ConsecutiveFailures), dash(c.LastError),
		})
	}
	table(w, []string{"NAME", "ENABLED", "PHASE", "DRY-RUN", "LAST-SUCCESS", "FAILURES", "LAST-ERROR"}, rows)
}
