package tui

import (
	"fmt"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/spinner"
	tea "github.com/charmbracelet/bubbletea"

	"github.com/cristiansteib/hearthctl/internal/api"
	"github.com/cristiansteib/hearthctl/internal/config"
	"github.com/cristiansteib/hearthctl/internal/controllers/ddns"
	"github.com/cristiansteib/hearthctl/internal/runtime"
)

type detailTickMsg struct{ gen int }
type detailDataMsg struct {
	gen    int
	status runtime.ControllerStatus
	serr   error
	events []runtime.Event
	cfg    config.ControllerConfig
}
type reconcileDoneMsg struct {
	status runtime.ControllerStatus
	err    error
}

type detail struct {
	e      *env
	name   string
	gen    int
	w, h   int
	status runtime.ControllerStatus
	serr   error
	events []runtime.Event
	cfg    config.ControllerConfig // used when the daemon is unreachable
	offset int
	busy   bool
	spin   spinner.Model
	st     statusLine
}

func newDetail(e *env, s runtime.ControllerStatus) *detail {
	sp := spinner.New(spinner.WithSpinner(spinner.Dot))
	return &detail{e: e, name: s.Name, status: s, w: 80, h: 21, spin: sp}
}

func (d *detail) Title() string   { return "Controller " + d.name }
func (d *detail) Capturing() bool { return false }
func (d *detail) Resize(w, h int) { d.w, d.h = w, h }
func (d *detail) Keys() string {
	k := "r reconcile  e enable/disable  d dry-run  "
	if d.name == ddns.Name {
		k += "m records  a auth  "
	}
	return k + "↑/↓ scroll  esc back  ? help"
}
func (d *detail) Help() string {
	lines := []string{
		"Controller detail",
		"  r              reconcile now (waits up to 30s)",
		"  e              enable/disable (edits config, then reloads daemon)",
		"  d              toggle dry-run",
		"  up/down, pgup/pgdn   scroll",
		"  esc            back to dashboard",
	}
	if d.name == ddns.Name {
		lines = append(lines, "  m              edit managed DNS records and settings", "  a              Cloudflare authentication")
	}
	return strings.Join(lines, "\n")
}

func (d *detail) Init() tea.Cmd {
	d.gen++
	return tea.Batch(d.fetch(), d.tick())
}

func (d *detail) tick() tea.Cmd {
	g := d.gen
	return tea.Tick(refreshEvery, func(time.Time) tea.Msg { return detailTickMsg{g} })
}

func (d *detail) fetch() tea.Cmd {
	g, e, name := d.gen, d.e, d.name
	return func() tea.Msg {
		ctx, cancel := e.apiCtx(2 * time.Second)
		defer cancel()
		m := detailDataMsg{gen: g}
		m.status, m.serr = e.opts.Client.GetController(ctx, name)
		if m.serr == nil {
			m.events, _ = e.opts.Client.Events(ctx, name, 10)
		} else if cfg, err := config.Load(e.opts.Paths.Config); err == nil {
			m.cfg = cfg.Controller(name)
		}
		return m
	}
}

