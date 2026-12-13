package tui

import (
	"fmt"
	"sort"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/cristiansteib/hearthctl/internal/api"
	"github.com/cristiansteib/hearthctl/internal/config"
	"github.com/cristiansteib/hearthctl/internal/runtime"
)

const refreshEvery = 2 * time.Second

type dashTickMsg struct{ gen int }
type dashDataMsg struct {
	gen    int
	health api.Health
	herr   error
	ctrls  []runtime.ControllerStatus
	cerr   error
	// cfg is the config fallback used when the daemon cannot be reached.
	cfg *config.Config
}

type dashboard struct {
	e       *env
	gen     int
	w, h    int
	loaded  bool
	health  api.Health
	herr    error
	ctrls   []runtime.ControllerStatus
	cerr    error
	offline bool // rows come from config, not the daemon
	cursor  int
	st      statusLine
}

func newDashboard(e *env) *dashboard { return &dashboard{e: e, w: 80, h: 21} }

func (d *dashboard) Title() string   { return "Dashboard" }
func (d *dashboard) Capturing() bool { return false }
func (d *dashboard) Resize(w, h int) { d.w, d.h = w, h }
func (d *dashboard) Keys() string {
	return "↑/↓ select  enter open  e enable/disable  d dry-run  a auth  ? help  q quit"
}
func (d *dashboard) Help() string {
	return strings.Join([]string{
		"Dashboard",
		"  up/down, j/k   select controller",
		"  enter          open controller detail",
		"  e              enable/disable selected controller (edits config)",
		"  d              toggle dry-run for selected controller",
		"  a              authentication (Cloudflare)",
		"  q, ctrl+c      quit",
		"",
		"The view refreshes every 2s. When the daemon is down, config",
		"editing still works; changes apply once the daemon starts.",
	}, "\n")
}

func (d *dashboard) Init() tea.Cmd {
	d.gen++
	return tea.Batch(d.fetch(), d.tick())
}

func (d *dashboard) tick() tea.Cmd {
	g := d.gen
	return tea.Tick(refreshEvery, func(time.Time) tea.Msg { return dashTickMsg{g} })
}

func (d *dashboard) fetch() tea.Cmd {
	g, e := d.gen, d.e
	return func() tea.Msg {
		ctx, cancel := e.apiCtx(2 * time.Second)
		defer cancel()
		m := dashDataMsg{gen: g}
		m.health, m.herr = e.opts.Client.Health(ctx)
		m.ctrls, m.cerr = e.opts.Client.ListControllers(ctx)
		if m.cerr != nil {
			m.cfg, _ = config.Load(e.opts.Paths.Config)
		}
		return m
	}
}

func (d *dashboard) Update(msg tea.Msg) tea.Cmd {
	switch m := msg.(type) {
	case dashTickMsg:
		if m.gen == d.gen {
			return tea.Batch(d.fetch(), d.tick())
		}
	case dashDataMsg:
		if m.gen != d.gen {
			return nil
		}
		d.loaded = true
		d.health, d.herr, d.cerr = m.health, m.herr, m.cerr
		d.offline = m.cerr != nil
		if m.cerr == nil {
			d.ctrls = m.ctrls
		} else {
			d.ctrls = offlineRows(m.cfg)
		}
		sort.SliceStable(d.ctrls, func(i, j int) bool { return d.ctrls[i].Name < d.ctrls[j].Name })
		if d.cursor >= len(d.ctrls) {
			d.cursor = max(0, len(d.ctrls)-1)
		}
	case actionDoneMsg:
		if m.err != nil {
			d.st.fail(m.err)
		} else {
			d.st.ok(m.text)
		}
		return d.fetch()
	case tea.KeyMsg:
		return d.key(m)
	}
	return nil
}

// offlineRows builds rows from compiled-in controllers + the config file.
func offlineRows(cfg *config.Config) []runtime.ControllerStatus {
	byName := map[string]runtime.ControllerStatus{}
	for n, r := range runtime.Registered() {
		byName[n] = runtime.ControllerStatus{Name: n, Description: r.Description}
	}
	if cfg != nil {
		for n, cc := range cfg.Controllers {
			s := byName[n]
			s.Name, s.Enabled, s.DryRun = n, cc.Enabled, cc.DryRun
			byName[n] = s
		}
	}
	out := make([]runtime.ControllerStatus, 0, len(byName))
	for _, s := range byName {
		out = append(out, s)
	}
	return out
}

