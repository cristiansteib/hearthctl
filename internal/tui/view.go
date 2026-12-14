package tui

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode"

	"github.com/charmbracelet/lipgloss"

	"github.com/cristiansteib/hearthctl/internal/columns"
	"github.com/cristiansteib/hearthctl/internal/resources"
	"github.com/cristiansteib/hearthctl/internal/runtime"
)

var glyphFrames = []string{"◜", "◝", "◞", "◟"}

// fullHeader is the k9s-style five-line header: context on the left, the
// resource and key shortcuts in the middle, the logo on the right.
func (m *Model) fullHeader() bool { return m.h >= 22 && m.w >= 80 }

func (m *Model) headerHeight() int {
	if m.fullHeader() {
		return headerRows
	}
	return 1
}

// promptHeight is the command box: three lines while typing, else none.
func (m *Model) promptHeight() int {
	if m.mode == mCommand || m.mode == mFilter {
		return 3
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
		lines = append(lines, m.prompt()...)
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
	lines[h/2] = m.st.info.Render(center(fmt.Sprintf("Terminal too small (need %dx%d)", minW, minH), w))
	return strings.Join(lines, "\n")
}

// --- header ---------------------------------------------------------------

const headerRows = 5

// logo is the brand mark, drawn in box characters so every cell is one wide.
var logo = []string{
	"╻ ╻┏━╸┏━┓┏━┓╺┳╸╻ ╻┏━╸╺┳╸╻  ",
	"┣━┫┣╸ ┣━┫┣┳┛ ┃ ┣━┫┃   ┃ ┃  ",
	"╹ ╹┗━╸╹ ╹╹┗╸ ╹ ╹ ╹┗━╸ ╹ ┗━╸",
}

// daemonState is the daemon's state in a few words, styled by severity.
func (m *Model) daemonState() string {
	st := m.st
	switch {
	case m.o.Client == nil:
		return st.dim.Render("not connected")
	case !m.haveHealth:
		return st.info.Render("connecting…")
	case !m.daemonUp:
		return st.bad.Render("down")
	case m.health.Status == "degraded":
		return st.warn.Render("degraded")
	}
	up := "up"
	if !m.health.StartedAt.IsZero() {
		up += " " + dur(m.now().Sub(m.health.StartedAt))
	}
	out := st.ok.Render(up)
	if p := m.health.Process; p != nil {
		out += "   " + st.smoke.Render("cpu ") + st.text.Render(columns.Percent(p.CPUPercent)) +
			"   " + st.smoke.Render("mem ") + st.text.Render(columns.Quantity(float64(p.MemoryBytes)))
	}
	return out
}

// contextLine is the one-line header used on short or narrow screens.
func (m *Model) contextLine() string {
	st := m.st
	parts := []string{st.title.Render("hearthctl") + " " + st.smoke.Render(m.o.Version)}
	if m.host != "" {
		parts = append(parts, st.text.Render(m.host))
	}
	if m.o.Client != nil {
		parts = append(parts, st.smoke.Render("daemon ")+m.daemonState())
	}
	if ip := m.publicIP(); ip != "" {
		parts = append(parts, st.smoke.Render("ip ")+st.text.Render(ip))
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

// phaseStyle colours a controller phase: green ready, blue starting, amber
// degraded, red failed.
func (m *Model) phaseStyle(p runtime.Phase) lipgloss.Style {
	switch p {
	case runtime.PhaseReady:
		return m.st.ok
	case runtime.PhaseStarting:
		return m.st.info
	case runtime.PhaseDegraded:
		return m.st.warn
	case runtime.PhaseFailed:
		return m.st.bad
	case runtime.PhaseDisabled:
		return m.st.dim
	}
	return m.st.text
}

// controllersLine lists each controller with its phase.
func (m *Model) controllersLine() string {
	st := m.st
	if m.o.Client == nil || !m.haveHealth || !m.daemonUp {
		return st.dim.Render("-")
	}
	var parts []string
	for _, c := range m.ctrls {
		parts = append(parts, st.text.Render(c.Name)+" "+m.phaseStyle(c.Phase).Render(string(c.Phase)))
	}
	l := strings.Join(parts, "  ")
	if m.health.ConfigError != "" {
		l += "  " + st.warn.Render("config not loaded: "+m.health.ConfigError)
	}
	return l
}

// infoBlock is the left column of the full header.
func (m *Model) infoBlock() []string {
	st := m.st
	ip := m.publicIP()
	ipS := st.text.Render(ip)
	if ip == "" {
		ipS = st.dim.Render("-")
	}
	row := func(label, v string) string { return st.smoke.Render(padRight(label+":", 13)) + v }
	return []string{
		row("Host", st.text.Bold(true).Render(m.host)),
		row("Version", st.text.Render(m.o.Version)),
		row("Daemon", m.daemonState()),
		row("Public IP", ipS),
		row("Controllers", m.controllersLine()),
	}
}

// kindBlock lists the number shortcuts for each resource kind.
func (m *Model) kindBlock(rows int) []string {
	st := m.st
	kinds := m.o.Store.Kinds()
	var out []string
	for i, k := range kinds {
		if i >= 9 || i >= rows {
			break
		}
		name := st.smoke.Render(humanKind(k))
		if m.hasKind && k.Name == m.kind.Name {
			name = st.text.Bold(true).Render(humanKind(k))
		}
		out = append(out, st.num.Render(fmt.Sprintf("<%d>", i+1))+" "+name)
	}
	return out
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
	h := []hint{{":", "command"}, {"/", "filter"}, {"?", "help"}, {"q", "quit"}, {"d", "describe"}, {"y", "yaml"}}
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
		kw, cw := 0, 0
		for _, h := range col {
			kw = max(kw, width("<"+h.key+">"))
		}
		for _, h := range col {
			cw = max(cw, kw+1+width(h.label))
		}
		gap := 0
		if c > 0 {
			gap = 3
		}
		if used+gap+cw > avail {
			break
		}
		for r := 0; r < rows; r++ {
			cellTxt := ""
			if r < len(col) {
				cellTxt = padRight(m.st.key.Render("<"+col[r].key+">"), kw) + " " + m.st.smoke.Render(col[r].label)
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

// blockWidth is the widest line of a block.
func blockWidth(b []string) int {
	w := 0
	for _, l := range b {
		w = max(w, width(l))
	}
	return w
}

func (m *Model) header() []string {
	inner := m.w - 3 // leading space, trailing space, glyph
	if !m.fullHeader() {
		return []string{" " + padRight(clip(m.contextLine(), inner), inner) + " " + m.glyph()}
	}
	const gap = 3
	info := m.infoBlock()
	infoW := min(blockWidth(info), max(30, inner*3/5))
	room := inner - infoW // space right of the info block
	// When space runs out the logo goes first, then the resource numbers;
	// the key hints stay as long as one column of them fits.
	kb := m.kindBlock(headerRows)
	kbW := blockWidth(kb) + gap
	logoW := width(logo[0])
	if room < logoW+gap+kbW+gap+40 {
		logoW = 0
	} else {
		room -= logoW + gap
	}
	g := m.hintGrid(headerRows, room-gap-kbW)
	if blockWidth(g) == 0 {
		kb = nil
		g = m.hintGrid(headerRows, room-gap)
	}
	blocks, widths := [][]string{info}, []int{infoW}
	for _, b := range [][]string{kb, g} {
		if bw := blockWidth(b); bw > 0 {
			blocks, widths = append(blocks, b), append(widths, bw)
		}
	}
	out := make([]string, headerRows)
	for r := range out {
		l := ""
		for i, b := range blocks {
			if i > 0 {
				l += strings.Repeat(" ", gap)
			}
			cellTxt := ""
			if r < len(b) {
				cellTxt = clip(b[r], widths[i])
			}
			l += padRight(cellTxt, widths[i])
		}
		if logoW > 0 && r < len(logo) {
			l = padRight(l, inner-logoW) + m.st.logo.Render(logo[r])
		}
		l = padRight(clip(l, inner), inner)
		if r == 0 {
			l += " " + m.glyph()
		}
		out[r] = " " + l
	}
	return out
}

// --- prompt and footer ----------------------------------------------------

// prompt is the command box, outlined like k9s's: `:` commands, `/` filters.
func (m *Model) prompt() []string {
	st := m.st
	sigil := ">"
	if m.mode == mFilter {
		sigil = "/"
	}
	l := " 🔥" + st.input.Bold(true).Render(sigil) + " " + st.text.Render(m.input) + st.input.Render("█")
	if m.mode == mCommand {
		if s := m.suggest(m.input); s != "" {
			l += st.dim.Render(s[len(strings.ToLower(strings.TrimSpace(m.input))):] + "   tab to complete")
		}
	} else {
		l += st.dim.Render("   enter to keep, esc to clear")
	}
	return frame(st.input, "", []string{l}, m.w, 3)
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
		s := st.chipDim
		if i == len(crumbs)-1 {
			s = st.chip
		}
		cs = append(cs, s.Render(" "+c+" "))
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
	f := st.health(level).Render(truncate(text, room))
	if level == "" {
		f = st.info.Render(truncate(text, room))
	}
	return padRight(left, m.w-1-width(f)) + f
}

// boxTitle styles a k9s-style title: Kind(scope)[count].
func (m *Model) boxTitle(name, scope, count string) string {
	st := m.st
	t := st.title.Render(name)
	if scope != "" {
		t += st.text.Render("(") + st.num.Render(scope) + st.text.Render(")")
	}
	if count != "" {
		t += st.text.Render("[" + count + "]")
	}
	return t
}

// --- body -----------------------------------------------------------------

func (m *Model) body() []string {
	h, w := m.bodyHeight(), m.w
	inner := w - 2
	switch m.cur() {
	case vHelp:
		return box(m.st, m.st.title.Render("Help"), m.helpLines(inner), w, h)
	case vAuth:
		var ls []string
		if m.auth != nil {
			ls = m.auth.view(inner)
		}
		return box(m.st, m.st.title.Render("Cloudflare token"), ls, w, h)
	case vDescribe, vYAML:
		ls := m.docLines(inner)
		rows := m.docRows()
		off := max(0, min(m.doc.off, len(ls)-rows))
		ls = ls[off:]
		t := "Describe"
		if m.cur() == vYAML {
			t = "YAML"
		}
		pct := ""
		if len(m.doc.lines) > rows || len(ls) > rows {
			pct = fmt.Sprintf("%d%%", 100*min(off+rows, off+len(ls))/max(1, off+len(ls)))
		}
		title := m.boxTitle(t, strings.ToLower(m.kind.Plural)+"/"+m.doc.name, pct)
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
	title := m.boxTitle(plural(m.kind), filter, fmt.Sprint(len(rows)))
	if l.hidden > 0 {
		title += st.dim.Render(" …")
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
	dlg := frame(st.bad, st.bad.Bold(true).Render("Confirm"), body, dw, len(body)+2)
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

type helpItem struct {
	key, label string
	num        bool   // a resource number key, coloured apart
	note       string // dim suffix
}

type helpSection struct {
	title string
	items []helpItem
}

func (m *Model) helpSections() []helpSection {
	var res []helpItem
	for i, k := range m.o.Store.Kinds() {
		if i >= 9 {
			break
		}
		note := ""
		if len(k.ShortNames) > 0 {
			note = ":" + strings.Join(k.ShortNames, " :")
		}
		if k.ReadOnly {
			note += " read-only"
		}
		res = append(res, helpItem{key: fmt.Sprintf("<%d>", i+1), label: upperFirst(humanKind(k)), num: true, note: note})
	}
	res = append(res,
		helpItem{key: "<enter>", label: "Describe"},
		helpItem{key: "<d>", label: "Describe"},
		helpItem{key: "<y>", label: "YAML"},
		helpItem{key: "<e>", label: "Edit in $EDITOR"},
		helpItem{key: "<a>", label: "Add from a template"},
		helpItem{key: "<ctrl-d>", label: "Delete"},
		helpItem{key: "<r>", label: "Reconcile now"},
		helpItem{key: "<t>", label: "Enable or disable controller"},
	)
	return []helpSection{
		{"Resource", res},
		{"General", []helpItem{
			{key: "<:cmd>", label: "Command mode"},
			{key: "</term>", label: "Filter mode"},
			{key: "<tab>", label: "Complete command"},
			{key: "<ctrl-u>", label: "Command clear"},
			{key: "<esc>", label: "Back/Clear"},
			{key: "<?>", label: "Help"},
			{key: "<ctrl-r>", label: "Refresh"},
			{key: "<:q>", label: "Quit"},
			{key: "<ctrl-c>", label: "Quit now"},
		}},
		{"Navigation", []helpItem{
			{key: "<j>", label: "Down"},
			{key: "<k>", label: "Up"},
			{key: "<g>", label: "Goto top"},
			{key: "<shift-g>", label: "Goto bottom"},
			{key: "<ctrl-f>", label: "Page down"},
			{key: "<ctrl-b>", label: "Page up"},
		}},
	}
}

// renderSection draws one help section as a key column and a label column.
func (m *Model) renderSection(s helpSection) []string {
	st := m.st
	kw := 0
	for _, it := range s.items {
		kw = max(kw, width(it.key))
	}
	out := []string{st.title.Render(s.title)}
	for _, it := range s.items {
		ks := st.key
		if it.num {
			ks = st.num
		}
		l := padRight(ks.Render(it.key), kw+3) + st.smoke.Render(it.label)
		if it.note != "" {
			l += " " + st.dim.Render(it.note)
		}
		out = append(out, l)
	}
	return out
}

// helpLines lays the sections out side by side, k9s style, and stacks a
// section under the previous column when the next one would not fit.
func (m *Model) helpLines(inner int) []string {
	const gap = 5
	var cols [][]string
	var widths []int
	used := 0
	for _, s := range m.helpSections() {
		b := m.renderSection(s)
		bw := blockWidth(b)
		if len(cols) == 0 || used+gap+bw <= inner-1 {
			if len(cols) > 0 {
				used += gap
			}
			cols, widths = append(cols, b), append(widths, bw)
			used += bw
			continue
		}
		last := len(cols) - 1
		cols[last] = append(append(cols[last], ""), b...)
		if bw > widths[last] {
			used += bw - widths[last]
			widths[last] = bw
		}
	}
	rows := 0
	for _, c := range cols {
		rows = max(rows, len(c))
	}
	out := make([]string, rows)
	for r := range out {
		l := " "
		for i, c := range cols {
			if i > 0 {
				l += strings.Repeat(" ", gap)
			}
			cellTxt := ""
			if r < len(c) {
				cellTxt = c[r]
			}
			l += padRight(cellTxt, widths[i])
		}
		out[r] = l
	}
	return out
}
