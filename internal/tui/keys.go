package tui

import (
	"fmt"
	"strings"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/cristiansteib/hearthctl/internal/resources"
)

func (m *Model) key(k tea.KeyMsg) tea.Cmd {
	s := k.String()
	if s == "ctrl+c" {
		return tea.Quit
	}
	switch m.mode {
	case mCommand, mFilter:
		return m.promptKey(k)
	case mConfirm:
		return m.confirmKey(s)
	}
	if m.cur() == vAuth && m.auth != nil {
		if m.auth.capturing() || s != "esc" && s != "q" {
			return m.auth.update(k)
		}
		m.auth = nil
		m.back()
		return m.refresh()
	}
	switch s {
	case ":":
		m.mode, m.input = mCommand, ""
		return nil
	case "?":
		if m.cur() == vHelp {
			m.back()
		} else {
			m.push(vHelp)
		}
		return nil
	case "ctrl+r":
		return tea.Batch(m.refresh(), m.setFlash("Refreshed", ""))
	}
	switch m.cur() {
	case vTable:
		return m.tableKey(s)
	case vDescribe, vYAML:
		return m.docKey(s)
	case vHelp:
		switch s {
		case "esc", "q":
			m.back()
		}
	}
	return nil
}

func (m *Model) push(v view) { m.stack = append(m.stack, v) }

func (m *Model) back() {
	if len(m.stack) > 1 {
		m.stack = m.stack[:len(m.stack)-1]
	}
}

func (m *Model) tableKey(s string) tea.Cmd {
	if len(s) == 1 && s[0] >= '1' && s[0] <= '9' {
		if ks := m.o.Store.Kinds(); int(s[0]-'1') < len(ks) {
			return m.switchKind(ks[s[0]-'1'])
		}
		return nil
	}
	page := max(1, m.tableRows()-1)
	switch s {
	case "j", "down":
		m.move(1)
	case "k", "up":
		m.move(-1)
	case "pgdown", "ctrl+f":
		m.move(page)
	case "pgup", "ctrl+b":
		m.move(-page)
	case "g", "home":
		m.move(-len(m.rows))
	case "G", "end":
		m.move(len(m.rows))
	case "/":
		m.mode, m.input = mFilter, m.filter
	case "esc":
		if m.filter != "" {
			m.filter = ""
			m.reselect()
		}
	case "q":
		return tea.Quit
	case "enter", "d":
		if name, ok := m.selected(); ok {
			return m.openDoc(vDescribe, name)
		}
	case "y":
		if name, ok := m.selected(); ok {
			return m.openDoc(vYAML, name)
		}
	case "e":
		return m.editSelected()
	case "a":
		return m.add()
	case "ctrl+d":
		return m.askDelete()
	case "r":
		return m.reconcile()
	case "t":
		return m.toggle()
	}
	return nil
}

func (m *Model) docKey(s string) tea.Cmd {
	page := max(1, m.docRows()-1)
	m.doc.lines = m.docLines(m.w - 2)
	switch s {
	case "j", "down":
		m.doc.scroll(1, m.docRows())
	case "k", "up":
		m.doc.scroll(-1, m.docRows())
	case "pgdown", "ctrl+f", " ":
		m.doc.scroll(page, m.docRows())
	case "pgup", "ctrl+b":
		m.doc.scroll(-page, m.docRows())
	case "g", "home":
		m.doc.off = 0
	case "G", "end":
		m.doc.scroll(len(m.doc.lines), m.docRows())
	case "esc", "q":
		m.back()
		return m.listCmd()
	case "y":
		if m.cur() == vDescribe {
			return m.openDoc(vYAML, m.doc.name)
		}
	case "d":
		if m.cur() == vYAML {
			return m.openDoc(vDescribe, m.doc.name)
		}
	case "e":
		return m.edit(m.doc.name)
	case "r":
		return m.reconcile()
	case "t":
		return m.toggle()
	}
	return nil
}

func (m *Model) promptKey(k tea.KeyMsg) tea.Cmd {
	s := k.String()
	switch s {
	case "esc":
		if m.mode == mFilter {
			m.filter = ""
			m.reselect()
		}
		m.mode = mNone
		return nil
	case "enter":
		mode, in := m.mode, strings.TrimSpace(m.input)
		m.mode = mNone
		if mode == mFilter {
			return nil
		}
		return m.runCommand(in)
	case "tab":
		if m.mode == mCommand {
			if sug := m.suggest(m.input); sug != "" {
				m.input = sug
			}
		}
		return nil
	case "backspace", "ctrl+h":
		if r := []rune(m.input); len(r) > 0 {
			m.input = string(r[:len(r)-1])
		} else {
			m.mode = mNone
		}
	case "ctrl+u":
		m.input = ""
	case "ctrl+w":
		t := strings.TrimRight(m.input, " ")
		if i := strings.LastIndex(t, " "); i >= 0 {
			m.input = t[:i+1]
		} else {
			m.input = ""
		}
	default:
		if k.Type == tea.KeyRunes || k.Type == tea.KeySpace {
			m.input += string(k.Runes)
		}
	}
	if m.mode == mFilter {
		m.filter = m.input
		m.sel = 0
		m.reselect()
	}
	return nil
}

// candidates are everything `:` accepts, in suggestion order.
func (m *Model) candidates() []string {
	var out []string
	seen := map[string]bool{}
	add := func(s string) {
		s = strings.ToLower(s)
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	for _, k := range m.o.Store.Kinds() {
		add(k.Plural)
		add(k.Name)
		for _, sn := range k.ShortNames {
			add(sn)
		}
	}
	add("quit")
	add("q")
	return out
}

// suggest returns the first candidate that extends in, or "".
func (m *Model) suggest(in string) string {
	in = strings.ToLower(strings.TrimSpace(in))
	if in == "" {
		return ""
	}
	for _, c := range m.candidates() {
		if strings.HasPrefix(c, in) && c != in {
			return c
		}
	}
	return ""
}

func (m *Model) runCommand(in string) tea.Cmd {
	switch strings.ToLower(in) {
	case "":
		return nil
	case "q", "quit", "q!", "exit":
		return tea.Quit
	case "help":
		m.push(vHelp)
		return nil
	}
	k, ok := m.o.Store.Kind(in)
	if !ok {
		var names []string
		for _, k := range m.o.Store.Kinds() {
			n := strings.ToLower(k.Plural)
			if len(k.ShortNames) > 0 {
				n = k.ShortNames[0]
			}
			names = append(names, ":"+n)
		}
		return m.setFlash(fmt.Sprintf("Unknown resource %q. Try %s", in, strings.Join(names, ", ")), "bad")
	}
	return m.switchKind(k)
}

func (m *Model) confirmKey(s string) tea.Cmd {
	m.mode = mNone
	if s != "y" && s != "Y" {
		return m.setFlash("Delete cancelled", "")
	}
	o := m.confirm
	return tea.Batch(m.startBusy(), m.deleteCmd(o.Kind, o.Metadata.Name))
}

func (m *Model) askDelete() tea.Cmd {
	if !m.kind.Deletable {
		return m.setFlash(fmt.Sprintf("%s can't be deleted here", plural(m.kind)), "warn")
	}
	name, ok := m.selected()
	if !ok {
		return nil
	}
	m.confirm = resources.Object{Kind: m.kind.Name, Metadata: resources.Metadata{Name: name}}
	m.mode = mConfirm
	return nil
}
