package config

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"

	"gopkg.in/yaml.v3"
)

// Doc is the config file as a yaml.Node tree. Editing it (instead of
// decoding to Config and re-encoding) keeps the comments, key order and
// formatting that `config init` wrote.
type Doc struct {
	doc *yaml.Node // DocumentNode whose single child is the root mapping
}

// Update applies fn to the config file at path as a node tree and saves it
// atomically with the same ownership and mode rules as Save. A missing or
// empty file starts from Default(). The edited document must still decode
// (unknown fields rejected) and pass Config.Validate, otherwise nothing is
// written. When fn leaves the document unchanged, an existing file is not
// rewritten. Callers needing extra validation (controller specs) run it
// inside fn via Doc.Config.
func Update(path string, fn func(*Doc) error) error {
	_, err := UpdateChanged(path, fn)
	return err
}

// UpdateChanged is Update that also reports whether the file was written. The
// read, edit, validate and rename run under an exclusive flock on
// "<path>.lock", so concurrent updates (also from other processes) all land.
func UpdateChanged(path string, fn func(*Doc) error) (changed bool, err error) {
	unlock, err := lockConfig(path)
	if err != nil {
		return false, err
	}
	defer unlock()
	data, err := os.ReadFile(path)
	missing := errors.Is(err, fs.ErrNotExist)
	if err != nil && !missing {
		return false, fmt.Errorf("read config: %w", err)
	}
	d, err := newDoc(path, data, missing)
	if err != nil {
		return false, err
	}
	before, err := d.Bytes()
	if err != nil {
		return false, err
	}
	if err := fn(d); err != nil {
		return false, err
	}
	after, err := d.Bytes()
	if err != nil {
		return false, err
	}
	if _, err := parse(path, after); err != nil {
		return false, err
	}
	if !missing && bytes.Equal(before, after) {
		return false, nil
	}
	if err := saveBytes(path, after); err != nil {
		return false, err
	}
	return true, nil
}

func newDoc(path string, data []byte, missing bool) (*Doc, error) {
	var n yaml.Node
	if !missing {
		if err := yaml.Unmarshal(data, &n); err != nil {
			return nil, fmt.Errorf("parse %s: %w", path, err)
		}
	}
	if n.Kind == 0 { // missing or empty file
		if err := n.Encode(Default()); err != nil {
			return nil, err
		}
		// Encode yields the mapping itself; wrap it like Unmarshal would.
		n = yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{{Kind: yaml.MappingNode, Tag: "!!map", Content: n.Content}}}
	}
	d := &Doc{doc: &n}
	if r := d.root(); r == nil {
		return nil, fmt.Errorf("parse %s: top level must be a mapping", path)
	}
	return d, nil
}

func (d *Doc) root() *yaml.Node {
	if d.doc.Kind == yaml.DocumentNode && len(d.doc.Content) == 1 && d.doc.Content[0].Kind == yaml.MappingNode {
		return d.doc.Content[0]
	}
	return nil
}

