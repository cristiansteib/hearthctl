package resources

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/cristiansteib/hearthctl/internal/columns"
	"github.com/cristiansteib/hearthctl/internal/config"
	"github.com/cristiansteib/hearthctl/internal/runtime"
)

// ControllerSpec is the spec of a Controller object. Settings is the
// controller's config spec minus the keys other kinds own (ddns records are
// DNSRecords). On apply, an omitted field keeps its current value; a given
// settings mapping replaces the settings (keys left out fall back to the
// controller's defaults).
type ControllerSpec struct {
	Enabled  *bool     `yaml:"enabled" json:"enabled"`
	DryRun   *bool     `yaml:"dryRun" json:"dryRun"`
	Settings yaml.Node `yaml:"settings" json:"-"`
}

func init() {
	RegisterKind(Kind{
		Name: KindController, Plural: "controllers", ShortNames: []string{"ctl"},
		Description: "A feature of hearthctl (ddns, selfupdate, node, notifier, backup, bot): on/off, dry-run and its settings",
		Columns: []Column{
			{Name: "Name", JSONPath: ".metadata.name", MinWidth: 12},
			{Name: "Status", MinWidth: 9,
				Expression: `has(self.status) ? self.status.phase : (self.spec.enabled ? "Unknown" : "Disabled")`,
				Health:     phaseHealth},
			{Name: "CPU", Priority: 1, MinWidth: 10, Description: "CPU now ↑peak, percent of one core (idle: an on-demand process that is not running)",
				Expression: `(self.status.process.pid == 0 ? "idle" : percent(self.status.process.cpuPercent)) + " ↑" + percent(self.status.process.cpuPeakPercent)`},
			{Name: "Memory", Priority: 1, MinWidth: 11, Description: "Memory now ↑peak: private memory plus a fair share of what is shared (PSS)",
				Expression: `(self.status.process.pid == 0 ? "idle" : quantity(self.status.process.memoryBytes)) + " ↑" + quantity(self.status.process.memoryPeakBytes)`},
			{Name: "Restarts", Priority: 2, MinWidth: 8, Description: "Process restarts (and how long ago the last one was)",
				Expression: `self.status.process.restarts == 0 ? "0" : string(self.status.process.restarts) + " (" + age(self.status.process.startedAt) + " ago)"`,
				Health:     `value == "0" ? "" : "warn"`},
			{Name: "Last success", Priority: 2, MinWidth: 12, Type: columns.TypeDate, JSONPath: ".status.lastSuccessTime"},
			{Name: "Dry-run", Priority: 3, Type: columns.TypeBoolean, JSONPath: ".spec.dryRun"},
			{Name: "Failures", Priority: 3, Type: columns.TypeInteger, JSONPath: ".status.consecutiveFailures",
				Health: `value == "0" ? "" : "warn"`},
			{Name: "Message", Priority: 1, MinWidth: 20,
				Expression: `has(self.status.lastError) ? self.status.lastError : self.status.conditions.filter(c, c.type == "Ready" && has(c.message)).map(c, c.message).join(", ")`},
		},
	}, controllerHandler{})
}

// phaseHealth colours a controller phase: Ready is ok, Starting and
// Unknown are in progress, Degraded is a warning and Failed an error.
const phaseHealth = `value == "Ready" ? "ok" : value in ["Starting", "Unknown"] ? "info" : value == "Degraded" ? "warn" : value == "Failed" ? "bad" : ""`

type controllerHandler struct{}

func (controllerHandler) List(ctx context.Context, env *Env) ([]Object, error) {
	regs := runtime.Registered()
	names := make([]string, 0, len(regs))
	for n := range regs {
		names = append(names, n)
	}
	sort.Strings(names)
	out := make([]Object, 0, len(names))
	for _, n := range names {
		cc := env.Config().Controller(n)
		spec, err := controllerSpecNode(n, cc)
		if err != nil {
			return nil, err
		}
		o := Object{APIVersion: APIVersion, Kind: KindController, Metadata: Metadata{Name: n}, Spec: spec}
		if st, ok := env.ControllerStatus(ctx, n); ok {
			o.Status = NewControllerStatus(st)
		}
		out = append(out, o)
	}
	return out, nil
}

