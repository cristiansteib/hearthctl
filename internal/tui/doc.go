package tui

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"gopkg.in/yaml.v3"

	"github.com/cristiansteib/hearthctl/internal/resources"
)

// doc is the scrollable describe or YAML view of one object.
type doc struct {
	view   view
	name   string
	obj    resources.Object
	events []resources.Object
	err    error
	loaded bool
	lines  []string // rendered for the last width
	off    int
	seq    int
}

func (d *doc) scroll(n, rows int) {
	d.off = max(0, min(d.off+n, len(d.lines)-rows))
}

type docMsg struct {
	seq    int
	view   view
	name   string
	obj    resources.Object
	events []resources.Object
	err    error
}

func (m *Model) openDoc(v view, name string) tea.Cmd {
	if c := m.cur(); c == vDescribe || c == vYAML {
		m.stack[len(m.stack)-1] = v
	} else {
		m.push(v)
	}
	if m.doc.name != name || m.doc.view != v {
		m.doc = doc{view: v, name: name, seq: m.doc.seq}
	}
	return m.docCmd(v, name)
}

func (m *Model) docCmd(v view, name string) tea.Cmd {
	m.doc.seq++
	seq, s, k := m.doc.seq, m.o.Store, m.kind
	ctx := m.ctx
	return func() tea.Msg {
		c, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		o, err := s.Get(c, k.Name, name)
		msg := docMsg{seq: seq, view: v, name: name, obj: o, err: err}
		if err != nil || v != vDescribe || k.Name == resources.KindEvent {
			return msg
		}
		owner := o.Metadata.Owner
		if k.Name == resources.KindController {
			owner = name
		}
		if _, ok := s.Kind(resources.KindEvent); ok && owner != "" {
			evs, err := s.List(c, resources.KindEvent)
			if err == nil {
				for _, e := range evs {
					if e.Metadata.Owner == owner {
						msg.events = append(msg.events, e)
					}
				}
				sort.SliceStable(msg.events, func(i, j int) bool {
					a, b := msg.events[i].Metadata.Created, msg.events[j].Metadata.Created
					return a != nil && (b == nil || a.After(*b))
				})
				if len(msg.events) > 10 {
					msg.events = msg.events[:10]
				}
			}
		}
		return msg
	}
}

func (m *Model) onDoc(msg docMsg) tea.Cmd {
	if msg.seq != m.doc.seq || msg.name != m.doc.name {
		return nil
	}
	m.doc.view, m.doc.loaded = msg.view, true
	m.doc.obj, m.doc.events, m.doc.err = msg.obj, msg.events, msg.err
	return nil
}

// docLines renders the current doc for an inner width.
func (m *Model) docLines(inner int) []string {
	st := m.st
	d := &m.doc
	switch {
	case !d.loaded:
		return []string{st.dim.Render(" Loading…")}
	case d.err != nil:
		return []string{st.bad.Render(" " + truncate(errText(d.err), inner-2))}
	}
	if d.view == vYAML {
		return yamlLines(st, d.obj, inner)
	}
	return m.describeLines(inner)
}

func (m *Model) describeLines(inner int) []string {
	st := m.st
	o := m.doc.obj
	var out []string
	kv := func(k, v string) {
		out = append(out, " "+st.smoke.Render(padRight(k+":", 10))+" "+st.text.Render(truncate(v, inner-13)))
	}
	section := func(t string) {
		out = append(out, "", " "+st.title.Render(t))
	}
	kv("Name", o.Metadata.Name)
	kv("Kind", o.Kind)
	if o.Metadata.Owner != "" {
		kv("Owner", o.Metadata.Owner)
	}
	if c := o.Metadata.Created; c != nil {
		kv("Created", c.Local().Format("2006-01-02 15:04:05")+" ("+dur(m.now().Sub(*c))+" ago)")
	}
	if len(o.Metadata.Labels) > 0 {
		var ls []string
		for k, v := range o.Metadata.Labels {
			ls = append(ls, k+"="+v)
		}
		sort.Strings(ls)
		kv("Labels", strings.Join(ls, ", "))
	}
	section("Spec")
	if o.Spec == nil {
		out = append(out, "   "+st.dim.Render("None"))
	} else if b, err := yaml.Marshal(o.Spec); err == nil {
		out = append(out, indentYAML(st, string(b), inner)...)
	}
	section("Status")
	out = append(out, m.statusLines(o.Status, inner)...)
	if m.kind.Name != resources.KindEvent {
		section("Events")
		out = append(out, m.eventLines(inner)...)
	}
	return out
}