func (d *dashboard) selected() (runtime.ControllerStatus, bool) {
	if d.cursor < 0 || d.cursor >= len(d.ctrls) {
		return runtime.ControllerStatus{}, false
	}
	return d.ctrls[d.cursor], true
}

func (d *dashboard) key(m tea.KeyMsg) tea.Cmd {
	switch m.String() {
	case "up", "k":
		if d.cursor > 0 {
			d.cursor--
		}
	case "down", "j":
		if d.cursor < len(d.ctrls)-1 {
			d.cursor++
		}
	case "enter":
		if s, ok := d.selected(); ok {
			return push(newDetail(d.e, s))
		}
	case "e":
		if s, ok := d.selected(); ok {
			return d.e.toggleCmd(s.Name, false)
		}
	case "d":
		if s, ok := d.selected(); ok {
			return d.e.toggleCmd(s.Name, true)
		}
	case "a":
		return push(newAuth(d.e))
	}
	return nil
}

func (d *dashboard) banner() string {
	st := d.e.st
	switch {
	case !d.loaded:
		return st.dim.Render("connecting to daemon...")
	case d.herr != nil && isUnavailable(d.herr):
		hint := "sudo systemctl start hearthctl"
		if ae, ok := asAPIError(d.herr); ok && ae.Hint != "" {
			hint = ae.Hint
		}
		return st.bad.Bold(true).Render("✖ DAEMON NOT RUNNING") + st.dim.Render("  start it with: "+hint) +
			"\n" + st.dim.Render("  config editing still works; showing controllers from the config file")
	case d.herr != nil:
		return st.bad.Bold(true).Render("✖ DAEMON ERROR") + " " + errText(d.herr)
	}
	var b string
	if d.health.Status == "ok" {
		b = st.ok.Bold(true).Render("● OK")
	} else {
		b = st.warn.Bold(true).Render("▲ " + strings.ToUpper(nonEmpty(d.health.Status, "degraded")))
	}
	b += st.dim.Render(fmt.Sprintf("  v%s  up %s  %d running", d.health.Version, ago0(d.health.StartedAt), d.health.Controllers))
	if d.health.DryRun {
		b += " " + st.warn.Render("[global dry-run]")
	}
	if d.health.ConfigError != "" {
		b += "\n" + st.warn.Render("▲ config error (previous config kept): ") + truncate(d.health.ConfigError, max(10, d.w-40))
	}
	return b
}

func (d *dashboard) View() string {
	st := d.e.st
	var b strings.Builder
	b.WriteString(d.banner() + "\n\n")
	if len(d.ctrls) == 0 {
		b.WriteString(st.dim.Render("no controllers registered") + "\n")
	} else {
		rows := make([][]string, len(d.ctrls))
		for i, c := range d.ctrls {
			phase := st.badge(c.Phase)
			if d.offline {
				phase = st.dim.Render("- daemon down")
			}
			errs := c.LastError
			if errs == "" {
				errs = "-"
			}
			rows[i] = []string{c.Name, phase, yesNo(c.Enabled), yesNo(c.DryRun), agoOrDash(c.LastSuccessTime, d.offline), errs}
		}
		b.WriteString(renderTable(st, []string{"NAME", "PHASE", "ENABLED", "DRY-RUN", "LAST OK", "LAST ERROR"}, rows, d.w, d.cursor))
		b.WriteString("\n")
	}
	if l := d.st.render(st); l != "" {
		b.WriteString("\n" + l + "\n")
	}
	return b.String()
}

func agoOrDash(t *time.Time, off bool) string {
	if off {
		return "-"
	}
	return ago(t)
}

func ago0(t time.Time) string {
	if t.IsZero() {
		return "?"
	}
	return dur(time.Since(t))
}

func nonEmpty(s, def string) string {
	if s == "" {
		return def
	}
	return s
}
