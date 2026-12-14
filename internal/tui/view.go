package tui

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode"

	"github.com/cristiansteib/hearthctl/internal/resources"
	"github.com/cristiansteib/hearthctl/internal/runtime"
)

var glyphFrames = []string{"◜", "◝", "◞", "◟"}

func (m *Model) headerHeight() int {
	if m.h < 20 {
		return 1
	}
	return 2
}

func (m *Model) promptHeight() int {
	if m.mode == mCommand || m.mode == mFilter {
		return 1
	}
	return 0
}

func (m *Model) bodyHeight() int { return max(3, m.h-m.headerHeight()-m.promptHeight()-1) }
func (m *Model) tableRows() int  { return max(1, m.bodyHeight()-3) }
func (m *Model) docRows() int    { return max(1, m.bodyHeight()-2) }

func (m *Model) clampScroll() {
	n, rows := len(m.visible()), m.tableRows()
	if m.sel < m.top {
		m.top = m.sel
	}
	if m.sel >= m.top+rows {
		m.top = m.sel - rows + 1
	}
	m.top = max(0, min(m.top, n-rows))
}

// View renders the whole screen: exactly h lines, none wider than w.
func (m *Model) View() string {
	if m.w < minW || m.h < minH {
		return m.tooSmall()
	}
	var lines []string
	lines = append(lines, m.header()...)
	if m.promptHeight() > 0 {
		lines = append(lines, m.prompt())
	}
	lines = append(lines, m.body()...)
	lines = append(lines, m.footer())
	for len(lines) < m.h {
		lines = append(lines, "")
	}
	lines = lines[:m.h]
	for i, l := range lines {
		lines[i] = clip(l, m.w)
	}
	return strings.Join(lines, "\n")
}

func (m *Model) tooSmall() string {
	w, h := max(m.w, 1), max(m.h, 1)
	lines := make([]string, h)
	lines[h/2] = m.st.warn.Render(center(fmt.Sprintf("Terminal too small (need %dx%d)", minW, minH), w))
	return strings.Join(lines, "\n")
}

// --- header ---------------------------------------------------------------

func (m *Model) contextLine() string {
	st := m.st
	parts := []string{st.title.Render("hearthctl") + " " + st.smoke.Render(m.o.Version)}
	if m.host != "" {
		parts = append(parts, st.text.Render(m.host))
	}
	switch {
	case m.o.Client == nil:
	case !m.haveHealth:
		parts = append(parts, st.dim.Render("daemon …"))
	case !m.daemonUp:
		parts = append(parts, st.bad.Render("daemon down"))
	case m.health.Status == "degraded":
		parts = append(parts, st.warn.Render("daemon degraded"))
	default:
		up := "daemon up"
		if !m.health.StartedAt.IsZero() {
			up += " " + dur(m.now().Sub(m.health.StartedAt))
		}
		parts = append(parts, st.text.Render(up))
	}
	if ip := m.publicIP(); ip != "" {
		parts = append(parts, st.smoke.Render("ip")+" "+st.text.Render(ip))
	}
	return strings.Join(parts, "   ")
}

// publicIP comes from the ddns controller's status details, if any.
func (m *Model) publicIP() string {
	for _, c := range m.ctrls {
		if c.Name != "ddns" || len(c.Details) == 0 {
			continue
		}
		var d struct {
			IPs map[string]struct {
				Address string `json:"address"`
			} `json:"ips"`
		}
		if json.Unmarshal(c.Details, &d) != nil {
			return ""
		}
		if a := d.IPs["ipv4"].Address; a != "" {
			return a
		}
		return d.IPs["ipv6"].Address
	}
	return ""
}

func (m *Model) healthLine() string {
	st := m.st
	if m.o.Client == nil || !m.haveHealth {
		return ""
	}
	if !m.daemonUp {
		return st.dim.Render("Live status is off. Start the daemon: sudo systemctl start hearthctl")
	}
	var parts []string
	for _, c := range m.ctrls {
		ps := st.text
		switch c.Phase {
		case runtime.PhaseReady:
			ps = st.ok
		case runtime.PhaseDegraded, runtime.PhaseStarting:
			ps = st.warn
		case runtime.PhaseFailed:
			ps = st.bad
		case runtime.PhaseDisabled:
			ps = st.dim
		}
		parts = append(parts, st.smoke.Render(c.Name)+" "+ps.Render(string(c.Phase)))
	}
	l := strings.Join(parts, "   ")
	if m.health.ConfigError != "" {
		l += "   " + st.warn.Render("config not loaded: "+m.health.ConfigError)
	}
	return l
}

