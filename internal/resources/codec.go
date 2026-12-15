package resources

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// List is the JSON/YAML wrapper `get <kind>` prints for several objects
// (`apply` accepts it too).
type List struct {
	APIVersion string   `yaml:"apiVersion" json:"apiVersion"`
	Kind       string   `yaml:"kind" json:"kind"` // "List"
	Items      []Object `yaml:"items" json:"items"`
}

// NewList wraps objs (never nil items).
func NewList(objs []Object) List {
	if objs == nil {
		objs = []Object{}
	}
	return List{APIVersion: APIVersion, Kind: "List", Items: objs}
}

var (
	objectFields   = []string{"apiVersion", "kind", "metadata", "spec", "status"}
	metadataFields = []string{"name", "owner", "created", "labels", "resourceVersion"}
)

// DecodeObjects reads one or more YAML (or JSON) documents separated by
// `---`. A document of kind List is expanded into its items. Unknown fields
// are rejected with ErrInvalid and their path; status is accepted and
// ignored. Empty documents are skipped.
func DecodeObjects(r io.Reader) ([]Object, error) {
	dec := yaml.NewDecoder(r)
	var out []Object
	for i := 1; ; i++ {
		var doc yaml.Node
		err := dec.Decode(&doc)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("%w: document %d: %v", ErrInvalid, i, err)
		}
		n := &doc
		if n.Kind == yaml.DocumentNode {
			if len(n.Content) == 0 {
				continue
			}
			n = n.Content[0]
		}
		if n.Kind == yaml.ScalarNode && n.Tag == "!!null" {
			continue
		}
		where := fmt.Sprintf("document %d", i)
		if n.Kind == yaml.MappingNode && scalarAt(n, "kind") == "List" {
			if err := CheckFields(n, where, "apiVersion", "kind", "items"); err != nil {
				return nil, err
			}
			items := mapGet(n, "items")
			if items != nil && items.Kind != yaml.SequenceNode {
				return nil, fmt.Errorf("%w: %s.items: must be a list", ErrInvalid, where)
			}
			if items != nil {
				for j, it := range items.Content {
					o, err := decodeObject(it, fmt.Sprintf("%s.items[%d]", where, j))
					if err != nil {
						return nil, err
					}
					out = append(out, o)
				}
			}
			continue
		}
		o, err := decodeObject(n, where)
		if err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, nil
}

func decodeObject(n *yaml.Node, where string) (Object, error) {
	var o Object
	if n.Kind != yaml.MappingNode {
		return o, fmt.Errorf("%w: %s: must be a mapping with apiVersion, kind, metadata and spec", ErrInvalid, where)
	}
	if err := CheckFields(n, where, objectFields...); err != nil {
		return o, err
	}
	o.APIVersion, o.Kind = scalarAt(n, "apiVersion"), scalarAt(n, "kind")
	if md := mapGet(n, "metadata"); md != nil {
		if err := CheckFields(md, where+".metadata", metadataFields...); err != nil {
			return o, err
		}
		if err := md.Decode(&o.Metadata); err != nil {
			return o, fmt.Errorf("%w: %s.metadata: %v", ErrInvalid, where, err)
		}
	}
	if s := mapGet(n, "spec"); s != nil && !(s.Kind == yaml.ScalarNode && s.Tag == "!!null") {
		o.Spec = s
	}
	return o, nil
}

// CheckFields fails with ErrInvalid naming path.<key> when mapping n has a
// key outside allowed. A non-mapping n is an error too.
func CheckFields(n *yaml.Node, path string, allowed ...string) error {
	if n == nil {
		return nil
	}
	if n.Kind != yaml.MappingNode {
		return fmt.Errorf("%w: %s: must be a mapping", ErrInvalid, path)
	}
	ok := map[string]bool{}
	for _, a := range allowed {
		ok[a] = true
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		if k := n.Content[i].Value; !ok[k] {
			return fmt.Errorf("%w: %s.%s: unknown field (allowed: %s)", ErrInvalid, path, k, strings.Join(allowed, ", "))
		}
	}
	return nil
}

// FieldsOf returns the yaml key names of struct v's exported fields.
func FieldsOf(v any) []string {
	t := reflect.TypeOf(v)
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	var out []string
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if !f.IsExported() {
			continue
		}
		name, _, _ := strings.Cut(f.Tag.Get("yaml"), ",")
		if name == "-" {
			continue
		}
		if name == "" {
			name = strings.ToLower(f.Name)
		}
		out = append(out, name)
	}
	return out
}

