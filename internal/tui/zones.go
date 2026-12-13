package tui

import (
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/cristiansteib/hearthctl/internal/api"
	"github.com/cristiansteib/hearthctl/internal/cfzones"
)

// zonesLoadedMsg carries the Cloudflare zone names (or why they are unknown).
type zonesLoadedMsg struct {
	names []string
	err   error
}

// fetchZones lists the Cloudflare zones the stored token can read: through the
// daemon when reachable, else directly from the secrets store (works when the
// TUI runs as a user that can read the credentials, e.g. root).
func (e *env) fetchZones() ([]string, error) {
	ctx, cancel := e.apiCtx(20 * time.Second)
	defer cancel()
	l := cfzones.Lookup{Store: e.opts.Secrets}
	if zl, ok := e.opts.Client.(api.ZoneLister); ok {
		l.Daemon = zl
	}
	return l.Names(ctx)
}

func (e *env) zonesCmd() tea.Cmd {
	return func() tea.Msg {
		names, err := e.fetchZones()
		return zonesLoadedMsg{names: names, err: err}
	}
}