type hint struct{ key, label string }

// hints lists only the actions valid for the current view and kind.
func (m *Model) hints() []hint {
	k := m.kind
	switch m.cur() {
	case vHelp:
		return []hint{{"esc", "back"}, {":", "command"}}
	case vAuth:
		return []hint{{"esc", "back"}}
	case vDescribe, vYAML:
		h := []hint{{"esc", "back"}}
		if m.cur() == vDescribe {
			h = append(h, hint{"y", "yaml"})
		} else {
			h = append(h, hint{"d", "describe"})
		}
		if !k.ReadOnly {
			h = append(h, hint{"e", "edit"})
		}
		if m.canReconcile() {
			h = append(h, hint{"r", "reconcile"})
		}
		if k.Name == resources.KindController && !k.ReadOnly {
			h = append(h, hint{"t", "toggle"})
		}
		return append(h, hint{"?", "help"})
	}
	h := []hint{{":", "command"}, {"/", "filter"}, {"?", "help"}, {"d", "describe"}, {"y", "yaml"}}
	if !k.ReadOnly {
		h = append(h, hint{"e", "edit"})
	}
	if (k.Creatable && !k.ReadOnly) || (k.Name == resources.KindSecret && m.o.Secrets != nil) {
		h = append(h, hint{"a", "add"})
	}
	if k.Deletable {
		h = append(h, hint{"ctrl-d", "delete"})
	}
	if m.canReconcile() {
		h = append(h, hint{"r", "reconcile"})
	}
	if k.Name == resources.KindController && !k.ReadOnly {
		h = append(h, hint{"t", "toggle"})
	}
	return h
}

func (m *Model) canReconcile() bool {
	return m.o.Client != nil && m.kind.Name != resources.KindSecret
}

// hintGrid lays hints out column-major in rows lines within avail cells.
func (m *Model) hintGrid(rows, avail int) []string {
	hs := m.hints()
	out := make([]string, rows)
	used := 0
	for c := 0; c*rows < len(hs); c++ {
		col := hs[c*rows : min(len(hs), (c+1)*rows)]
		cw := 0
		for _, h := range col {
			cw = max(cw, width("<"+h.key+"> "+h.label))
		}
		gap := 0
		if c > 0 {
			gap = 2
		}
		if used+gap+cw > avail {
			break
		}
		for r := 0; r < rows; r++ {
			cellTxt := ""
			if r < len(col) {
				cellTxt = m.st.key.Render("<"+col[r].key+">") + " " + m.st.smoke.Render(col[r].label)
			}
			out[r] = padRight(out[r], used) + strings.Repeat(" ", gap) + padRight(cellTxt, cw)
		}
		used += gap + cw
	}
	return out
}

func (m *Model) glyph() string {
	if m.busy > 0 {
		return m.st.title.Render(glyphFrames[m.frame%len(glyphFrames)])
	}
	return m.st.dim.Render(glyphFrames[1])
}

func (m *Model) header() []string {
	inner := m.w - 3 // leading space, glyph, trailing space
	left := []string{m.contextLine()}
	if m.headerHeight() == 2 {
		left = append(left, m.healthLine())
	}
	lw := 0
	for _, l := range left {
		lw = max(lw, width(l))
	}
	lw = min(lw, inner)
	var grid []string
	if m.w >= 100 && len(left) == 2 {
		start := lw + 4
		if avail := inner - start - 1; avail > 10 {
			grid = m.hintGrid(len(left), avail)
		}
	}
	out := make([]string, len(left))
	for i, l := range left {
		l = clip(l, inner)
		if grid != nil {
			l = padRight(l, lw+4) + grid[i]
		}
		l = padRight(clip(l, inner), inner)
		if i == 0 {
			l += " " + m.glyph()
		}
		out[i] = " " + l
	}
	return out
}

// --- prompt and footer ----------------------------------------------------