// DecodeSpec checks the spec's keys against v's yaml fields and decodes it
// into v. A nil spec leaves v unchanged.
func DecodeSpec(o Object, v any) error {
	if o.Spec == nil {
		return nil
	}
	if err := CheckFields(o.Spec, "spec", FieldsOf(v)...); err != nil {
		return err
	}
	if err := o.Spec.Decode(v); err != nil {
		return fmt.Errorf("%w: spec: %v", ErrInvalid, cleanYAMLErr(err))
	}
	return nil
}

func cleanYAMLErr(err error) string {
	s := strings.TrimPrefix(err.Error(), "yaml: unmarshal errors:\n")
	return strings.Join(strings.Fields(s), " ")
}

// SpecNode encodes v as a spec mapping node.
func SpecNode(v any) (*yaml.Node, error) {
	var n yaml.Node
	if err := n.Encode(v); err != nil {
		return nil, err
	}
	return &n, nil
}

// SpecValue returns the scalar at path in o's spec ("" when absent), for
// table columns.
func SpecValue(o Object, path ...string) string {
	n := o.Spec
	for _, k := range path {
		if n == nil || n.Kind != yaml.MappingNode {
			return ""
		}
		n = mapGet(n, k)
	}
	if n == nil || n.Kind != yaml.ScalarNode || n.Tag == "!!null" {
		return ""
	}
	return n.Value
}

// FillSpecJSON sets o.SpecJSON from o.Spec.
func FillSpecJSON(o *Object) {
	o.SpecJSON = nil
	if o.Spec == nil {
		return
	}
	var v any
	if err := o.Spec.Decode(&v); err == nil {
		o.SpecJSON = jsonable(v)
	}
}

// jsonable converts yaml's map[any]any leftovers (non-string keys) for JSON.
func jsonable(v any) any {
	switch t := v.(type) {
	case map[string]any:
		for k, x := range t {
			t[k] = jsonable(x)
		}
		return t
	case map[any]any:
		m := make(map[string]any, len(t))
		for k, x := range t {
			m[fmt.Sprint(k)] = jsonable(x)
		}
		return m
	case []any:
		for i, x := range t {
			t[i] = jsonable(x)
		}
	}
	return v
}

// EncodeYAML writes objs as YAML documents separated by `---`.
func EncodeYAML(w io.Writer, objs ...Object) error {
	enc := yaml.NewEncoder(w)
	enc.SetIndent(2)
	for _, o := range objs {
		o.SpecJSON = nil
		// A status may be a Go struct with only json tags: render it under
		// its JSON names (yaml would lowercase the field names).
		if o.Status != nil {
			if js, err := json.Marshal(o.Status); err == nil {
				var v any
				if json.Unmarshal(js, &v) == nil {
					o.Status = v
				}
			}
		}
		if err := enc.Encode(o); err != nil {
			return err
		}
	}
	return enc.Close()
}

// ObjectYAML renders one object.
func ObjectYAML(o Object) ([]byte, error) {
	var b bytes.Buffer
	err := EncodeYAML(&b, o)
	return b.Bytes(), err
}

// ---- small yaml.Node helpers (shared by handlers in this package) ----

func mapGet(m *yaml.Node, key string) *yaml.Node {
	if m == nil || m.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}

func scalarAt(m *yaml.Node, key string) string {
	if v := mapGet(m, key); v != nil && v.Kind == yaml.ScalarNode {
		return v.Value
	}
	return ""
}

// MapDelete removes key from mapping m, reporting whether it was present.
func MapDelete(m *yaml.Node, key string) bool {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			m.Content = append(m.Content[:i], m.Content[i+2:]...)
			return true
		}
	}
	return false
}

// StripComments returns a deep copy of n without comments.
func StripComments(n *yaml.Node) *yaml.Node {
	if n == nil {
		return nil
	}
	c := *n
	c.HeadComment, c.LineComment, c.FootComment = "", "", ""
	c.Line, c.Column = 0, 0
	c.Content = make([]*yaml.Node, len(n.Content))
	for i, x := range n.Content {
		c.Content[i] = StripComments(x)
	}
	if c.Kind == yaml.MappingNode || c.Kind == yaml.SequenceNode {
		c.Style &^= yaml.FlowStyle
	}
	return &c
}

// sameValue compares two nodes by decoded value (comments and style ignored).
func sameValue(a, b *yaml.Node) bool {
	var va, vb any
	if a != nil {
		_ = a.Decode(&va)
	}
	if b != nil {
		_ = b.Decode(&vb)
	}
	return reflect.DeepEqual(va, vb)
}

func sortedKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
