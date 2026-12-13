package tui

import (
	"strings"

	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
)

// field is either a text input or a choice toggle.
type field struct {
	label   string
	input   textinput.Model
	choices []string // non-empty => toggle field
	idx     int
}

func textField(label, value, placeholder string) field {
	ti := textinput.New()
	ti.Prompt = ""
	ti.SetValue(value)
	ti.Placeholder = placeholder
	ti.CharLimit = 253
	ti.Width = 40
	return field{label: label, input: ti}
}

func choiceField(label string, choices []string, idx int) field {
	return field{label: label, choices: choices, idx: idx}
}

func (f field) value() string {
	if len(f.choices) > 0 {
		return f.choices[f.idx]
	}
	return strings.TrimSpace(f.input.Value())
}

// form is a small vertical form. Update returns submit/cancel flags.
type form struct {
	fields []field
	focus  int
}

func newForm(fs ...field) *form {
	f := &form{fields: fs}
	f.setFocus(0)
	return f
}

func (f *form) setFocus(i int) {
	f.focus = (i + len(f.fields)) % len(f.fields)
	for j := range f.fields {
		if len(f.fields[j].choices) == 0 {
			if j == f.focus {
				f.fields[j].input.Focus()
			} else {
				f.fields[j].input.Blur()
			}
		}
	}
}

func (f *form) get(label string) string {
	for _, x := range f.fields {
		if x.label == label {
			return x.value()
		}
	}
	return ""
}

func (f *form) set(label, v string) {
	for i := range f.fields {
		if f.fields[i].label == label {
			f.fields[i].input.SetValue(v)
		}
	}
}

// Update handles a message; submit is true on ctrl+s or enter on the last field.
func (f *form) Update(msg tea.Msg) (submit, cancel bool, cmd tea.Cmd) {
	if k, ok := msg.(tea.KeyMsg); ok {
		cur := &f.fields[f.focus]
		switch k.String() {
		case "esc":
			return false, true, nil
		case "ctrl+s":
			return true, false, nil
		case "tab", "down":
			f.setFocus(f.focus + 1)
			return false, false, nil
		case "shift+tab", "up":
			f.setFocus(f.focus - 1)
			return false, false, nil
		case "enter":
			if f.focus == len(f.fields)-1 {
				return true, false, nil
			}
			f.setFocus(f.focus + 1)
			return false, false, nil
		}
		if len(cur.choices) > 0 {
			switch k.String() {
			case " ", "right", "l":
				cur.idx = (cur.idx + 1) % len(cur.choices)
			case "left", "h":
				cur.idx = (cur.idx + len(cur.choices) - 1) % len(cur.choices)
			case "y":
				for i, c := range cur.choices {
					if c == "yes" {
						cur.idx = i
					}
				}
			case "n":
				for i, c := range cur.choices {
					if c == "no" {
						cur.idx = i
					}
				}
			}
			return false, false, nil
		}
	}
	cur := &f.fields[f.focus]
	if len(cur.choices) == 0 {
		cur.input, cmd = cur.input.Update(msg)
	}
	return false, false, cmd
}

func (f *form) View(st styles) string {
	var b strings.Builder
	for i, x := range f.fields {
		mark := "  "
		if i == f.focus {
			mark = st.bold.Render("> ")
		}
		b.WriteString(mark + padRight(x.label, 12) + " ")
		if len(x.choices) > 0 {
			parts := make([]string, len(x.choices))
			for j, c := range x.choices {
				if j == x.idx {
					parts[j] = st.bold.Render("[" + c + "]")
				} else {
					parts[j] = st.dim.Render(" " + c + " ")
				}
			}
			b.WriteString(strings.Join(parts, " "))
		} else {
			b.WriteString(x.input.View())
		}
		b.WriteString("\n")
	}
	return b.String()
}

func padRight(s string, n int) string {
	for len(s) < n {
		s += " "
	}
	return s
}

func textBlink() tea.Cmd { return textinput.Blink }
