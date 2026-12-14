package cli

import (
	"github.com/spf13/cobra"

	"github.com/cristiansteib/hearthctl/internal/api"
	"github.com/cristiansteib/hearthctl/internal/resources"
	"github.com/cristiansteib/hearthctl/internal/secrets"
	"github.com/cristiansteib/hearthctl/internal/tui"
)

// newTUICmd builds `hearthctl tui`.
func newTUICmd(e *cliEnv) *cobra.Command {
	return newTUICmdNamed(e, "tui")
}

func newTUICmdNamed(e *cliEnv, use string) *cobra.Command {
	cmd := &cobra.Command{
		Use:   use,
		Short: "Open the interactive terminal UI (needs a TTY)",
		Args:  cobra.NoArgs,
		RunE: e.runE(func(cmd *cobra.Command, args []string) error {
			if e.jsonOut || !e.isTTY() {
				return newErr(api.CodeInvalidArgument, "use `hearthctl get <kind> --json` or `hearthctl status --json` for scripts and agents", "tui requires an interactive terminal and cannot be used with --json or a non-TTY stdin")
			}
			// Prefer the daemon for credentials so group members (non-root) can manage them.
			var store secrets.Store = e.store()
			if c, err := e.reachableDaemon(cmd.Context()); err == nil {
				store = daemonSecrets{client: c, file: store}
			}
			client := e.client()
			return tui.Run(cmd.Context(), tui.Options{
				Store: resources.NewStore(resources.StoreOptions{
					ConfigPath: e.paths().Config,
					Client:     client,
					Secrets:    e.store(),
				}),
				Client:  client,
				Secrets: store,
				Version: e.version,
			})
		}),
	}
	return annotate(cmd, "optional", true, "")
}
