// Package tui is the Bubble Tea terminal UI (`hearthctl ui`). It is a client
// of the daemon API plus the config file and secrets store; it keeps working
// (read-only status aside) when the daemon is down.
package tui

import (
	"context"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/cristiansteib/hearthctl/internal/api"
	"github.com/cristiansteib/hearthctl/internal/config"
	"github.com/cristiansteib/hearthctl/internal/secrets"
)

// Options are the dependencies of the TUI.
type Options struct {
	Client  api.Client
	Paths   config.Paths
	Secrets secrets.Store
	Version string
}

// Run starts the TUI in the alternate screen and blocks until it exits.
func Run(ctx context.Context, opts Options) error {
	e := newEnv(ctx, opts)
	p := tea.NewProgram(newRoot(e), tea.WithAltScreen(), tea.WithContext(ctx))
	_, err := p.Run()
	if err != nil && ctx.Err() != nil {
		return nil
	}
	return err
}

// screen is one page of the UI. Screens are pointers that mutate in place.
type screen interface {
	Title() string
	Init() tea.Cmd
	Update(tea.Msg) tea.Cmd
	View() string
	Keys() string // one-line footer
	Help() string // full help text
	Resize(w, h int)
	Capturing() bool // true while a text input owns the keyboard
}

type pushMsg struct{ s screen }
type popMsg struct{}

func push(s screen) tea.Cmd { return func() tea.Msg { return pushMsg{s} } }
func pop() tea.Cmd          { return func() tea.Msg { return popMsg{} } }

type root struct {
	e        *env
	stack    []screen
	w, h     int
	showHelp bool
}

func newRoot(e *env) *root {
	return &root{e: e, stack: []screen{newDashboard(e)}, w: 80, h: 24}
}

func (r *root) top() screen { return r.stack[len(r.stack)-1] }

func (r *root) bodyHeight() int {
	if h := r.h - 2; h > 3 {
		return h
	}
	return 3
}

func (r *root) Init() tea.Cmd { return r.top().Init() }

func (r *root) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch m := msg.(type) {
	case tea.WindowSizeMsg:
		r.w, r.h = m.Width, m.Height
		for _, s := range r.stack {
			s.Resize(r.w, r.bodyHeight())
		}
		return r, nil
	case pushMsg:
		r.showHelp = false
		r.stack = append(r.stack, m.s)
		m.s.Resize(r.w, r.bodyHeight())
		return r, m.s.Init()
	case popMsg:
		r.showHelp = false
		if len(r.stack) > 1 {
			r.stack = r.stack[:len(r.stack)-1]
			r.top().Resize(r.w, r.bodyHeight())
			return r, r.top().Init()
		}
		return r, nil
	case tea.KeyMsg:
		k := m.String()
		if k == "ctrl+c" {
			return r, tea.Quit
		}
		if !r.top().Capturing() {
			switch k {
			case "q":
				return r, tea.Quit
			case "?":
				r.showHelp = !r.showHelp
				return r, nil
			case "esc":
				if r.showHelp {
					r.showHelp = false
					return r, nil
				}
			}
		}
		if r.showHelp {
			return r, nil
		}
	}
	return r, r.top().Update(msg)
}

func (r *root) View() string {
	s := r.top()
	st := r.e.st
	head := st.title.Render("hearthctl") + " " + st.dim.Render(r.e.opts.Version) + st.dim.Render(" > ") + s.Title()
	body := s.View()
	foot := s.Keys()
	if r.showHelp {
		body = s.Help() + "\n\n" + st.dim.Render("press ? or esc to close help")
		foot = "? close help  q quit"
	}
	out := head + "\n" + body
	n := strings.Count(out, "\n") + 1
	for ; n < r.h-1; n++ {
		out += "\n"
	}
	out += "\n" + st.dim.Render(foot)
	return lipgloss.NewStyle().MaxWidth(r.w).MaxHeight(r.h).Render(out)
}
