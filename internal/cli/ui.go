package cli

import (
	"github.com/spf13/cobra"

	"github.com/cristiansteib/hearthctl/internal/api"
	"github.com/cristiansteib/hearthctl/internal/secrets"
	"github.com/cristiansteib/hearthctl/internal/tui"
)

func newUICmd(e *cliEnv) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "ui",
		Short: "Open the interactive terminal UI (needs a TTY)",
		Args:  cobra.NoArgs,
		RunE: e.runE(func(cmd *cobra.Command, args []string) error {
			if e.jsonOut || !e.isTTY() {
				return newErr(api.CodeInvalidArgument, "use `hearthctl status --json` for scripts and agents", "ui requires an interactive terminal and cannot be used with --json or a non-TTY stdin")
			}
			// Prefer the daemon for credentials so group members (non-root) can manage them.
			var store secrets.Store = e.store()
			if c, err := e.reachableDaemon(cmd.Context()); err == nil {
				store = daemonSecrets{client: c, file: store}
			}
			return tui.Run(cmd.Context(), tui.Options{
				Client:  e.client(),
				Paths:   e.paths(),
				Secrets: store,
				Version: e.version,
			})
		}),
	}
	return annotate(cmd, "optional", true, "")
}
