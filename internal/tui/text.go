package tui

import (
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"time"

	"github.com/charmbracelet/lipgloss"

	"github.com/cristiansteib/hearthctl/internal/api"
	"github.com/cristiansteib/hearthctl/internal/resources"
)

// width is the display width of s (ANSI-aware, wide runes count 2).
func width(s string) int { return lipgloss.Width(s) }

// truncate shortens plain text s to at most n display cells, ending in "…".
func truncate(s string, n int) string {
	if n <= 0 {
		return ""
	}
	s = strings.ReplaceAll(s, "\n", " ")
	if width(s) <= n {
		return s
	}
	var b strings.Builder
	w := 0
	for _, r := range s {
		rw := width(string(r))
		if w+rw > n-1 {
			break
		}
		b.WriteRune(r)
		w += rw
	}
	return b.String() + "…"
}

// clip cuts a styled line to n cells without breaking escape sequences.
func clip(s string, n int) string {
	if width(s) <= n {
		return s
	}
	return lipgloss.NewStyle().MaxWidth(n).Render(s)
}

func padRight(s string, n int) string {
	if w := width(s); w < n {
		return s + strings.Repeat(" ", n-w)
	}
	return s
}

func padLeft(s string, n int) string {
	if w := width(s); w < n {
		return strings.Repeat(" ", n-w) + s
	}
	return s
}

// center places s in the middle of n cells.
func center(s string, n int) string {
	w := width(s)
	if w >= n {
		return clip(s, n)
	}
	l := (n - w) / 2
	return strings.Repeat(" ", l) + s + strings.Repeat(" ", n-w-l)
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

// errText turns an error into one line that says what happened and, where
// known, how to fix it.
func errText(err error) string {
	if err == nil {
		return ""
	}
	var ae *api.Error
	if errors.As(err, &ae) {
		msg := upperFirst(ae.Message)
		if ae.Hint != "" {
			msg += ". Try: " + ae.Hint
		}
		return msg
	}
	msg := upperFirst(err.Error())
	switch {
	case errors.Is(err, fs.ErrPermission):
		msg += ". Add your user to the hearthctl group: sudo usermod -aG hearthctl $USER"
	case errors.Is(err, resources.ErrReadOnly):
		msg += ". This kind can only be viewed"
	}
	return msg
}

func isUnavailable(err error) bool {
	var ae *api.Error
	return errors.As(err, &ae) && ae.Code == api.CodeUnavailable
}

func upperFirst(s string) string {
	if s == "" {
		return s
	}
	r := []rune(s)
	if r[0] >= 'a' && r[0] <= 'z' {
		r[0] -= 'a' - 'A'
	}
	return string(r)
}

// plural is the title form of a kind: DNSRecord -> DNSRecords.
func plural(k resources.Kind) string {
	switch {
	case strings.HasSuffix(k.Name, "s"):
		return k.Name + "es"
	case strings.HasSuffix(k.Name, "y"):
		return strings.TrimSuffix(k.Name, "y") + "ies"
	}
	return k.Name + "s"
}
