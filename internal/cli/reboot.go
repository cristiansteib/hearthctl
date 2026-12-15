package cli

import (
	"errors"
	"fmt"
	"io/fs"
	execpkg "os/exec"
	"path/filepath"
	"time"

	"github.com/spf13/cobra"

	"github.com/cristiansteib/hearthctl/internal/api"
	"github.com/cristiansteib/hearthctl/internal/controllers/bot"
	"github.com/cristiansteib/hearthctl/internal/update"
)

// rebootFresh: an older request is dropped (it was not meant for now).
const rebootFresh = 2 * time.Minute

// rebootNow reboots the host (a test replaces it).
var rebootNow = func() error {
	out, err := execpkg.Command("systemctl", "reboot").CombinedOutput()
	if err != nil {
		return fmt.Errorf("systemctl reboot: %v: %s", err, out)
	}
	return nil
}

// newRebootRequestCmd is the root helper behind the bot's reboot command:
// hearthctl-reboot.path starts it when the daemon writes a request.
func newRebootRequestCmd(e *cliEnv) *cobra.Command {
	cmd := &cobra.Command{
		Use:    "reboot-request",
		Short:  "Reboot if the daemon asked to (root; run by hearthctl-reboot.service)",
		Args:   cobra.NoArgs,
		Hidden: true,
		RunE: e.runE(func(cmd *cobra.Command, args []string) error {
			if geteuid() != 0 {
				return newErr(api.CodePermissionDenied, "", "reboot-request runs as root (hearthctl-reboot.service)")
			}
			dir := filepath.Join(e.paths().State, bot.RebootDir)
			rd, err := update.OpenRequestDir(dir, selfUpdateRequestOwner())
			if errors.Is(err, fs.ErrNotExist) {
				fmt.Fprintln(e.out, "no reboot request")
				return nil
			}
			if err != nil {
				return err
			}
			defer rd.Close()
			req, err := rd.Read()
			if errors.Is(err, fs.ErrNotExist) {
				fmt.Fprintln(e.out, "no reboot request")
				return nil
			}
			// Consumed whatever happens: a request is acted on once.
			if rerr := rd.Remove(); rerr != nil {
				return rerr
			}
			if err != nil {
				return newErr(api.CodeInvalidArgument, "", "bad reboot request: %v", err)
			}
			if age := time.Since(req.RequestedAt); age > rebootFresh || age < -time.Minute {
				fmt.Fprintf(e.out, "reboot request from %s is not fresh; dropped\n", req.RequestedAt.Format(time.RFC3339))
				return nil
			}
			fmt.Fprintln(e.out, "rebooting (asked for from Telegram)")
			return rebootNow()
		}),
	}
	return annotate(cmd, "no", true, "")
}
