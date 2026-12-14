// Package tui is the k9s-style terminal UI (`hearthctl tui`). It browses and
// edits everything through the resources.Store contract (Controllers,
// DNSRecords, Events, Secrets) and uses the daemon API client only for the
// header (health, public IP) and for reconcile. It keeps working, minus live
// status, when the daemon is down.
package tui

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/cristiansteib/hearthctl/internal/api"
	"github.com/cristiansteib/hearthctl/internal/resources"
	"github.com/cristiansteib/hearthctl/internal/runtime"
	"github.com/cristiansteib/hearthctl/internal/secrets"
)

// Options are the dependencies of the TUI.
type Options struct {
	Store   resources.Store
	Client  api.Client    // optional: header health, public IP, reconcile
	Secrets secrets.Store // optional: `a` on Secrets opens the token prompt
	Version string
	Host    string // defaults to os.Hostname()
}

// Run starts the TUI in the alternate screen and blocks until it exits.
func Run(ctx context.Context, opts Options) error {
	p := tea.NewProgram(New(ctx, opts), tea.WithAltScreen(), tea.WithContext(ctx))
	_, err := p.Run()
	if err != nil && ctx.Err() != nil {
		return nil
	}
	return err
}

const (
	refreshEvery = 2 * time.Second
	flashFor     = 4 * time.Second
	spinEvery    = 120 * time.Millisecond
	minW, minH   = 60, 12
)

type view int

const (
	vTable view = iota
	vDescribe
	vYAML
	vHelp
	vAuth
)

func (v view) String() string {
	return [...]string{"table", "describe", "yaml", "help", "auth"}[v]
}

type inputMode int

const (
	mNone inputMode = iota
	mCommand
	mFilter
	mConfirm
)

type flashMsgT struct {
	text  string
	level string // "", "warn", "bad"
	id    int
}

// Model is the Bubble Tea model.
type Model struct {
	o    Options
	ctx  context.Context
	st   styles
	w, h int
	host string

	// table
	kind     resources.Kind
	hasKind  bool
	rows     []row
	loaded   bool
	listErr  error
	listSeq  int
	listing  bool
	cancel   context.CancelFunc
	sel, top int
	selName  string
	filter   string

	stack []view
	doc   doc

	mode    inputMode
	input   string
	confirm resources.Object

	// header
	haveHealth bool
	daemonUp   bool
	health     api.Health
	ctrls      []runtime.ControllerStatus

	busy  int
	frame int
	flash flashMsgT

	auth *authView

	// seams for tests
	after     func(d time.Duration, msg tea.Msg) tea.Cmd
	runEditor func(path string, done func(error) tea.Msg) tea.Cmd
	now       func() time.Time
}

// New builds the model. The first kind is chosen in Init (DNSRecords when ddns
// is enabled, else Controllers).
func New(ctx context.Context, o Options) *Model {
	host := o.Host
	if host == "" {
		host, _ = os.Hostname()
	}
	return &Model{
		o: o, ctx: ctx, st: newStyles(), w: 80, h: 24, host: host,
		stack: []view{vTable},
		after: func(d time.Duration, msg tea.Msg) tea.Cmd {
			return tea.Tick(d, func(time.Time) tea.Msg { return msg })
		},
		runEditor: execEditor,
		now:       time.Now,
	}
}

// execEditor suspends the UI and runs $VISUAL, $EDITOR or vi on path.
func execEditor(path string, done func(error) tea.Msg) tea.Cmd {
	ed := os.Getenv("VISUAL")
	if ed == "" {
		ed = os.Getenv("EDITOR")
	}
	if ed == "" {
		ed = "vi"
	}
	f := strings.Fields(ed)
	c := exec.Command(f[0], append(f[1:], path)...)
	return tea.ExecProcess(c, done)
}

// messages
type (
	tickMsg struct{}
	spinMsg struct{}
	bootMsg struct{ kind resources.Kind }
	listMsg struct {
		seq  int
		kind string
		objs []resources.Object
		err  error
	}
	headerMsg struct {
		health api.Health
		ctrls  []runtime.ControllerStatus
		err    error
	}
	flashClearMsg struct{ id int }
	// actionMsg is the result of a store or daemon action.
	actionMsg struct {
		text  string
		level string
		err   error
	}
)

func (m *Model) cur() view { return m.stack[len(m.stack)-1] }

func (m *Model) Init() tea.Cmd {
	return tea.Batch(m.bootCmd(), m.headerCmd(), m.after(refreshEvery, tickMsg{}))
}

// bootCmd picks the first kind: DNSRecords when ddns is enabled.
func (m *Model) bootCmd() tea.Cmd {
	o, ctx := m.o, m.ctx
	return func() tea.Msg {
		ctl, _ := o.Store.Kind(resources.KindController)
		rec, hasRec := o.Store.Kind(resources.KindDNSRecord)
		if !hasRec {
			return bootMsg{ctl}
		}
		c, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		if o.Client != nil {
			if cs, err := o.Client.ListControllers(c); err == nil {
				for _, s := range cs {
					if s.Name == "ddns" && s.Enabled {
						return bootMsg{rec}
					}
				}
				return bootMsg{ctl}
			}
		}
		if objs, err := o.Store.List(c, resources.KindController); err == nil {
			for _, ob := range objs {
				if ob.Metadata.Name == "ddns" {
					if v, ok := specBool(ob, "enabled"); ok && v {
						return bootMsg{rec}
					}
				}
			}
		}
		return bootMsg{ctl}
	}
}

