package cli

import (
	"io"

	"github.com/spf13/cobra"

	"github.com/cristiansteib/hearthctl/internal/api"
	"github.com/cristiansteib/hearthctl/internal/runtime"
)

// EventsOutput is the JSON shape of `hearthctl events` (newest first).
type EventsOutput struct {
	Events []runtime.Event `json:"events"`
}

func newEventsCmd(e *cliEnv) *cobra.Command {
	var ctl string
	var limit int
	cmd := &cobra.Command{
		Use:   "events",
		Short: "List recent controller events (newest first)",
		Args:  cobra.NoArgs,
		RunE: e.runE(func(cmd *cobra.Command, args []string) error {
			if limit < 1 {
				return newErr(api.CodeInvalidArgument, "pass --limit 50", "--limit must be >= 1")
			}
			evs, err := e.client().Events(cmd.Context(), ctl, limit)
			if err != nil {
				return err
			}
			if evs == nil {
				evs = []runtime.Event{}
			}
			return e.p().emit(EventsOutput{Events: evs}, func(w io.Writer) { eventTable(w, evs) })
		}),
	}
	cmd.Flags().StringVar(&ctl, "controller", "", "only events of this controller")
	cmd.Flags().IntVar(&limit, "limit", 50, "maximum number of events")
	return annotate(cmd, "yes", false, "EventsOutput")
}

func eventTable(w io.Writer, evs []runtime.Event) {
	rows := make([][]string, 0, len(evs))
	for _, ev := range evs {
		rows = append(rows, []string{agoTime(ev.Time), string(ev.Kind), ev.Controller, ev.Reason, ev.Message})
	}
	table(w, []string{"AGE", "KIND", "CONTROLLER", "REASON", "MESSAGE"}, rows)
}
