package tui

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/cristiansteib/hearthctl/internal/config"
	"github.com/cristiansteib/hearthctl/internal/controllers/ddns"
)

// loadSpec reads the ddns spec from the config file (defaults when absent).
func (e *env) loadSpec() (config.ControllerConfig, ddns.Spec, error) {
	cfg, err := config.Load(e.opts.Paths.Config)
	if err != nil {
		return config.ControllerConfig{}, ddns.Spec{}, err
	}
	cc := cfg.Controller(ddns.Name)
	spec := ddns.DefaultSpec()
	if err := config.DecodeSpec(cc, &spec); err != nil {
		return cc, spec, err
	}
	return cc, spec, nil
}

// editSpec applies a node-level edit to the ddns spec mapping (so comments and
// key order in the config file survive), validates the decoded result, saves
// and reloads the daemon. It returns the spec as saved.
func (e *env) editSpec(apply func(m *yaml.Node) error) (spec ddns.Spec, warn string, err error) {
	err = config.Update(e.opts.Paths.Config, func(d *config.Doc) error {
		m, err := d.SeedSpec(ddns.Name, ddns.DefaultSpec())
		if err != nil {
			return err
		}
		if err := apply(m); err != nil {
			return err
		}
		cfg, err := d.Config()
		if err != nil {
			return err
		}
		spec = ddns.DefaultSpec()
		if err := config.DecodeSpec(cfg.Controller(ddns.Name), &spec); err != nil {
			return err
		}
		return spec.Validate()
	})
	if err != nil {
		return ddns.Spec{}, "", err
	}
	return spec, e.reload(), nil
}

func sameRecord(r ddns.RecordSpec, name, typ string) bool {
	return strings.EqualFold(strings.TrimSuffix(r.Name, "."), name) && strings.EqualFold(r.Type, typ)
}

// addRecordNode appends rec to spec.records.
func addRecordNode(m *yaml.Node, rec ddns.RecordSpec) error {
	var n yaml.Node
	if err := n.Encode(rec); err != nil {
		return err
	}
	seq := config.MapGet(m, "records")
	if seq == nil || seq.Kind != yaml.SequenceNode {
		seq = &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
		config.MapSet(m, "records", seq)
	}
	seq.Style = 0 // `records: []` -> block, so the new entry is not rendered inline
	seq.Content = append(seq.Content, &n)
	return nil
}

// removeRecordNode drops the record(s) with this name and type from spec.records.
func removeRecordNode(m *yaml.Node, name, typ string) error {
	seq := config.MapGet(m, "records")
	if seq == nil || seq.Kind != yaml.SequenceNode {
		return nil
	}
	kept := seq.Content[:0:0]
	for _, n := range seq.Content {
		var r ddns.RecordSpec
		if err := n.Decode(&r); err != nil {
			return err
		}
		if !sameRecord(r, name, typ) {
			kept = append(kept, n)
		}
	}
	seq.Content = kept
	return nil
}

// settingsNode writes the settings that differ between cur and next.
func settingsNode(m *yaml.Node, cur, next ddns.Spec) error {
	set := func(k string, v any) error {
		var n yaml.Node
		if err := n.Encode(v); err != nil {
			return err
		}
		config.MapSet(m, k, &n)
		return nil
	}
	if next.Interval != cur.Interval {
		if err := set("interval", shortDuration(next.Interval)); err != nil {
			return err
		}
	}
	if next.IPv4 != cur.IPv4 {
		if err := set("ipv4", next.IPv4); err != nil {
			return err
		}
	}
	if next.IPv6 != cur.IPv6 {
		if err := set("ipv6", next.IPv6); err != nil {
			return err
		}
	}
	if next.Sources.Quorum != cur.Sources.Quorum {
		src, err := config.EnsureMap(m, "sources")
		if err != nil {
			return err
		}
		var n yaml.Node
		if err := n.Encode(next.Sources.Quorum); err != nil {
			return err
		}
		config.MapSet(src, "quorum", &n)
	}
	return nil
}

// shortDuration renders 10m0s as "10m" and 1h0m0s as "1h".
func shortDuration(d time.Duration) string {
	s := d.String()
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return s
}

// settings are the scalar ddns options editable in the TUI. They are read and
// written through the spec's JSON form so the TUI does not depend on the
// concrete field types (e.g. interval as string vs time.Duration).
type settings struct {
	Interval string
	IPv4     bool
	IPv6     bool
	Quorum   string
}

func specSettings(spec ddns.Spec) settings {
	m := specMap(spec)
	s := settings{}
	switch v := m["interval"].(type) {
	case string:
		s.Interval = v
	case float64:
		s.Interval = time.Duration(int64(v)).String()
	}
	s.IPv4, _ = m["ipv4"].(bool)
	s.IPv6, _ = m["ipv6"].(bool)
	if src, ok := m["sources"].(map[string]any); ok {
		if q, ok := src["quorum"].(float64); ok {
			s.Quorum = strconv.Itoa(int(q))
		}
	}
	return s
}

func applySettings(spec ddns.Spec, s settings) (ddns.Spec, error) {
	d, err := time.ParseDuration(s.Interval)
	if err != nil {
		return spec, fmt.Errorf("interval: %w (example: 5m)", err)
	}
	q, err := strconv.Atoi(s.Quorum)
	if err != nil || q < 1 {
		return spec, fmt.Errorf("quorum must be a positive integer")
	}
	m := specMap(spec)
	if _, isNum := m["interval"].(float64); isNum {
		m["interval"] = int64(d)
	} else {
		m["interval"] = s.Interval
	}
	m["ipv4"], m["ipv6"] = s.IPv4, s.IPv6
	src, _ := m["sources"].(map[string]any)
	if src == nil {
		src = map[string]any{}
	}
	src["quorum"] = q
	m["sources"] = src
	b, err := json.Marshal(m)
	if err != nil {
		return spec, err
	}
	out := spec
	if err := json.Unmarshal(b, &out); err != nil {
		return spec, err
	}
	return out, nil
}

func specMap(spec ddns.Spec) map[string]any {
	b, _ := json.Marshal(spec)
	m := map[string]any{}
	_ = json.Unmarshal(b, &m)
	return m
}
