package tui

import (
	"github.com/charmbracelet/lipgloss"

	"regexp"
	"strings"

	"github.com/cristiansteib/hearthctl/internal/resources"
)

const colGap = 2

// shortCell is the widest a column can be and still count as short: it is
// never cut, only dropped (fits "12.3Mi ↑45.6Mi").
const shortCell = 14

// row is one rendered object.
type row struct {
	name   string
	owner  string
	cells  []string
	health []string // per cell: ok|warn|bad|""
	worst  string   // worst health of the row
}

func healthRank(h string) int {
	switch h {
	case "bad":
		return 3
	case "warn":
		return 2
	case "ok":
		return 1
	}
	return 0
}

// buildRows evaluates the kind's columns for every object.
func buildRows(cols []resources.Column, objs []resources.Object) []row {
	rows := make([]row, len(objs))
	for i, o := range objs {
		r := row{name: o.Metadata.Name, owner: o.Metadata.Owner, cells: make([]string, len(cols)), health: make([]string, len(cols))}
		for j, c := range resources.Cells(cols, o) {
			r.cells[j] = c.Text
			if strings.TrimSpace(c.Text) == "" {
				r.cells[j] = "-"
			}
			r.health[j] = c.Health
			if healthRank(c.Health) > healthRank(r.worst) {
				r.worst = c.Health
			}
		}
		rows[i] = r
	}
	return rows
}

// filterRows keeps rows with a cell (or name) containing q, case-insensitively.
func filterRows(rows []row, q string) []row {
	q = strings.ToLower(strings.TrimSpace(q))
	if q == "" {
		return rows
	}
	var out []row
	for _, r := range rows {
		if strings.Contains(strings.ToLower(r.name), q) {
			out = append(out, r)
			continue
		}
		for _, c := range r.cells {
			if strings.Contains(strings.ToLower(c), q) {
				out = append(out, r)
				break
			}
		}
	}
	return out
}

// layout is the result of fitting columns into a width.
type layout struct {
	idx    []int  // visible column indexes, in order
	w      []int  // width per visible column
	right  []bool // right-aligned per visible column
	hidden int    // columns dropped to fit
}

func (l layout) total() int {
	t := 0
	for _, w := range l.w {
		t += w
	}
	if n := len(l.w); n > 1 {
		t += colGap * (n - 1)
	}
	return t
}

var numericCell = regexp.MustCompile(`^-?[0-9]+(\.[0-9]+)?[a-zA-Z%]{0,2}$`)

// numericColumn reports whether every non-empty cell is a number or an age.
func numericColumn(rows []row, j int) bool {
	seen := false
	for _, r := range rows {
		c := r.cells[j]
		if c == "-" {
			continue
		}
		if !numericCell.MatchString(c) {
			return false
		}
		seen = true
	}
	return seen
}