func (m *Model) prompt() string {
	st := m.st
	sigil := ":"
	if m.mode == mFilter {
		sigil = "/"
	}
	l := " " + st.input.Render(sigil) + st.text.Render(m.input) + st.input.Render("█")
	if m.mode == mCommand {
		if s := m.suggest(m.input); s != "" {
			l += st.dim.Render(s[len(strings.ToLower(strings.TrimSpace(m.input))):] + "  tab to complete")
		}
	} else {
		l += st.dim.Render("  enter to keep, esc to clear")
	}
	return l
}

func (m *Model) footer() string {
	st := m.st
	crumbs := []string{strings.ToLower(m.kind.Plural)}
	if !m.hasKind {
		crumbs[0] = "loading"
	}
	for _, v := range m.stack[1:] {
		crumbs = append(crumbs, v.String())
	}
	var cs []string
	for i, c := range crumbs {
		s := st.smoke
		if i == len(crumbs)-1 {
			s = st.key
		}
		cs = append(cs, s.Render("<"+c+">"))
	}
	left := " " + strings.Join(cs, " ")
	text, level := m.flash.text, m.flash.level
	if text == "" && m.listErr != nil {
		text, level = errText(m.listErr), "bad"
	}
	if text == "" {
		return left
	}
	room := m.w - width(left) - 3
	if room < 8 {
		return left
	}
	fs := st.text
	switch level {
	case "warn":
		fs = st.warn
	case "bad":
		fs = st.bad
	}
	f := fs.Render(truncate(text, room))
	return padRight(left, m.w-1-width(f)) + f
}

// --- body -----------------------------------------------------------------

func (m *Model) body() []string {
	h, w := m.bodyHeight(), m.w
	inner := w - 2
	switch m.cur() {
	case vHelp:
		return box(m.st, "Help", m.helpLines(inner), w, h)
	case vAuth:
		var ls []string
		if m.auth != nil {
			ls = m.auth.view(inner)
		}
		return box(m.st, "Cloudflare token", ls, w, h)
	case vDescribe, vYAML:
		ls := m.docLines(inner)
		rows := m.docRows()
		off := max(0, min(m.doc.off, len(ls)-rows))
		ls = ls[off:]
		t := "Describe"
		if m.cur() == vYAML {
			t = "YAML"
		}
		title := fmt.Sprintf("%s(%s/%s)", t, strings.ToLower(m.kind.Plural), m.doc.name)
		if len(m.doc.lines) > rows || len(ls) > rows {
			title += fmt.Sprintf("[%d%%]", 100*min(off+rows, off+len(ls))/max(1, off+len(ls)))
		}
		return box(m.st, title, ls, w, h)
	}
	return m.tableBody(w, h)
}

func (m *Model) tableBody(w, h int) []string {
	st := m.st
	inner := w - 2
	if !m.hasKind {
		return box(st, "", []string{st.dim.Render(" Loading…")}, w, h)
	}
	rows := m.visible()
	filter := m.filter
	if filter == "" {
		filter = "all"
	}
	l := fitColumns(m.kind.Columns, rows, inner-2)
	title := fmt.Sprintf("%s(%s)[%d]", plural(m.kind), filter, len(rows))
	if l.hidden > 0 {
		title += " …"
	}
	lines := renderTable(st, m.kind.Columns, rows, l, m.sel, m.top, m.tableRows(), inner)
	switch {
	case !m.loaded:
		lines = append(lines, st.dim.Render(" Loading…"))
	case len(rows) == 0 && m.listErr != nil:
		lines = append(lines, st.bad.Render(" "+truncate(errText(m.listErr), inner-2)))
	case len(rows) == 0:
		lines = append(lines, st.dim.Render(" "+truncate(m.emptyText(), inner-2)))
	}
	if m.mode == mConfirm {
		lines = m.overlayConfirm(lines, inner, h-2)
	}
	return box(st, title, lines, w, h)
}

