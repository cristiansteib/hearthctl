package tui

import (
	"context"
	"fmt"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/cristiansteib/hearthctl/internal/config"
	"github.com/cristiansteib/hearthctl/internal/controllers/ddns"
)

// actionDoneMsg is the result of a config-editing action.
type actionDoneMsg struct {
	text string
	err  error
}

// updateConfig edits the config file in place (comments and key order are
// preserved, see config.Update), saves it atomically and asks the daemon to
// reload (daemon down is not an error). It returns a non-fatal warning when
// the reload failed for another reason.
func (e *env) updateConfig(fn func(d *config.Doc) error) (warn string, err error) {
	if err := config.Update(e.opts.Paths.Config, fn); err != nil {
		return "", err
	}
	return e.reload(), nil
}

func (e *env) reload() string {
	if e.opts.Client == nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(e.ctx, 3*time.Second)
	defer cancel()
	if _, err := e.opts.Client.Reload(ctx); err != nil && !isUnavailable(err) {
		return "saved, but reload failed: " + errText(err)
	}
	return ""
}

// toggleCmd flips enabled or dryRun for a controller in the config file.
func (e *env) toggleCmd(name string, dryRun bool) tea.Cmd {
	return func() tea.Msg {
		var state bool
		warn, err := e.updateConfig(func(d *config.Doc) error {
			cfg, err := d.Config()
			if err != nil {
				return err
			}
			cc := cfg.Controller(name)
			if dryRun {
				state = !cc.DryRun
				return d.SetControllerDryRun(name, state)
			}
			state = !cc.Enabled
			if err := d.SetControllerEnabled(name, state); err != nil {
				return err
			}
			if state && name == ddns.Name {
				_, err = d.SeedSpec(ddns.Name, ddns.DefaultSpec())
			}
			return err
		})
		if err != nil {
			return actionDoneMsg{err: err}
		}
		what := "enabled"
		if dryRun {
			what = "dry-run"
		}
		text := fmt.Sprintf("%s: %s = %v", name, what, state)
		if warn != "" {
			return actionDoneMsg{text: text + " (" + warn + ")"}
		}
		return actionDoneMsg{text: text}
	}
}

func (e *env) apiCtx(d time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(e.ctx, d)
}