func indentYAML(st styles, s string, inner int) []string {
	var out []string
	for _, l := range strings.Split(strings.TrimRight(s, "\n"), "\n") {
		out = append(out, "   "+highlightYAML(st, truncate(l, inner-4)))
	}
	return out
}

func (m *Model) statusLines(status any, inner int) []string {
	st := m.st
	if status == nil {
		if m.haveHealth && !m.daemonUp {
			return []string{"   " + st.dim.Render("Not available while the daemon is down. Start it: sudo systemctl start hearthctl")}
		}
		return []string{"   " + st.dim.Render("None")}
	}
	var mp map[string]any
	if b, err := json.Marshal(status); err == nil {
		_ = json.Unmarshal(b, &mp)
	}
	var out []string
	if conds, ok := mp["conditions"].([]any); ok {
		delete(mp, "conditions")
		out = append(out, "   "+st.smoke.Render("Conditions"))
		out = append(out, m.conditionLines(conds, inner-4)...)
	}
	if mp == nil {
		mp = map[string]any{"value": status}
	}
	if len(mp) > 0 {
		if b, err := yaml.Marshal(mp); err == nil {
			out = append(out, indentYAML(st, string(b), inner)...)
		}
	}
	return out
}

func (m *Model) conditionLines(conds []any, w int) []string {
	cols := []resources.Column{{Name: "Type"}, {Name: "Status"}, {Name: "Reason", Priority: 1}, {Name: "Message", Priority: 2, MinWidth: 12}, {Name: "Age", Priority: 1}}
	var rows []row
	for _, c := range conds {
		mp, _ := c.(map[string]any)
		get := func(k string) string {
			if s, ok := mp[k].(string); ok && s != "" {
				return s
			}
			return "-"
		}
		age := "-"
		if t, err := time.Parse(time.RFC3339Nano, get("lastTransitionTime")); err == nil && !t.IsZero() {
			age = dur(m.now().Sub(t))
		}
		h := ""
		switch get("status") {
		case "True":
			h = "ok"
		case "False":
			h = "bad"
		case "Unknown":
			h = "warn"
		}
		rows = append(rows, row{
			cells:  []string{get("type"), get("status"), get("reason"), get("message"), age},
			health: []string{"", h, "", "", ""}, worst: h,
		})
	}
	if len(rows) == 0 {
		return []string{"     " + m.st.dim.Render("None")}
	}
	return indentLines(renderTable(m.st, cols, rows, fitColumns(cols, rows, w-1), -1, 0, len(rows), w), "  ")
}

func (m *Model) eventLines(inner int) []string {
	if len(m.doc.events) == 0 {
		return []string{"   " + m.st.dim.Render("No recent events")}
	}
	k, ok := m.o.Store.Kind(resources.KindEvent)
	if !ok {
		return nil
	}
	rows := buildRows(k.Columns, m.doc.events)
	w := inner - 3
	return indentLines(renderTable(m.st, k.Columns, rows, fitColumns(k.Columns, rows, w-1), -1, 0, len(rows), w), "  ")
}

func indentLines(ls []string, p string) []string {
	for i := range ls {
		ls[i] = p + ls[i]
	}
	return ls
}

var yamlKey = regexp.MustCompile(`^(\s*)(- )?([^\s:#][^:#]*?):(\s|$)`)

// highlightYAML colours one YAML line: keys smoke, comments dim, values text.
func highlightYAML(st styles, l string) string {
	t := strings.TrimLeft(l, " ")
	if strings.HasPrefix(t, "#") {
		return st.dim.Render(l)
	}
	if loc := yamlKey.FindStringSubmatchIndex(l); loc != nil {
		ind, dash := l[loc[2]:loc[3]], ""
		if loc[4] >= 0 {
			dash = l[loc[4]:loc[5]]
		}
		key := l[loc[6]:loc[7]]
		rest := l[loc[7]:]
		return ind + st.dim.Render(dash) + st.smoke.Render(key) + st.text.Render(rest)
	}
	if strings.HasPrefix(t, "- ") {
		i := len(l) - len(t)
		return l[:i] + st.dim.Render("- ") + st.text.Render(t[2:])
	}
	return st.text.Render(l)
}

// yamlLines renders the full object as numbered, highlighted YAML.
func yamlLines(st styles, o resources.Object, inner int) []string {
	b, err := marshalObject(o)
	if err != nil {
		return []string{st.bad.Render(" " + errText(err))}
	}
	src := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	nw := len(fmt.Sprint(len(src)))
	var out []string
	for i, l := range src {
		num := st.dim.Render(padLeft(fmt.Sprint(i+1), nw+1) + " ")
		out = append(out, num+highlightYAML(st, truncate(l, inner-nw-3)))
	}
	return out
}