// settingsOf returns a comment-free copy of the controller's config spec
// without the keys other kinds own (an empty mapping when there is none).
func settingsOf(name string, spec yaml.Node) *yaml.Node {
	owned := ownedSpecKeys(name)
	out := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	if spec.Kind != yaml.MappingNode {
		return out
	}
	c := StripComments(&spec)
	for i := 0; i+1 < len(c.Content); i += 2 {
		if _, skip := owned[c.Content[i].Value]; skip {
			continue
		}
		out.Content = append(out.Content, c.Content[i], c.Content[i+1])
	}
	return out
}

func controllerSpecNode(name string, cc config.ControllerConfig) (*yaml.Node, error) {
	b := func(v bool) *yaml.Node { return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!bool", Value: fmt.Sprint(v)} }
	s := func(v string) *yaml.Node { return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: v} }
	return &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map", Content: []*yaml.Node{
		s("enabled"), b(cc.Enabled),
		s("dryRun"), b(cc.DryRun),
		s("settings"), settingsOf(name, cc.Spec),
	}}, nil
}

func (controllerHandler) Apply(_ context.Context, env *Env, d *config.Doc, obj Object) (ApplyResult, error) {
	name := obj.Metadata.Name
	if _, ok := runtime.Registered()[name]; !ok {
		return ApplyResult{}, fmt.Errorf("%w: Controller %q (controllers cannot be created; see `hearthctl get controllers`)", ErrNotFound, name)
	}
	if err := CheckFields(obj.Spec, "spec", "enabled", "dryRun", "settings"); err != nil {
		return ApplyResult{}, err
	}
	var spec ControllerSpec
	if obj.Spec != nil {
		if err := obj.Spec.Decode(&spec); err != nil {
			return ApplyResult{}, fmt.Errorf("%w: spec: %s", ErrInvalid, cleanYAMLErr(err))
		}
	}
	cc := env.Config().Controller(name)
	res := ApplyResult{Action: ActionUnchanged}
	mark := func() { res.Action = ActionConfigured }

	if spec.Enabled != nil && *spec.Enabled != cc.Enabled {
		if err := d.SetControllerEnabled(name, *spec.Enabled); err != nil {
			return res, err
		}
		mark()
	}
	if spec.DryRun != nil && *spec.DryRun != cc.DryRun {
		if err := d.SetControllerDryRun(name, *spec.DryRun); err != nil {
			return res, err
		}
		mark()
	}
	if set := mapGet(obj.Spec, "settings"); set != nil && !(set.Kind == yaml.ScalarNode && set.Tag == "!!null") {
		if set.Kind != yaml.MappingNode {
			return res, fmt.Errorf("%w: spec.settings: must be a mapping", ErrInvalid)
		}
		owned := ownedSpecKeys(name)
		for i := 0; i+1 < len(set.Content); i += 2 {
			if k, ok := owned[set.Content[i].Value]; ok {
				return res, fmt.Errorf("%w: spec.settings.%s: managed as %s objects (hearthctl get %s)", ErrInvalid,
					set.Content[i].Value, k, strings.ToLower(k)+"s")
			}
		}
		if !sameValue(settingsOf(name, cc.Spec), set) {
			m, err := d.ControllerSpec(name)
			if err != nil {
				return res, err
			}
			want := map[string]bool{}
			for i := 0; i+1 < len(set.Content); i += 2 {
				k := set.Content[i].Value
				want[k] = true
				if old := config.MapGet(m, k); old != nil && sameValue(old, set.Content[i+1]) {
					continue // keep the old node and its comments
				}
				config.MapSet(m, k, StripComments(set.Content[i+1]))
			}
			for i := 0; i+1 < len(m.Content); {
				k := m.Content[i].Value
				if _, own := owned[k]; !own && !want[k] {
					m.Content = append(m.Content[:i], m.Content[i+2:]...)
					continue
				}
				i += 2
			}
			mark()
		}
	}
	if res.Action != ActionUnchanged {
		env.Touch(name)
	}
	return res, nil
}

func (controllerHandler) Delete(context.Context, *Env, *config.Doc, string) (ApplyResult, error) {
	return ApplyResult{}, fmt.Errorf("%w: controllers cannot be deleted; set spec.enabled: false", ErrInvalid)
}

var fieldNotFound = regexp.MustCompile(`line \d+: field (\S+) not found in type \S+`)

// settingsErr rewrites yaml's "line N: field x not found in type T" (the
// line is relative to the re-encoded spec, so it would mislead) into a path.
func settingsErr(err error) string {
	s := fieldNotFound.ReplaceAllString(err.Error(), "spec.settings.$1: unknown field")
	s = strings.ReplaceAll(s, "yaml: unmarshal errors:\n", "")
	return strings.Join(strings.Fields(s), " ")
}
