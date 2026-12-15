package resources

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"

	"gopkg.in/yaml.v3"

	"github.com/cristiansteib/hearthctl/internal/config"
)

// NamedList is a Handler for a kind whose objects are the entries of a list
// in one controller's spec, controllers.<Controller>.spec.<Key>: each entry
// is the object's spec plus its name, e.g.
//
//	controllers:
//	  notifier:
//	    spec:
//	      receivers:
//	        - name: me
//	          telegram: {chatID: "123", botTokenSecretRef: telegram-bot-token}
//
// S is the object's spec type (yaml tags; unknown keys are refused).
// Applying an object rewrites its whole entry (comments inside it are lost).
type NamedList[S any] struct {
	Kind       string
	Controller string
	Key        string
	// Defaults seeds an empty controller spec (the controller's DefaultSpec).
	Defaults func() any
	// Check validates one object's spec (the controller's Configure checks
	// the whole spec again before anything is written).
	Check func(name string, s S) error
	// Status returns the object's status from the controller's details
	// (nil: no status).
	Status func(name string, details json.RawMessage) any
}

// nameRe: object names are DNS-label-like, so they are safe in file and
// object names (backups) and in messages.
var nameRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

func (h NamedList[S]) Owner() string { return h.Controller }

func (h NamedList[S]) OwnedSpecKeys() (string, []string) { return h.Controller, []string{h.Key} }

// entries returns the list node, creating it when create is set.
func (h NamedList[S]) entries(d *config.Doc, create bool) (*yaml.Node, error) {
	m, err := d.SeedSpec(h.Controller, h.Defaults())
	if err != nil {
		return nil, fmt.Errorf("%w: controllers.%s.spec: %v", ErrInvalid, h.Controller, err)
	}
	l := config.MapGet(m, h.Key)
	if l == nil || l.Kind != yaml.SequenceNode {
		if !create {
			return nil, nil
		}
		l = &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
		config.MapSet(m, h.Key, l)
	}
	l.Style = 0
	return l, nil
}

// entryName is the name of one list entry ("" when it has none).
func entryName(n *yaml.Node) string {
	if n.Kind != yaml.MappingNode {
		return ""
	}
	if v := config.MapGet(n, "name"); v != nil && v.Kind == yaml.ScalarNode {
		return v.Value
	}
	return ""
}

// specOf returns an entry without its name key.
func specOf(n *yaml.Node) *yaml.Node {
	out := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Value != "name" {
			out.Content = append(out.Content, n.Content[i], n.Content[i+1])
		}
	}
	return out
}

func (h NamedList[S]) List(ctx context.Context, env *Env) ([]Object, error) {
	var root yaml.Node
	cc := env.Config().Controller(h.Controller)
	out := []Object{}
	if cc.Spec.Kind == 0 {
		return out, nil
	}
	root = cc.Spec
	if root.Kind == yaml.DocumentNode && len(root.Content) == 1 {
		root = *root.Content[0]
	}
	l := config.MapGet(&root, h.Key)
	if l == nil || l.Kind != yaml.SequenceNode {
		return out, nil
	}
	var details json.RawMessage
	if h.Status != nil {
		if st, ok := env.ControllerStatus(ctx, h.Controller); ok {
			details = st.Details
		}
	}
	for _, n := range l.Content {
		name := entryName(n)
		if name == "" {
			continue
		}
		o := Object{
			APIVersion: APIVersion, Kind: h.Kind,
			Metadata: Metadata{Name: name, Owner: h.Controller}, Spec: specOf(n),
		}
		if h.Status != nil && len(details) > 0 {
			if st := h.Status(name, details); st != nil {
				o.Status = st
			}
		}
		out = append(out, o)
	}
	return out, nil
}

// parse validates an object's name and spec.
func (h NamedList[S]) parse(o Object) (string, *yaml.Node, error) {
	name := NormalizeName(o.Metadata.Name)
	if !nameRe.MatchString(name) {
		return "", nil, fmt.Errorf("%w: metadata.name %q: use lowercase letters, digits and '-' (up to 63)", ErrInvalid, o.Metadata.Name)
	}
	var s S
	if err := DecodeSpec(o, &s); err != nil {
		return "", nil, err
	}
	if h.Check != nil {
		if err := h.Check(name, s); err != nil {
			return "", nil, fmt.Errorf("%w: %s %s: %v", ErrInvalid, h.Kind, name, err)
		}
	}
	// Store the decoded spec (normalised, no unknown keys), name first.
	sn, err := SpecNode(s)
	if err != nil {
		return "", nil, err
	}
	entry := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	entry.Content = append(entry.Content,
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "name"},
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: name})
	entry.Content = append(entry.Content, sn.Content...)
	return name, entry, nil
}

func sameNode(a, b *yaml.Node) bool {
	x, err1 := yaml.Marshal(a)
	y, err2 := yaml.Marshal(b)
	return err1 == nil && err2 == nil && string(x) == string(y)
}

func (h NamedList[S]) Apply(_ context.Context, env *Env, d *config.Doc, o Object) (ApplyResult, error) {
	name, entry, err := h.parse(o)
	if err != nil {
		return ApplyResult{}, err
	}
	l, err := h.entries(d, true)
	if err != nil {
		return ApplyResult{}, err
	}
	for i, n := range l.Content {
		if entryName(n) != name {
			continue
		}
		if sameNode(n, entry) {
			return ApplyResult{Action: ActionUnchanged}, nil
		}
		entry.HeadComment = n.HeadComment
		l.Content[i] = entry
		env.Touch(h.Controller)
		return ApplyResult{Action: ActionConfigured}, nil
	}
	l.Content = append(l.Content, entry)
	env.Touch(h.Controller)
	return ApplyResult{Action: ActionCreated}, nil
}

func (h NamedList[S]) Delete(_ context.Context, env *Env, d *config.Doc, name string) (ApplyResult, error) {
	name = NormalizeName(name)
	l, err := h.entries(d, false)
	if err != nil {
		return ApplyResult{}, err
	}
	if l != nil {
		for i, n := range l.Content {
			if entryName(n) == name {
				l.Content = append(l.Content[:i], l.Content[i+1:]...)
				env.Touch(h.Controller)
				return ApplyResult{Name: name, Action: ActionDeleted}, nil
			}
		}
	}
	return ApplyResult{}, fmt.Errorf("%w: %s %q", ErrNotFound, h.Kind, name)
}

// DetailsEntry finds the entry named name in details[key], a JSON list of
// objects with a "name" field: the usual shape of a controller's per-object
// status.
func DetailsEntry(details json.RawMessage, key, name string) any {
	var d map[string]json.RawMessage
	if json.Unmarshal(details, &d) != nil {
		return nil
	}
	var list []map[string]any
	if json.Unmarshal(d[key], &list) != nil {
		return nil
	}
	for _, e := range list {
		if e["name"] == name {
			delete(e, "name")
			return e
		}
	}
	return nil
}
