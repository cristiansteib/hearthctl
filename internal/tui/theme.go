package tui

import "github.com/charmbracelet/lipgloss"

// Coal & Ember palette. Every colour has a 256-colour and 16-colour fallback,
// and a light-terminal variant. The terminal background is never painted.
func color(darkTrue, darkANSI256, darkANSI, lightTrue, lightANSI256, lightANSI string) lipgloss.TerminalColor {
	return lipgloss.CompleteAdaptiveColor{
		Dark:  lipgloss.CompleteColor{TrueColor: darkTrue, ANSI256: darkANSI256, ANSI: darkANSI},
		Light: lipgloss.CompleteColor{TrueColor: lightTrue, ANSI256: lightANSI256, ANSI: lightANSI},
	}
}

var (
	cText  = color("#F6F2EC", "255", "15", "#16130F", "233", "0") // Ash / Coal
	cStone = color("#6B635A", "242", "8", "#6B635A", "242", "8")  // Stone
	cSmoke = color("#A89F95", "248", "7", "#5E564E", "240", "8")  // Smoke
	cLine  = color("#3A332C", "237", "8", "#C9C1B6", "251", "7")  // Line-dark
	cGlow  = color("#F4A259", "215", "11", "#B8651B", "130", "3") // Glow
	cEmber = color("#E2582B", "166", "9", "#C94A1F", "166", "1")  // Ember
	cOK    = color("#3FB27F", "72", "2", "#2C8A60", "29", "2")    // ok
	cWarn  = color("#F2B544", "214", "3", "#B7791F", "136", "3")  // warn
	cBad   = color("#C9363B", "167", "1", "#B3262B", "124", "1")  // bad
)

// styles holds every lipgloss style the UI uses.
type styles struct {
	text, dim, smoke, line, title, key, sel, bar, ok, warn, bad, input lipgloss.Style
}

func newStyles() styles {
	fg := func(c lipgloss.TerminalColor) lipgloss.Style { return lipgloss.NewStyle().Foreground(c) }
	return styles{
		text:  fg(cText),
		dim:   fg(cStone),
		smoke: fg(cSmoke),
		line:  fg(cLine),
		title: fg(cGlow).Bold(true),
		key:   fg(cGlow),
		sel:   lipgloss.NewStyle().Bold(true),
		bar:   fg(cEmber).Bold(true),
		ok:    fg(cOK),
		warn:  fg(cWarn),
		bad:   fg(cBad),
		input: fg(cEmber),
	}
}

// health returns the style for a Column.Health value.
func (s styles) health(h string) lipgloss.Style {
	switch h {
	case "ok":
		return s.ok
	case "warn":
		return s.warn
	case "bad":
		return s.bad
	}
	return s.text
}