// humanKind turns DNSRecord into "DNS records".
func humanKind(k resources.Kind) string {
	r := []rune(k.Name)
	var words []string
	start := 0
	for i := 1; i < len(r); i++ {
		if unicode.IsUpper(r[i]) && (unicode.IsLower(r[i-1]) || i+1 < len(r) && unicode.IsLower(r[i+1])) {
			words = append(words, string(r[start:i]))
			start = i
		}
	}
	words = append(words, string(r[start:]))
	for i, w := range words {
		if strings.ToUpper(w) != w {
			words[i] = strings.ToLower(w)
		}
	}
	last := len(words) - 1
	words[last] = plural(resources.Kind{Name: words[last]})
	return strings.Join(words, " ")
}

func (m *Model) emptyText() string {
	k := m.kind
	if m.filter != "" {
		return fmt.Sprintf("Nothing matches %q. Press esc to clear the filter.", m.filter)
	}
	switch {
	case k.Name == resources.KindSecret && m.o.Secrets != nil:
		return "No secrets stored yet. Press a to add a Cloudflare token."
	case k.Creatable && !k.ReadOnly:
		return fmt.Sprintf("No %s yet. Press a to add one.", humanKind(k))
	case k.Name == resources.KindEvent:
		return "No events yet. They appear here when a controller acts."
	}
	return fmt.Sprintf("No %s yet.", humanKind(k))
}

func (m *Model) overlayConfirm(lines []string, inner, h int) []string {
	st := m.st
	k := m.kind
	dw := min(inner-4, 64)
	var body []string
	body = append(body, " "+st.text.Bold(true).Render(truncate(fmt.Sprintf("Delete %s %s?", k.Name, m.confirm.Metadata.Name), dw-3)))
	if k.DeleteNote != "" {
		for _, l := range wrap(k.DeleteNote, dw-3) {
			body = append(body, " "+st.smoke.Render(l))
		}
	}
	body = append(body, "", " "+st.key.Render("<y>")+" "+st.smoke.Render("delete")+"   "+st.key.Render("<n>")+" "+st.smoke.Render("cancel (default)"))
	dlg := box(st, "Confirm", body, dw, len(body)+2)
	for len(lines) < h {
		lines = append(lines, "")
	}
	top := max(0, (h-len(dlg))/2)
	for i, d := range dlg {
		if top+i < len(lines) {
			lines[top+i] = center(d, inner)
		}
	}
	return lines
}

// wrap breaks plain text into lines of at most n cells on spaces.
func wrap(s string, n int) []string {
	var out []string
	cur := ""
	for _, w := range strings.Fields(s) {
		if cur != "" && width(cur)+1+width(w) > n {
			out = append(out, cur)
			cur = ""
		}
		if cur != "" {
			cur += " "
		}
		cur += w
	}
	if cur != "" {
		out = append(out, truncate(cur, n))
	}
	return out
}

func (m *Model) helpLines(inner int) []string {
	st := m.st
	sec := func(t string) string { return " " + st.title.Render(t) }
	item := func(k, d string) string { return "   " + st.key.Render(padRight(k, 16)) + st.text.Render(d) }
	out := []string{
		sec("Move"),
		item("j k  ↑ ↓", "select a row, or scroll"),
		item("PgUp PgDn", "page up or down"),
		item("g G", "first or last row"),
		item("enter  d", "describe the selected object"),
		item("y", "show its YAML"),
		item("esc", "go back, or clear the filter"),
		item("q", "go back; quits from the main table"),
		"",
		sec("Change"),
		item("e", "edit in $EDITOR; saving applies it"),
		item("a", "add a new object from a template"),
		item("ctrl-d", "delete (asks first)"),
		item("r", "reconcile the owning controller now"),
		item("t", "enable or disable a controller"),
		item("ctrl-r", "refresh now"),
		"",
		sec("Find"),
		item(":<kind>", "switch resource; tab completes"),
		item(":q", "quit"),
		item("/<text>", "filter rows; esc clears"),
		item("?", "this help"),
		"",
		sec("Resources"),
	}
	for _, k := range m.o.Store.Kinds() {
		names := strings.ToLower(k.Plural)
		if len(k.ShortNames) > 0 {
			names = ":" + strings.Join(k.ShortNames, " :")
		}
		var notes []string
		if k.ReadOnly {
			notes = append(notes, "read-only")
		}
		d := k.Description
		if len(notes) > 0 {
			d += " (" + strings.Join(notes, ", ") + ")"
		}
		out = append(out, item(names, truncate(d, max(1, inner-20))))
	}
	return out
}
