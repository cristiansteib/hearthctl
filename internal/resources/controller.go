package resources

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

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
		Description: "A feature of hearthctl (ddns, selfupdate): on/off, dry-run and its settings",
		Columns: []Column{
			{Name: "Name", Priority: 0, MinWidth: 12, Value: func(o Object) string { return o.Metadata.Name }},
			{Name: "Status", Priority: 0, MinWidth: 9, Value: controllerPhase, Health: controllerHealth},
			{Name: "CPU", Priority: 1, MinWidth: 5, Value: processValue(func(p *ProcessStatus) string { return Percent(p.CPUPercent) })},
			{Name: "CPU peak", Priority: 2, MinWidth: 8, Value: processValue(func(p *ProcessStatus) string { return Percent(p.CPUPeakPercent) })},
			{Name: "Memory", Priority: 1, MinWidth: 6, Value: processValue(func(p *ProcessStatus) string { return Bytes(p.MemoryBytes) })},
			{Name: "Mem peak", Priority: 2, MinWidth: 8, Value: processValue(func(p *ProcessStatus) string { return Bytes(p.MemoryPeakBytes) })},
			{Name: "Enabled", Priority: 1, MinWidth: 7, Value: func(o Object) string { return yesNo(SpecValue(o, "enabled") == "true") }},
			{Name: "Dry-run", Priority: 2, MinWidth: 7, Value: func(o Object) string { return yesNo(SpecValue(o, "dryRun") == "true") }},
			{Name: "Failures", Priority: 3, MinWidth: 8, Value: func(o Object) string {
				if st, ok := o.Status.(*ControllerStatus); ok && st != nil {
					return fmt.Sprint(st.ConsecutiveFailures)
				}
				return ""
			}},
			{Name: "Restarts", Priority: 3, MinWidth: 8, Value: processValue(func(p *ProcessStatus) string { return fmt.Sprint(p.Restarts) }),
				Health: func(o Object) string {
					if st, ok := o.Status.(*ControllerStatus); ok && st != nil && st.Process != nil && st.Process.Restarts > 0 {
						return "warn"
					}
					return ""
				}},
			{Name: "Last success", Priority: 2, MinWidth: 12, Value: func(o Object) string {
				if st, ok := o.Status.(*ControllerStatus); ok && st != nil {
					return Age(st.LastSuccessTime)
				}
				return ""
			}},
			{Name: "Message", Priority: 4, MinWidth: 20, Value: controllerMessage},
		},
	}, controllerHandler{})
}

// processValue formats a figure of the controller's process, or "-" when it
// is not running in one (disabled, or the daemon is down).
func processValue(f func(*ProcessStatus) string) func(Object) string {
	return func(o Object) string {
		if st, ok := o.Status.(*ControllerStatus); ok && st != nil && st.Process != nil {
			return f(st.Process)
		}
		return "-"
	}
}

// Percent formats a CPU share of one core.
func Percent(p float64) string {
	if p < 10 {
		return fmt.Sprintf("%.1f%%", p)
	}
	return fmt.Sprintf("%.0f%%", p)
}

// Bytes formats a size in binary units, kubectl style (12Mi).
func Bytes(n uint64) string {
	const k = 1024
	units := []string{"", "Ki", "Mi", "Gi", "Ti"}
	v, i := float64(n), 0
	for v >= k && i < len(units)-1 {
		v /= k
		i++
	}
	if v < 10 && i > 0 {
		return fmt.Sprintf("%.1f%s", v, units[i])
	}
	return fmt.Sprintf("%.0f%s", v, units[i])
}

func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

func controllerPhase(o Object) string {
	if st, ok := o.Status.(*ControllerStatus); ok && st != nil {
		return st.Phase
	}
	if SpecValue(o, "enabled") == "true" {
		return "Unknown"
	}
	return string(runtime.PhaseDisabled)
}

func controllerHealth(o Object) string {
	switch controllerPhase(o) {
	case string(runtime.PhaseReady):
		return "ok"
	case string(runtime.PhaseStarting), "Unknown":
		return "info"
	case string(runtime.PhaseDegraded):
		return "warn"
	case string(runtime.PhaseFailed):
		return "bad"
	}
	return ""
}

func controllerMessage(o Object) string {
	st, ok := o.Status.(*ControllerStatus)
	if !ok || st == nil {
		return ""
	}
	if st.LastError != "" {
		return st.LastError
	}
	if c, ok := st.Condition(runtime.ConditionReady); ok {
		return c.Message
	}
	return ""
}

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