func (m *Model) headerCmd() tea.Cmd {
	if m.o.Client == nil {
		return nil
	}
	c, ctx := m.o.Client, m.ctx
	return func() tea.Msg {
		cx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		h, err := c.Health(cx)
		if err != nil {
			return headerMsg{err: err}
		}
		cs, _ := c.ListControllers(cx)
		return headerMsg{health: h, ctrls: cs}
	}
}

// listCmd lists the current kind, cancelling any list still in flight.
func (m *Model) listCmd() tea.Cmd {
	if !m.hasKind {
		return nil
	}
	if m.cancel != nil {
		m.cancel()
	}
	ctx, cancel := context.WithTimeout(m.ctx, 10*time.Second)
	m.cancel = cancel
	m.listSeq++
	m.listing = true
	seq, kind, s := m.listSeq, m.kind.Name, m.o.Store
	return func() tea.Msg {
		defer cancel()
		objs, err := s.List(ctx, kind)
		return listMsg{seq: seq, kind: kind, objs: objs, err: err}
	}
}

// refresh re-reads whatever is on screen.
func (m *Model) refresh() tea.Cmd {
	cmds := []tea.Cmd{m.listCmd(), m.headerCmd()}
	if v := m.cur(); v == vDescribe || v == vYAML {
		cmds = append(cmds, m.docCmd(v, m.doc.name))
	}
	return tea.Batch(cmds...)
}

func (m *Model) setFlash(text, level string) tea.Cmd {
	m.flash.id++
	m.flash.text, m.flash.level = text, level
	return m.after(flashFor, flashClearMsg{m.flash.id})
}

func (m *Model) flashErr(err error) tea.Cmd { return m.setFlash(errText(err), "bad") }

// startBusy marks an apply/reconcile in flight; the header glyph spins.
func (m *Model) startBusy() tea.Cmd {
	m.busy++
	if m.busy == 1 {
		return m.after(spinEvery, spinMsg{})
	}
	return nil
}

func (m *Model) endBusy() {
	if m.busy > 0 {
		m.busy--
	}
}

func (m *Model) switchKind(k resources.Kind) tea.Cmd {
	m.kind, m.hasKind = k, true
	m.rows, m.loaded, m.listErr = nil, false, nil
	m.sel, m.top, m.selName, m.filter = 0, 0, "", ""
	m.stack = []view{vTable}
	return m.listCmd()
}

func (m *Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.w, m.h = msg.Width, msg.Height
		m.clampScroll()
		return m, nil
	case tickMsg:
		cmds := []tea.Cmd{m.headerCmd(), m.after(refreshEvery, tickMsg{})}
		if !m.listing {
			cmds = append(cmds, m.listCmd())
		}
		if v := m.cur(); v == vDescribe {
			cmds = append(cmds, m.docCmd(v, m.doc.name))
		}
		return m, tea.Batch(cmds...)
	case spinMsg:
		if m.busy > 0 {
			m.frame++
			return m, m.after(spinEvery, spinMsg{})
		}
		return m, nil
	case bootMsg:
		if m.hasKind {
			return m, nil
		}
		return m, m.switchKind(msg.kind)
	case listMsg:
		if msg.seq != m.listSeq || msg.kind != m.kind.Name {
			return m, nil
		}
		m.listing = false
		m.loaded = true
		if msg.err != nil {
			if m.ctx.Err() == nil {
				m.listErr = msg.err
			}
			return m, nil
		}
		m.listErr = nil
		m.rows = buildRows(m.kind.Columns, msg.objs)
		m.reselect()
		return m, nil
	case headerMsg:
		m.haveHealth = true
		m.daemonUp = msg.err == nil
		if msg.err == nil {
			m.health, m.ctrls = msg.health, msg.ctrls
		} else {
			m.ctrls = nil
		}
		return m, nil
	case docMsg:
		return m, m.onDoc(msg)
	case flashClearMsg:
		if msg.id == m.flash.id {
			m.flash.text = ""
		}
		return m, nil
	case actionMsg:
		m.endBusy()
		var c tea.Cmd
		if msg.err != nil {
			c = m.flashErr(msg.err)
		} else {
			c = m.setFlash(msg.text, msg.level)
		}
		return m, tea.Batch(c, m.refresh())
	case editReadyMsg:
		if msg.err != nil {
			return m, m.flashErr(msg.err)
		}
		return m, m.openEditor(msg.s)
	case editorDoneMsg:
		return m, m.onEditorDone(msg)
	case editAppliedMsg:
		return m, m.onEditApplied(msg)
	case tea.KeyMsg:
		return m, m.key(msg)
	}
	if m.cur() == vAuth && m.auth != nil {
		return m, m.auth.update(msg)
	}
	return m, nil
}

// reselect keeps the selection on the same object name across refreshes.
func (m *Model) reselect() {
	rows := m.visible()
	if m.selName != "" {
		for i, r := range rows {
			if r.name == m.selName {
				m.sel = i
				m.clampScroll()
				return
			}
		}
	}
	m.sel = min(m.sel, max(len(rows)-1, 0))
	m.syncSel()
}

func (m *Model) visible() []row { return filterRows(m.rows, m.filter) }

func (m *Model) syncSel() {
	rows := m.visible()
	m.selName = ""
	if m.sel >= 0 && m.sel < len(rows) {
		m.selName = rows[m.sel].name
	}
	m.clampScroll()
}

func (m *Model) move(d int) {
	n := len(m.visible())
	if n == 0 {
		return
	}
	m.sel = max(0, min(n-1, m.sel+d))
	m.syncSel()
}

func (m *Model) selected() (string, bool) {
	rows := m.visible()
	if m.sel >= 0 && m.sel < len(rows) {
		return rows[m.sel].name, true
	}
	return "", false
}
