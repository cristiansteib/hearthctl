package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/cristiansteib/hearthctl/internal/api"
	"github.com/cristiansteib/hearthctl/internal/controllers/notifier"
	"github.com/cristiansteib/hearthctl/internal/runtime"
)

// NotifyOutput is `notify --json`.
type NotifyOutput struct {
	Event runtime.Event `json:"event"`
	// Delivered is true when every receiver sent it (false with --wait 0:
	// the notifier sends it shortly).
	Delivered bool `json:"delivered"`
	// Queued is true when a receiver holds it back to avoid flooding (one
	// message per minInterval, maxPerHour): it goes out at its nextSend.
	Queued    bool                      `json:"queued"`
	Receivers []notifier.ReceiverStatus `json:"receivers"`
}

func newNotifyCmd(e *cliEnv) *cobra.Command {
	var warning bool
	var wait time.Duration
	cmd := &cobra.Command{
		Use:   "notify <message...|->",
		Short: "Send a message to every notifier receiver (Telegram, webhook) through the daemon",
		Long: `Send a message to every receiver of the notifier, now. The daemon records
it as an event (reason Notification) and the notifier delivers it; no token
ever leaves the daemon, so scripts and cron jobs need no credentials.

With - (or no message and a pipe) the message is read from stdin.`,
		Example: `  hearthctl notify "backup of the photos finished"
  hearthctl notify --warning "disk replaced, check the RAID"
  df -h / | hearthctl notify -
  some-job || hearthctl notify --warning "some-job failed on $(hostname)"`,
		Args: cobra.ArbitraryArgs,
		RunE: e.runE(func(cmd *cobra.Command, args []string) error {
			msg := strings.Join(args, " ")
			if msg == "-" || (len(args) == 0 && !e.isTTY()) {
				b, err := io.ReadAll(io.LimitReader(e.in, runtime.MaxNotificationBytes+1))
				if err != nil {
					return err
				}
				msg = string(b)
			}
			msg = strings.TrimRight(msg, "\n")
			if strings.TrimSpace(msg) == "" {
				return newErr(api.CodeInvalidArgument, `hearthctl notify "text", or pipe it: ... | hearthctl notify -`, "empty message")
			}
			if len(msg) > runtime.MaxNotificationBytes {
				return newErr(api.CodeInvalidArgument, "shorten it, or send a summary and keep the details in a file", "message longer than %d bytes", runtime.MaxNotificationBytes)
			}
			ctx := cmd.Context()
			cl, err := e.reachableDaemon(ctx)
			if err != nil {
				return err
			}
			if cl == nil {
				return newErr(api.CodeUnavailable, "sudo systemctl start hearthctl", "the daemon is not running")
			}
			n, ok := cl.(api.Notifier)
			if !ok {
				return newErr(api.CodeUnavailable, "", "this client cannot notify")
			}
			before, err := receiverStatuses(ctx, cl)
			if err != nil {
				return err
			}
			if len(before) == 0 {
				return newErr(api.CodeInvalidArgument, "add one: hearthctl auth telegram, then hearthctl apply -f receiver.yaml (see hearthctl create receiver --help)", "the notifier has no receivers")
			}
			kind := runtime.EventNormal
			if warning {
				kind = runtime.EventWarning
			}
			ev, err := n.Notify(ctx, kind, msg)
			if err != nil {
				return err
			}
			out := NotifyOutput{Event: ev, Receivers: before}
			if wait > 0 {
				if _, err := cl.Reconcile(ctx, notifier.Name, api.ReconcileRequest{Wait: wait}); err != nil {
					return err
				}
				if out.Receivers, err = receiverStatuses(ctx, cl); err != nil {
					return err
				}
				out.Delivered, out.Queued = delivered(before, out.Receivers)
			}
			if err := e.p().emit(out, func(w io.Writer) {
				switch {
				case wait == 0:
					fmt.Fprintln(w, "notification queued")
				case out.Delivered:
					fmt.Fprintf(w, "sent to %d receiver(s)\n", len(out.Receivers))
				case out.Queued:
					for _, r := range out.Receivers {
						if r.NextSend != nil {
							fmt.Fprintf(w, "%s: queued with other events, goes out at %s (anti-flood)\n", r.Name, r.NextSend.Local().Format(time.TimeOnly))
						}
					}
				default:
					for _, r := range out.Receivers {
						if r.LastError != "" {
							fmt.Fprintf(w, "%s: %s\n", r.Name, r.LastError)
						}
					}
				}
			}); err != nil {
				return err
			}
			if wait > 0 && !out.Delivered && !out.Queued {
				return newErr(api.CodeUnavailable, "hearthctl get receivers; the notifier retries on its own", "not delivered to every receiver yet")
			}
			return nil
		}),
	}
	cmd.Flags().BoolVar(&warning, "warning", false, "send it as a warning (⚠️) instead of a message (💬)")
	cmd.Flags().DurationVar(&wait, "wait", 30*time.Second, "wait this long for the delivery (0: queue it and return)")
	return annotate(cmd, "required", true, "NotifyOutput")
}

// receiverStatuses reads the notifier's receivers from its status; a disabled
// notifier is an error.
func receiverStatuses(ctx context.Context, cl api.Client) ([]notifier.ReceiverStatus, error) {
	st, err := cl.GetController(ctx, notifier.Name)
	if err != nil {
		return nil, err
	}
	if !st.Enabled {
		return nil, newErr(api.CodeInvalidArgument, "hearthctl enable notifier", "the notifier is disabled")
	}
	var d notifier.Details
	if len(st.Details) > 0 {
		if err := json.Unmarshal(st.Details, &d); err != nil {
			return nil, newErr(api.CodeInternal, "", "notifier status: %v", err)
		}
	}
	return d.Receivers, nil
}

// delivered reports whether every receiver sent a message since before,
// and otherwise whether the rest only hold it back (anti-flood) without error.
func delivered(before, after []notifier.ReceiverStatus) (all, queued bool) {
	sent := map[string]int{}
	for _, r := range before {
		sent[r.Name] = r.Sent
	}
	all, queued = len(after) > 0, len(after) > 0
	for _, r := range after {
		if r.Sent > sent[r.Name] {
			continue
		}
		all = false
		if r.NextSend == nil || r.LastError != "" {
			queued = false
		}
	}
	return all, queued && !all
}