// Bytes renders the document with 2-space indentation.
func (d *Doc) Bytes() ([]byte, error) {
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(d.doc); err != nil {
		return nil, fmt.Errorf("encode config: %w", err)
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// Config decodes (strictly) and validates the document in its current state.
func (d *Doc) Config() (*Config, error) {
	b, err := d.Bytes()
	if err != nil {
		return nil, err
	}
	return parse("config", b)
}

// SetControllerEnabled sets controllers.<name>.enabled, creating the entry.
func (d *Doc) SetControllerEnabled(name string, enabled bool) error {
	c, err := d.controller(name)
	if err != nil {
		return err
	}
	MapSet(c, "enabled", boolNode(enabled))
	return nil
}

// SetControllerDryRun sets controllers.<name>.dryRun. Setting false when the
// key is absent leaves the file untouched (the field is omitted when false).
func (d *Doc) SetControllerDryRun(name string, dry bool) error {
	c, err := d.controller(name)
	if err != nil {
		return err
	}
	if !dry && MapGet(c, "dryRun") == nil {
		return nil
	}
	if MapGet(c, "dryRun") == nil {
		// Keep the conventional order: enabled, dryRun, spec.
		if i := mapIndex(c, "enabled"); i >= 0 {
			c.Content = append(c.Content[:i+2], append([]*yaml.Node{strNode("dryRun"), boolNode(dry)}, c.Content[i+2:]...)...)
			return nil
		}
	}
	MapSet(c, "dryRun", boolNode(dry))
	return nil
}

// ControllerSpec returns controllers.<name>.spec as a mutable mapping node,
// creating the controller entry and the spec map when missing (a null or
// empty `{}` spec becomes a block mapping).
func (d *Doc) ControllerSpec(name string) (*yaml.Node, error) {
	c, err := d.controller(name)
	if err != nil {
		return nil, err
	}
	return EnsureMap(c, "spec")
}

// SeedSpec is ControllerSpec, but a spec without any keys is first filled
// from defaults (encoded as YAML), e.g. SeedSpec("ddns", ddns.DefaultSpec()).
func (d *Doc) SeedSpec(name string, defaults any) (*yaml.Node, error) {
	m, err := d.ControllerSpec(name)
	if err != nil {
		return nil, err
	}
	if len(m.Content) == 0 {
		var n yaml.Node
		if err := n.Encode(defaults); err != nil {
			return nil, fmt.Errorf("spec: %w", err)
		}
		if n.Kind != yaml.MappingNode {
			return nil, fmt.Errorf("spec defaults for %s are not a mapping", name)
		}
		m.Content = n.Content
	}
	return m, nil
}

// SetPath sets the value at path (mapping keys from the root), creating
// intermediate mappings. value may be a *yaml.Node or anything yaml can
// encode. An existing value's comments are kept.
func (d *Doc) SetPath(value any, path ...string) error {
	if len(path) == 0 {
		return errors.New("empty path")
	}
	m := d.root()
	for _, k := range path[:len(path)-1] {
		var err error
		if m, err = EnsureMap(m, k); err != nil {
			return err
		}
	}
	n, ok := value.(*yaml.Node)
	if !ok {
		n = &yaml.Node{}
		if err := n.Encode(value); err != nil {
			return err
		}
	}
	MapSet(m, path[len(path)-1], n)
	return nil
}

// GetPath returns the node at path, or nil.
func (d *Doc) GetPath(path ...string) *yaml.Node {
	n := d.root()
	for _, k := range path {
		if n == nil || n.Kind != yaml.MappingNode {
			return nil
		}
		n = MapGet(n, k)
	}
	return n
}

func (d *Doc) controller(name string) (*yaml.Node, error) {
	if !controllerName.MatchString(name) {
		return nil, fmt.Errorf("invalid controller name %q", name)
	}
	cs, err := EnsureMap(d.root(), "controllers")
	if err != nil {
		return nil, err
	}
	if MapGet(cs, name) == nil {
		MapSet(cs, name, &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map", Content: []*yaml.Node{
			strNode("enabled"), boolNode(false),
		}})
	}
	return EnsureMap(cs, name)
}

func mapIndex(m *yaml.Node, key string) int {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return i
		}
	}
	return -1
}

// MapGet returns the value for key in mapping m, or nil.
func MapGet(m *yaml.Node, key string) *yaml.Node {
	if m == nil {
		return nil
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}

// MapSet sets key to val in mapping m (appending when absent). Replacing a
// value keeps the old value's and key's comments.
func MapSet(m *yaml.Node, key string, val *yaml.Node) {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value != key {
			continue
		}
		old := m.Content[i+1]
		if val.HeadComment == "" {
			val.HeadComment = old.HeadComment
		}
		if val.LineComment == "" {
			val.LineComment = old.LineComment
		}
		if val.FootComment == "" {
			val.FootComment = old.FootComment
		}
		m.Content[i+1] = val
		return
	}
	m.Content = append(m.Content, strNode(key), val)
}

// EnsureMap returns the mapping under key in m, creating it when missing, or
// converting a null / empty flow value. Any other kind is an error.
func EnsureMap(m *yaml.Node, key string) (*yaml.Node, error) {
	if m == nil || m.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("cannot set %q: parent is not a mapping", key)
	}
	v := MapGet(m, key)
	switch {
	case v == nil:
		v = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		MapSet(m, key, v)
	case v.Kind == yaml.MappingNode:
		if len(v.Content) == 0 {
			v.Style = 0 // `{}` -> block, so added keys are not rendered inline
		}
	case v.Kind == yaml.ScalarNode && v.Tag == "!!null":
		MapSet(m, key, &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"})
		v = MapGet(m, key)
	default:
		return nil, fmt.Errorf("%q is not a mapping", key)
	}
	return v, nil
}

func strNode(s string) *yaml.Node { return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: s} }

func boolNode(b bool) *yaml.Node {
	v := "false"
	if b {
		v = "true"
	}
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!bool", Value: v}
}

// WriteValidated replaces the config file at path with data (validated like
// Load: strict decode + Validate) through the shared save path: under the
// config lock, atomically, keeping an existing file's mode and group (new
// files get 0660).
func WriteValidated(path string, data []byte) error {
	unlock, err := lockConfig(path)
	if err != nil {
		return err
	}
	defer unlock()
	if _, err := parse(path, data); err != nil {
		return err
	}
	return saveBytes(path, data)
}