func (d *detail) Update(msg tea.Msg) tea.Cmd {
	switch m := msg.(type) {
	case detailTickMsg:
		if m.gen == d.gen {
			return tea.Batch(d.fetch(), d.tick())
		}
	case detailDataMsg:
		if m.gen != d.gen {
			return nil
		}
		d.serr = m.serr
		if m.serr == nil {
			d.status, d.events = m.status, m.events
		} else {
			d.status.Enabled, d.status.DryRun = m.cfg.Enabled, m.cfg.DryRun
		}
	case spinner.TickMsg:
		if !d.busy {
			return nil
		}
		var c tea.Cmd
		d.spin, c = d.spin.Update(msg)
		return c
	case reconcileDoneMsg:
		d.busy = false
		if m.err != nil {
			d.st.fail(m.err)
		} else {
			d.status = m.status
			d.st.ok("reconcile finished: " + string(m.status.Phase))
		}
		return d.fetch()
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

func (d *detail) key(m tea.KeyMsg) tea.Cmd {
	switch m.String() {
	case "esc", "backspace", "left":
		return pop()
	case "up", "k":
		if d.offset > 0 {
			d.offset--
		}
	case "down", "j":
		d.offset++
	case "pgup":
		d.offset = max(0, d.offset-d.h/2)
	case "pgdown":
		d.offset += d.h / 2
	case "home", "g":
		d.offset = 0
	case "r":
		if d.busy {
			return nil
		}
		d.busy = true
		d.st.clear()
		return tea.Batch(d.reconcile(), d.spin.Tick)
	case "e":
		return d.e.toggleCmd(d.name, false)
	case "d":
		return d.e.toggleCmd(d.name, true)
	case "m":
		if d.name == ddns.Name {
			return push(newRecords(d.e))
		}
	case "a":
		if d.name == ddns.Name {
			return push(newAuth(d.e))
		}
	}
	return nil
}

func (d *detail) reconcile() tea.Cmd {
	e, name := d.e, d.name
	return func() tea.Msg {
		ctx, cancel := e.apiCtx(35 * time.Second)
		defer cancel()
		s, err := e.opts.Client.Reconcile(ctx, name, api.ReconcileRequest{Wait: 30 * time.Second})
		return reconcileDoneMsg{status: s, err: err}
	}
}

func (d *detail) lines() []string {
	st := d.e.st
	s := d.status
	var l []string
	l = append(l, st.bold.Render(s.Name)+"  "+st.badge(s.Phase)+st.dim.Render("  "+s.Description))
	if d.serr != nil {
		l = append(l, st.warn.Render("daemon status unavailable: ")+errText(d.serr))
		l = append(l, st.dim.Render("showing config values only"))
	}
	l = append(l, fmt.Sprintf("enabled: %s   dry-run: %s   failures: %d", yesNo(s.Enabled), yesNo(s.DryRun), s.ConsecutiveFailures))
	l = append(l, fmt.Sprintf("last reconcile: %s   last success: %s   next: %s", ago(s.LastReconcileTime), ago(s.LastSuccessTime), ago(s.NextReconcileTime)))
	if s.LastError != "" {
		l = append(l, st.bad.Render("last error: ")+s.LastError)
	}
	l = append(l, "", st.bold.Render("Conditions"))
	if len(s.Conditions) == 0 {
		l = append(l, st.dim.Render("  (none)"))
	} else {
		rows := make([][]string, len(s.Conditions))
		for i, c := range s.Conditions {
			rows[i] = []string{c.Type, string(c.Status), nonEmpty(c.Reason, "-"), agoT(c.LastTransitionTime), nonEmpty(c.Message, "-")}
		}
		l = append(l, strings.Split(renderTable(st, []string{"TYPE", "STATUS", "REASON", "SINCE", "MESSAGE"}, rows, d.w, -1), "\n")...)
	}
	l = append(l, "", st.bold.Render("Details"))
	l = append(l, renderControllerDetails(st, s.Name, s.Details, d.w)...)
	l = append(l, "", st.bold.Render("Recent events"))
	if len(d.events) == 0 {
		l = append(l, st.dim.Render("  (none)"))
	}
	for _, ev := range d.events {
		kind := st.dim.Render(string(ev.Kind))
		if ev.Kind == runtime.EventWarning {
			kind = st.warn.Render(string(ev.Kind))
		}
		l = append(l, fmt.Sprintf("  %s  %s  %s  %s", st.dim.Render(ev.Time.Local().Format("15:04:05")), kind, ev.Reason, ev.Message))
	}
	return l
}

func (d *detail) View() string {
	lines := d.lines()
	// reserve rows for the status line / spinner
	avail := max(3, d.h-2)
	maxOff := max(0, len(lines)-avail)
	if d.offset > maxOff {
		d.offset = maxOff
	}
	end := min(len(lines), d.offset+avail)
	out := strings.Join(lines[d.offset:end], "\n")
	foot := ""
	switch {
	case d.busy:
		foot = d.spin.View() + " reconciling " + d.name + "..."
	case d.st.text != "":
		foot = d.st.render(d.e.st)
	}
	if len(lines) > avail {
		out += "\n" + d.e.st.dim.Render(fmt.Sprintf("-- %d-%d of %d lines --", d.offset+1, end, len(lines)))
	}
	return out + "\n" + foot
}
