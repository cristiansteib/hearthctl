package tui

import (
	"context"
	"errors"
	"fmt"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"gopkg.in/yaml.v3"

	"github.com/cristiansteib/hearthctl/internal/api"
	"github.com/cristiansteib/hearthctl/internal/resources"
	"github.com/cristiansteib/hearthctl/internal/runtime"
)

// specNode returns the mapping node of an object's spec (nil if none).
func specNode(o resources.Object) *yaml.Node {
	n := o.Spec
	if n != nil && n.Kind == yaml.DocumentNode && len(n.Content) > 0 {
		n = n.Content[0]
	}
	if n == nil || n.Kind != yaml.MappingNode {
		return nil
	}
	return n
}

// specBool reads a top-level boolean field of the spec.
func specBool(o resources.Object, key string) (bool, bool) {
	n := specNode(o)
	if n == nil {
		return false, false
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Value == key {
			var b bool
			if err := n.Content[i+1].Decode(&b); err != nil {
				return false, false
			}
			return b, true
		}
	}
	return false, false
}

// setSpecBool sets a top-level boolean field of the spec, adding it if absent.
func setSpecBool(o *resources.Object, key string, v bool) {
	n := specNode(*o)
	if n == nil {
		n = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		o.Spec = n
	}
	val := &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!bool", Value: fmt.Sprint(v)}
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Value == key {
			n.Content[i+1] = val
			return
		}
	}
	n.Content = append(n.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key}, val)
}

func (m *Model) opCtx(d time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(m.ctx, d)
}

// resultText turns an ApplyResult into a flash message.
func resultText(r resources.ApplyResult) string {
	verb := map[string]string{"created": "Created", "configured": "Updated", "deleted": "Deleted", "unchanged": "No changes to"}[r.Action]
	if verb == "" {
		verb = upperFirst(r.Action)
	}
	t := verb + " " + r.Name
	if r.Message != "" {
		t += ". " + upperFirst(r.Message)
	}
	return t
}

func (m *Model) deleteCmd(kind, name string) tea.Cmd {
	s := m.o.Store
	ctx, cancel := m.opCtx(30 * time.Second)
	return func() tea.Msg {
		defer cancel()
		r, err := s.Delete(ctx, kind, name, false)
		if err != nil {
			return actionMsg{err: err}
		}
		return actionMsg{text: resultText(r)}
	}
}

// owner is the controller that acts on the selected object.
func (m *Model) owner() (string, bool) {
	name, ok := m.target()
	if !ok {
		return "", false
	}
	if m.kind.Name == resources.KindController {
		return name, true
	}
	for _, r := range m.rows {
		if r.name == name {
			return r.owner, r.owner != ""
		}
	}
	return "", false
}

// target is the object the current view is about.
func (m *Model) target() (string, bool) {
	if v := m.cur(); v == vDescribe || v == vYAML {
		return m.doc.name, m.doc.name != ""
	}
	return m.selected()
}

func (m *Model) reconcile() tea.Cmd {
	if m.o.Client == nil {
		return m.setFlash("Reconcile needs the daemon. Start it: sudo systemctl start hearthctl", "bad")
	}
	name, ok := m.owner()
	if !ok {
		return m.setFlash("Nothing to reconcile: this "+m.kind.Name+" has no owning controller", "warn")
	}
	c := m.o.Client
	ctx, cancel := m.opCtx(40 * time.Second)
	return tea.Batch(m.startBusy(), func() tea.Msg {
		defer cancel()
		st, err := c.Reconcile(ctx, name, api.ReconcileRequest{Wait: 30 * time.Second})
		if err != nil {
			return actionMsg{err: err}
		}
		switch st.Phase {
		case runtime.PhaseFailed:
			return actionMsg{err: fmt.Errorf("%s reconcile failed: %s", name, st.LastError)}
		case runtime.PhaseDegraded:
			return actionMsg{text: fmt.Sprintf("Reconciled %s: Degraded. Press d to see why", name), level: "warn"}
		}
		return actionMsg{text: fmt.Sprintf("Reconciled %s: %s", name, st.Phase)}
	})
}

// toggle flips spec.enabled of the selected Controller through the store.
func (m *Model) toggle() tea.Cmd {
	if m.kind.Name != resources.KindController {
		return m.setFlash("t toggles Controllers only. Switch with :ctl", "warn")
	}
	if m.kind.ReadOnly {
		return m.setFlash("Controllers are read-only here", "warn")
	}
	name, ok := m.target()
	if !ok {
		return nil
	}
	s := m.o.Store
	ctx, cancel := m.opCtx(30 * time.Second)
	return tea.Batch(m.startBusy(), func() tea.Msg {
		defer cancel()
		o, err := s.Get(ctx, resources.KindController, name)
		if err != nil {
			return actionMsg{err: err}
		}
		on, _ := specBool(o, "enabled")
		setSpecBool(&o, "enabled", !on)
		o.Status = nil
		if _, err := s.Apply(ctx, []resources.Object{o}, false); err != nil {
			return actionMsg{err: err}
		}
		if on {
			return actionMsg{text: "Disabled " + name}
		}
		return actionMsg{text: "Enabled " + name}
	})
}

func (m *Model) readOnlyMsg() tea.Cmd {
	return m.setFlash(plural(m.kind)+" are read-only. Press d to describe instead", "warn")
}

func (m *Model) editSelected() tea.Cmd {
	name, ok := m.selected()
	if !ok {
		return nil
	}
	return m.edit(name)
}

func (m *Model) edit(name string) tea.Cmd {
	if m.kind.ReadOnly {
		return m.readOnlyMsg()
	}
	s, k := m.o.Store, m.kind
	ctx, cancel := m.opCtx(10 * time.Second)
	return func() tea.Msg {
		defer cancel()
		o, err := s.Get(ctx, k.Name, name)
		if err != nil {
			return editReadyMsg{err: err}
		}
		o.Status = nil
		b, err := marshalObject(o)
		if err != nil {
			return editReadyMsg{err: err}
		}
		return newEditSession(k, name, string(b))
	}
}

func (m *Model) add() tea.Cmd {
	if m.kind.Name == resources.KindSecret {
		if m.o.Secrets == nil {
			return m.setFlash("Secrets can't be added here. Run: hearthctl auth cloudflare", "warn")
		}
		m.auth = newAuthView(m)
		m.push(vAuth)
		return m.auth.init()
	}
	if m.kind.ReadOnly {
		return m.readOnlyMsg()
	}
	if !m.kind.Creatable || m.kind.Template == nil {
		return m.setFlash(plural(m.kind)+" can't be added here", "warn")
	}
	k := m.kind
	return func() tea.Msg { return newEditSession(k, "", k.Template()) }
}

func marshalObject(o resources.Object) ([]byte, error) { return resources.ObjectYAML(o) }

var errNameChange = errors.New("the name can't be changed while editing; add a new object with a instead")