// fitColumns chooses the visible columns and their widths for avail cells.
// It drops the highest-priority-number columns first (priority 0 is kept),
// then shrinks the widest columns towards their minimum, then, as a last
// resort, drops trailing columns.
func fitColumns(cols []resources.Column, rows []row, avail int) layout {
	n := len(cols)
	natural, mins := make([]int, n), make([]int, n)
	for j, c := range cols {
		natural[j] = width(c.Name)
		for _, r := range rows {
			if w := width(r.cells[j]); w > natural[j] {
				natural[j] = w
			}
		}
		mins[j] = c.MinWidth
		if mins[j] < 3 {
			mins[j] = 3
		}
		if natural[j] < mins[j] {
			natural[j] = mins[j]
		}
	}
	vis := make([]bool, n)
	for j := range vis {
		vis[j] = true
	}
	sum := func(ws []int) int {
		t, k := 0, 0
		for j := range ws {
			if vis[j] {
				t += ws[j]
				k++
			}
		}
		if k > 1 {
			t += colGap * (k - 1)
		}
		return t
	}
	// Short values (statuses, numbers, ages, booleans) are unreadable when
	// cut, so such a column keeps its full width: it is dropped by priority
	// instead. Long ones (names, messages) shrink towards their minimum.
	for j := range mins {
		if natural[j] <= shortCell {
			mins[j] = natural[j]
		}
	}
	// A long column may give up a third of its natural width before
	// columns drop, but only once every column of a higher priority number
	// is hidden: a less important column never costs a more important one
	// its text.
	soft := func(j int) int {
		for k, c := range cols {
			if vis[k] && c.Priority > cols[j].Priority {
				return natural[j]
			}
		}
		return max(mins[j], (natural[j]*2+2)/3)
	}
	softSum := func() int {
		ws := make([]int, n)
		for j := range ws {
			ws[j] = soft(j)
		}
		return sum(ws)
	}
	hidden := 0
	// dropOne hides the visible column with the highest priority number
	// (the later one on a tie); priority 0 columns are never dropped.
	dropOne := func() bool {
		drop := -1
		for j, c := range cols {
			if vis[j] && c.Priority > 0 && (drop < 0 || c.Priority >= cols[drop].Priority) {
				drop = j
			}
		}
		if drop < 0 {
			return false
		}
		vis[drop] = false
		hidden++
		return true
	}
	for softSum() > avail && dropOne() {
	}
	for sum(mins) > avail && dropOne() {
	}
	w := append([]int(nil), natural...)
	for sum(w) > avail {
		wi := -1
		for j := range w {
			if vis[j] && w[j] > mins[j] && (wi < 0 || w[j]-mins[j] > w[wi]-mins[wi]) {
				wi = j
			}
		}
		if wi >= 0 {
			w[wi]--
			continue
		}
		// Only priority 0 columns are left at their minimum: drop trailing
		// ones, then cut what remains.
		last, count := -1, 0
		for j := range vis {
			if vis[j] {
				last = j
				count++
			}
		}
		if count <= 1 {
			break
		}
		vis[last] = false
		hidden++
	}
	var l layout
	l.hidden = hidden
	for j := range cols {
		if vis[j] {
			l.idx = append(l.idx, j)
			l.w = append(l.w, w[j])
			l.right = append(l.right, numericColumn(rows, j))
		}
	}
	return l
}

// cell formats one value into width w.
func cell(v string, w int, right bool) string {
	v = truncate(v, w)
	if right {
		return padLeft(v, w)
	}
	return padRight(v, w)
}

// renderTable renders the header row and the rows in [top, top+height).
// Every line is exactly inner cells wide; the first cell is the selection bar.
func renderTable(st styles, cols []resources.Column, rows []row, l layout, sel, top, height, inner int) []string {
	var hdr []string
	for k, j := range l.idx {
		hdr = append(hdr, cell(cols[j].Name, l.w[k], l.right[k]))
	}
	out := []string{st.dim.Render(clip(padRight(" "+strings.Join(hdr, strings.Repeat(" ", colGap)), inner), inner))}
	for i := top; i < len(rows) && i < top+height; i++ {
		r := rows[i]
		selected := i == sel
		rowSt := st.text
		if r.worst == "warn" || r.worst == "bad" {
			rowSt = st.health(r.worst)
		}
		if selected {
			rowSt = rowSt.Bold(true)
		}
		parts := make([]string, len(l.idx))
		for k, j := range l.idx {
			cs := rowSt
			if r.health[j] == "ok" && r.worst == "ok" {
				cs = st.ok
				if selected {
					cs = cs.Bold(true)
				}
			}
			parts[k] = cs.Render(cell(r.cells[j], l.w[k], l.right[k]))
		}
		bar := " "
		if selected {
			bar = st.bar.Render("▌")
		}
		line := bar + strings.Join(parts, strings.Repeat(" ", colGap))
		out = append(out, padRight(clip(line, inner), inner))
	}
	return out
}

// box draws a border around lines with a pre-styled title centered in the
// top edge. w and h are the outer size; lines are clipped and padded to fit.
func box(st styles, title string, lines []string, w, h int) []string {
	return frame(st.line, title, lines, w, h)
}

// frame is box with the border drawn in border.
func frame(border lipgloss.Style, title string, lines []string, w, h int) []string {
	inner := w - 2
	if inner < 1 || h < 2 {
		return nil
	}
	t := ""
	if title != "" {
		t = clip(" "+title+" ", inner)
	}
	fill := inner - width(t)
	left := fill / 2
	top := border.Render("┌"+strings.Repeat("─", left)) + t + border.Render(strings.Repeat("─", fill-left)+"┐")
	out := []string{top}
	side := border.Render("│")
	for i := 0; i < h-2; i++ {
		l := ""
		if i < len(lines) {
			l = lines[i]
		}
		out = append(out, side+padRight(clip(l, inner), inner)+side)
	}
	return append(out, border.Render("└"+strings.Repeat("─", inner)+"┘"))
}
