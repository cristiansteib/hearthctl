package tui

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/charmbracelet/lipgloss"

	"github.com/cristiansteib/hearthctl/internal/api"
	"github.com/cristiansteib/hearthctl/internal/runtime"
)

// env carries dependencies shared by all screens (no package-level state).
type env struct {
	ctx  context.Context
	opts Options
	st   styles
}

func newEnv(ctx context.Context, opts Options) *env {
	return &env{ctx: ctx, opts: opts, st: newStyles()}
}

// styles. lipgloss honours NO_COLOR (and non-TTY) through its color profile;
// every badge also carries a text label so meaning never depends on color.
type styles struct {
	title, dim, bold, ok, warn, bad, info, sel, errLine, okLine lipgloss.Style
}

func newStyles() styles {
	c := func(s string) lipgloss.Style { return lipgloss.NewStyle().Foreground(lipgloss.Color(s)) }
	return styles{
		title:   lipgloss.NewStyle().Bold(true),
		dim:     c("8"),
		bold:    lipgloss.NewStyle().Bold(true),
		ok:      c("2"),
		warn:    c("3"),
		bad:     c("1"),
		info:    c("4"),
		sel:     lipgloss.NewStyle().Bold(true),
		errLine: c("1").Bold(true),
		okLine:  c("2"),
	}
}

func (s styles) badge(p runtime.Phase) string {
	switch p {
	case runtime.PhaseReady:
		return s.ok.Render("● Ready")
	case runtime.PhaseDegraded:
		return s.warn.Render("▲ Degraded")
	case runtime.PhaseFailed:
		return s.bad.Render("✖ Failed")
	case runtime.PhaseStarting:
		return s.info.Render("◌ Starting")
	case runtime.PhaseDisabled:
		return s.dim.Render("○ Disabled")
	case "":
		return s.dim.Render("? Unknown")
	}
	return string(p)
}

// statusLine is a transient message under a screen's content.
type statusLine struct {
	text  string
	isErr bool
}

func (l *statusLine) ok(t string)    { l.text, l.isErr = t, false }
func (l *statusLine) fail(err error) { l.text, l.isErr = errText(err), true }
func (l *statusLine) clear()         { l.text = "" }
func (l statusLine) render(s styles) string {
	if l.text == "" {
		return ""
	}
	if l.isErr {
		return s.errLine.Render("! " + l.text)
	}
	return s.okLine.Render(l.text)
}

// errText turns an error into a one-line message, adding the api hint when
// available and a sudo hint for permission problems.
func errText(err error) string {
	if err == nil {
		return ""
	}
	var ae *api.Error
	if errors.As(err, &ae) {
		msg := ae.Message
		if ae.Hint != "" {
			msg += " (hint: " + ae.Hint + ")"
		}
		return msg
	}
	if errors.Is(err, fs.ErrPermission) {
		return err.Error() + " - run `sudo hearthctl ui`"
	}
	return err.Error()
}

func isUnavailable(err error) bool {
	var ae *api.Error
	return errors.As(err, &ae) && ae.Code == api.CodeUnavailable
}

func truncate(s string, n int) string {
	if n <= 0 {
		return ""
	}
	s = strings.ReplaceAll(s, "\n", " ")
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	if n == 1 {
		return "…"
	}
	r := []rune(s)
	return string(r[:n-1]) + "…"
}

func ago(t *time.Time) string {
	if t == nil || t.IsZero() {
		return "never"
	}
	return agoT(*t)
}

func agoT(t time.Time) string {
	d := time.Since(t)
	switch {
	case d < 0:
		return "in " + dur(-d)
	case d < 2*time.Second:
		return "just now"
	}
	return dur(d) + " ago"
}

func dur(d time.Duration) string {
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	}
	return fmt.Sprintf("%dd", int(d.Hours()/24))
}

func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

// wrapChunks hard-wraps s into lines of at most n runes (for long URLs).
func wrapChunks(s string, n int) []string {
	if n < 10 {
		n = 10
	}
	r := []rune(s)
	var out []string
	for len(r) > n {
		out = append(out, string(r[:n]))
		r = r[n:]
	}
	return append(out, string(r))
}

// renderTable lays out a left-aligned table fitting width, shrinking the
// widest columns first. Cells may contain ANSI styling.
func renderTable(st styles, headers []string, rows [][]string, width int, cursor int) string {
	cols := len(headers)
	w := make([]int, cols)
	for i, h := range headers {
		w[i] = lipgloss.Width(h)
	}
	for _, r := range rows {
		for i := 0; i < cols && i < len(r); i++ {
			if x := lipgloss.Width(r[i]); x > w[i] {
				w[i] = x
			}
		}
	}
	const gap = 2
	total := func() int {
		t := 2 + gap*(cols-1)
		for _, x := range w {
			t += x
		}
		return t
	}
	for total() > width {
		mi := 0
		for i := range w {
			if w[i] > w[mi] {
				mi = i
			}
		}
		if w[mi] <= 4 {
			break
		}
		w[mi]--
	}
	cell := func(s string, n int) string {
		if lipgloss.Width(s) > n {
			if !strings.Contains(s, "\x1b") {
				s = truncate(s, n)
			}
		}
		return lipgloss.NewStyle().Width(n).MaxWidth(n).Render(s)
	}
	line := func(prefix string, r []string) string {
		parts := make([]string, cols)
		for i := 0; i < cols; i++ {
			v := ""
			if i < len(r) {
				v = r[i]
			}
			parts[i] = cell(v, w[i])
		}
		return prefix + strings.Join(parts, strings.Repeat(" ", gap))
	}
	hs := make([]string, cols)
	for i, h := range headers {
		hs[i] = st.dim.Render(h)
	}
	out := []string{line("  ", hs)}
	for i, r := range rows {
		p := "  "
		if i == cursor {
			p = st.bold.Render("> ")
		}
		out = append(out, line(p, r))
	}
	return strings.Join(out, "\n")
}

func asAPIError(err error) (*api.Error, bool) {
	var ae *api.Error
	if errors.As(err, &ae) {
		return ae, true
	}
	return nil, false
}
