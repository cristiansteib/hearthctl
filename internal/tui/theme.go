package tui

import "github.com/charmbracelet/lipgloss"

// Coal & Frost palette. Cool colours (frost, sky, iris) mean information or
// something you can press; warm colours are reserved for state that needs
// attention: amber is degraded or pending, red is failed. Every colour has a
// 256-colour and 16-colour fallback and a light-terminal variant. The
// terminal background is never painted, except for the breadcrumb chips.
func color(darkTrue, darkANSI256, darkANSI, lightTrue, lightANSI256, lightANSI string) lipgloss.TerminalColor {
	return lipgloss.CompleteAdaptiveColor{
		Dark:  lipgloss.CompleteColor{TrueColor: darkTrue, ANSI256: darkANSI256, ANSI: darkANSI},
		Light: lipgloss.CompleteColor{TrueColor: lightTrue, ANSI256: lightANSI256, ANSI: lightANSI},
	}
}

var (
	cText  = color("#ECEFF4", "255", "15", "#16181D", "233", "0") // Snow / Coal
	cStone = color("#636B78", "242", "8", "#6B7280", "242", "8")  // Stone: secondary
	cSmoke = color("#A3ABB8", "248", "7", "#4B5361", "240", "8")  // Smoke: labels
	cLine  = color("#3B4252", "238", "8", "#C5CBD5", "251", "7")  // Line: borders
	cFrost = color("#5FD7E8", "81", "14", "#0B7285", "31", "6")   // Frost: titles, brand
	cSky   = color("#6CA8F2", "75", "12", "#1D5FA8", "25", "4")   // Sky: keys, in progress
	cIris  = color("#C792EA", "176", "13", "#7E3FA6", "91", "5")  // Iris: resource numbers
	cOK    = color("#5BC489", "78", "2", "#23804F", "29", "2")    // ok
	cWarn  = color("#E8C547", "221", "3", "#9A7400", "136", "3")  // degraded, pending
	cBad   = color("#EF5F6B", "203", "9", "#B3262B", "124", "1")  // failed, error
	cChip  = color("#0E1117", "233", "0", "#FFFFFF", "231", "15") // text on a chip
)

// styles holds every lipgloss style the UI uses.
type styles struct {
	text, dim, smoke, line, title, key, num, sel, bar, ok, info, warn, bad, input, logo lipgloss.Style
	chip, chipDim                                                                       lipgloss.Style
}

func newStyles() styles {
	fg := func(c lipgloss.TerminalColor) lipgloss.Style { return lipgloss.NewStyle().Foreground(c) }
	return styles{
		text:    fg(cText),
		dim:     fg(cStone),
		smoke:   fg(cSmoke),
		line:    fg(cLine),
		title:   fg(cFrost).Bold(true),
		key:     fg(cSky).Bold(true),
		num:     fg(cIris).Bold(true),
		sel:     lipgloss.NewStyle().Bold(true),
		bar:     fg(cFrost).Bold(true),
		ok:      fg(cOK),
		info:    fg(cSky),
		warn:    fg(cWarn),
		bad:     fg(cBad),
		input:   fg(cFrost),
		logo:    fg(cFrost),
		chip:    lipgloss.NewStyle().Foreground(cChip).Background(cFrost).Bold(true),
		chipDim: lipgloss.NewStyle().Foreground(cText).Background(cLine),
	}
}

// health returns the style for a Column.Health value.
func (s styles) health(h string) lipgloss.Style {
	switch h {
	case "ok":
		return s.ok
	case "info":
		return s.info
	case "warn":
		return s.warn
	case "bad":
		return s.bad
	}
	return s.text
}
