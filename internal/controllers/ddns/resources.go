package ddns

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/cristiansteib/hearthctl/internal/config"
	"github.com/cristiansteib/hearthctl/internal/resources"
)

// RecordResourceSpec is the spec of a DNSRecord object: a RecordSpec
// without the name (that is metadata.name). Zone may be left empty on apply.
type RecordResourceSpec struct {
	Zone    string `yaml:"zone" json:"zone"`
	Type    string `yaml:"type" json:"type"`
	Proxied bool   `yaml:"proxied" json:"proxied"`
	TTL     int    `yaml:"ttl" json:"ttl"`
	Create  bool   `yaml:"create" json:"create"`
}

// RecordDeleteNote is shown before a DNSRecord is deleted.
const RecordDeleteNote = "Stops managing the record; the DNS record stays in Cloudflare."

const recordTemplate = `apiVersion: hearthctl/v1
kind: DNSRecord
metadata:
  # Fully qualified record name. For an explicit AAAA record next to an A
  # record of the same name, use "<name>/AAAA".
  name: home.example.com
spec:
  # Cloudflare zone. Leave empty to use the longest zone of your account
  # that contains the name.
  zone: ""
  # A or AAAA. Empty: A when ipv4 is on, AAAA when ipv6 is on (one each).
  type: A
  # Proxy through Cloudflare. Only applied when hearthctl creates the record.
  proxied: false
  # TTL in seconds: 0 keeps the existing TTL (auto when creating), 1 is
  # auto, otherwise 30..86400.
  ttl: 0
  # Create the record in Cloudflare when it is missing (off by default).
  create: false
`

func recordStatus(o resources.Object) *resources.DNSRecordStatus {
	st, _ := o.Status.(*resources.DNSRecordStatus)
	return st
}

func init() {
	resources.RegisterKind(resources.Kind{
		Name: resources.KindDNSRecord, Plural: "dnsrecords", ShortNames: []string{"rec"},
		Description: "A Cloudflare DNS record kept pointed at this host's public IP (ddns)",
		Creatable:   true, Deletable: true, DeleteNote: RecordDeleteNote,
		Template: func() string { return recordTemplate },
		Columns: []resources.Column{
			{Name: "Name", Priority: 0, MinWidth: 20, Value: func(o resources.Object) string { return o.Metadata.Name }},
			{Name: "Status", Priority: 0, MinWidth: 9, Value: func(o resources.Object) string {
				st := recordStatus(o)
				switch {
				case st == nil:
					return "Unknown"
				case st.InSync:
					return "InSync"
				case st.Reason != "":
					return st.Reason
				}
				return "OutOfSync"
			}, Health: func(o resources.Object) string {
				st := recordStatus(o)
				switch {
				case st == nil:
					return ""
				case st.InSync:
					return "ok"
				case st.LastError != "":
					return "bad"
				}
				return "warn"
			}},
			{Name: "Zone", Priority: 1, MinWidth: 12, Value: func(o resources.Object) string { return resources.SpecValue(o, "zone") }},
			{Name: "Type", Priority: 1, MinWidth: 4, Value: func(o resources.Object) string { return resources.SpecValue(o, "type") }},
			{Name: "Current", Priority: 2, MinWidth: 15, Value: func(o resources.Object) string {
				if st := recordStatus(o); st != nil {
					return st.Current
				}
				return ""
			}},
			{Name: "In sync", Priority: 3, MinWidth: 7, Value: func(o resources.Object) string {
				if st := recordStatus(o); st != nil {
					return map[bool]string{true: "yes", false: "no"}[st.InSync]
				}
				return ""
			}},
			{Name: "Proxied", Priority: 4, MinWidth: 7, Value: func(o resources.Object) string {
				return map[bool]string{true: "yes", false: "no"}[resources.SpecValue(o, "proxied") == "true"]
			}},
			{Name: "Age", Priority: 3, MinWidth: 4, Value: func(o resources.Object) string {
				if st := recordStatus(o); st != nil {
					return resources.Age(st.LastChanged)
				}
				return ""
			}},
		},
	}, recordHandler{})
}

type recordHandler struct{}

func (recordHandler) Owner() string { return Name }

func (recordHandler) OwnedSpecKeys() (string, []string) { return Name, []string{"records"} }

// recordNames names each record: its fqdn, plus "/AAAA" for an explicit
// AAAA record that shares its name with another entry.
func recordNames(recs []RecordSpec) []string {
	count := map[string]int{}
	for _, r := range recs {
		count[normName(r.Name)]++
	}
	out := make([]string, len(recs))
	for i, r := range recs {
		n := normName(r.Name)
		if t := strings.ToUpper(r.Type); t == "AAAA" && count[n] > 1 {
			n += "/AAAA"
		}
		out[i] = n
	}
	return out
}

func currentSpec(cfg *config.Config) (Spec, error) {
	s := DefaultSpec()
	if err := config.DecodeSpec(cfg.Controller(Name), &s); err != nil {
		return s, fmt.Errorf("%w: controllers.ddns.spec in the config file: %v", resources.ErrInvalid, err)
	}
	return s, nil
}

func (recordHandler) List(ctx context.Context, env *resources.Env) ([]resources.Object, error) {
	s, err := currentSpec(env.Config())
	if err != nil {
		return nil, err
	}
	var observed []RecordStatus
	if st, ok := env.ControllerStatus(ctx, Name); ok && len(st.Details) > 0 {
		var d Details
		if json.Unmarshal(st.Details, &d) == nil {
			observed = d.Records
		}
	}
	names := recordNames(s.Records)
	out := make([]resources.Object, 0, len(s.Records))
	for i, r := range s.Records {
		spec, err := resources.SpecNode(RecordResourceSpec{
			Zone: normName(r.Zone), Type: strings.ToUpper(r.Type), Proxied: r.Proxied, TTL: r.TTL, Create: r.Create,
		})
		if err != nil {
			return nil, err
		}
		o := resources.Object{
			APIVersion: resources.APIVersion, Kind: resources.KindDNSRecord,
			Metadata: resources.Metadata{Name: names[i], Owner: Name}, Spec: spec,
		}
		if observed != nil {
			if st := statusFor(r, s, observed); st != nil {
				o.Status = st
			}
		}
		out = append(out, o)
	}
	return out, nil
}

func statusFor(r RecordSpec, s Spec, observed []RecordStatus) *resources.DNSRecordStatus {
	var obs []resources.DNSRecordObserved
	for _, t := range expandTypes(r.Type, s.IPv4, s.IPv6) {
		for _, o := range observed {
			if normName(o.Name) == normName(r.Name) && strings.EqualFold(o.Type, t) {
				obs = append(obs, resources.DNSRecordObserved{
					Type: o.Type, RecordID: o.RecordID, Current: o.Current, Desired: o.Desired,
					InSync: o.InSync, Reason: o.Reason, LastError: o.LastError, LastChanged: o.LastChanged,
				})
				break
			}
		}
	}
	if len(obs) == 0 {
		return nil
	}
	st := &resources.DNSRecordStatus{InSync: true}
	var cur, des, ids, errs []string
	for _, o := range obs {
		st.InSync = st.InSync && o.InSync
		cur, des, ids = appendNonEmpty(cur, o.Current), appendNonEmpty(des, o.Desired), appendNonEmpty(ids, o.RecordID)
		errs = appendNonEmpty(errs, o.LastError)
		if st.Reason == "" && !o.InSync {
			st.Reason = o.Reason
		}
		if o.LastChanged != nil && (st.LastChanged == nil || o.LastChanged.After(*st.LastChanged)) {
			st.LastChanged = o.LastChanged
		}
	}
	st.Current, st.Desired, st.RecordID = strings.Join(cur, ", "), strings.Join(des, ", "), strings.Join(ids, ", ")
	st.LastError = strings.Join(errs, "; ")
	if len(obs) > 1 {
		st.Observed = obs
	}
	return st
}

func appendNonEmpty(l []string, s string) []string {
	if s == "" {
		return l
	}
	return append(l, s)
}

// parseRecordObject validates the name and spec of a DNSRecord object.
func parseRecordObject(o resources.Object) (fqdn string, spec RecordResourceSpec, err error) {
	name := resources.NormalizeName(o.Metadata.Name)
	fqdn, suffix, hasSuffix := strings.Cut(name, "/")
	fqdn = strings.TrimSuffix(fqdn, ".")
	if hasSuffix {
		suffix = strings.ToUpper(suffix)
		if suffix != "A" && suffix != "AAAA" {
			return "", spec, fmt.Errorf("%w: metadata.name %q: the suffix must be /A or /AAAA", resources.ErrInvalid, o.Metadata.Name)
		}
	}
	if !validDomain(fqdn) || !strings.Contains(fqdn, ".") {
		return "", spec, fmt.Errorf("%w: metadata.name %q: want a fully qualified name, e.g. home.example.com", resources.ErrInvalid, o.Metadata.Name)
	}
	if err := resources.DecodeSpec(o, &spec); err != nil {
		return "", spec, err
	}
	spec.Type = strings.ToUpper(strings.TrimSpace(spec.Type))
	spec.Zone = normName(spec.Zone)
	switch spec.Type {
	case "", "A", "AAAA":
	default:
		return "", spec, fmt.Errorf("%w: spec.type %q: want A or AAAA (or empty)", resources.ErrInvalid, spec.Type)
	}
	if hasSuffix {
		if spec.Type != "" && spec.Type != suffix {
			return "", spec, fmt.Errorf("%w: spec.type %s does not match metadata.name %q", resources.ErrInvalid, spec.Type, o.Metadata.Name)
		}
		spec.Type = suffix
	}
	if spec.TTL < 0 {
		return "", spec, fmt.Errorf("%w: spec.ttl must be >= 0 (0 keeps the existing TTL)", resources.ErrInvalid)
	}
	return fqdn, spec, nil
}

// Prepare fills an empty spec.zone: the zone of the already managed record
// with this name, else Cloudflare zone discovery (the longest matching zone).
func (recordHandler) Prepare(ctx context.Context, env *resources.Env, o resources.Object) (resources.Object, error) {
	fqdn, spec, err := parseRecordObject(o)
	if err != nil {
		return o, err
	}
	if spec.Zone == "" {
		if s, err := currentSpec(env.Config()); err == nil {
			names := recordNames(s.Records)
			for i, r := range s.Records {
				if names[i] == resources.NormalizeName(o.Metadata.Name) && normName(r.Zone) != "" {
					spec.Zone = normName(r.Zone)
					break
				}
			}
		}
	}
	if spec.Zone == "" {
		zones, err := env.ZoneNames(ctx)
		if err != nil {
			return o, err
		}
		z, ok := MatchZone(fqdn, zones)
		if !ok {
			avail := "none visible to the token"
			if s := SortedZoneNames(zones); len(s) > 0 {
				avail = strings.Join(s, ", ")
			}
			return o, fmt.Errorf("%w: spec.zone: no Cloudflare zone matches %q (available: %s); set spec.zone or give the token Zone:Read on the zone",
				resources.ErrInvalid, fqdn, avail)
		}
		spec.Zone = z
	}
	n, err := resources.SpecNode(spec)
	if err != nil {
		return o, err
	}
	o.Spec = n
	return o, nil
}

func recordsSeq(d *config.Doc) (*yaml.Node, error) {
	m, err := d.SeedSpec(Name, DefaultSpec())
	if err != nil {
		return nil, fmt.Errorf("%w: controllers.ddns.spec: %v", resources.ErrInvalid, err)
	}
	r := config.MapGet(m, "records")
	if r == nil || r.Kind != yaml.SequenceNode {
		r = &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
		config.MapSet(m, "records", r)
	}
	r.Style = 0
	return r, nil
}

func decodeRecords(seq *yaml.Node) ([]RecordSpec, error) {
	out := make([]RecordSpec, len(seq.Content))
	for i, n := range seq.Content {
		if err := n.Decode(&out[i]); err != nil {
			return nil, fmt.Errorf("%w: controllers.ddns.spec.records[%d]: %v", resources.ErrInvalid, i, err)
		}
	}
	return out, nil
}

func scalarNode(tag, v string) *yaml.Node {
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: tag, Value: v}
}

// setRecordNode writes r into mapping n in place (comments and the order of
// existing keys are kept), in the shape the config template uses.
func setRecordNode(n *yaml.Node, old, r RecordSpec) {
	if normName(old.Zone) != r.Zone || config.MapGet(n, "zone") == nil {
		config.MapSet(n, "zone", scalarNode("!!str", r.Zone))
	}
	if normName(old.Name) != r.Name || config.MapGet(n, "name") == nil {
		config.MapSet(n, "name", scalarNode("!!str", r.Name))
	}
	if r.Type == "" {
		resources.MapDelete(n, "type")
	} else if !strings.EqualFold(old.Type, r.Type) || config.MapGet(n, "type") == nil {
		config.MapSet(n, "type", scalarNode("!!str", r.Type))
	}
	if old.Proxied != r.Proxied || config.MapGet(n, "proxied") == nil {
		config.MapSet(n, "proxied", scalarNode("!!bool", fmt.Sprint(r.Proxied)))
	}
	if r.TTL == 0 {
		resources.MapDelete(n, "ttl")
	} else if old.TTL != r.TTL || config.MapGet(n, "ttl") == nil {
		config.MapSet(n, "ttl", scalarNode("!!int", fmt.Sprint(r.TTL)))
	}
	if old.Create != r.Create || config.MapGet(n, "create") == nil {
		config.MapSet(n, "create", scalarNode("!!bool", fmt.Sprint(r.Create)))
	}
}

func sameRecord(a, b RecordSpec) bool {
	return normName(a.Zone) == normName(b.Zone) && normName(a.Name) == normName(b.Name) &&
		strings.EqualFold(a.Type, b.Type) && a.Proxied == b.Proxied && a.TTL == b.TTL && a.Create == b.Create
}

func (recordHandler) Apply(_ context.Context, env *resources.Env, d *config.Doc, o resources.Object) (resources.ApplyResult, error) {
	fqdn, spec, err := parseRecordObject(o)
	if err != nil {
		return resources.ApplyResult{}, err
	}
	if spec.Zone == "" {
		return resources.ApplyResult{}, fmt.Errorf("%w: spec.zone is required", resources.ErrInvalid)
	}
	seq, err := recordsSeq(d)
	if err != nil {
		return resources.ApplyResult{}, err
	}
	recs, err := decodeRecords(seq)
	if err != nil {
		return resources.ApplyResult{}, err
	}
	want := RecordSpec{Zone: spec.Zone, Name: fqdn, Type: spec.Type, Proxied: spec.Proxied, TTL: spec.TTL, Create: spec.Create}
	names := recordNames(recs)
	target := resources.NormalizeName(o.Metadata.Name)
	for i, n := range names {
		if n != target {
			continue
		}
		if sameRecord(recs[i], want) {
			return resources.ApplyResult{Action: resources.ActionUnchanged}, nil
		}
		if seq.Content[i].Kind != yaml.MappingNode {
			return resources.ApplyResult{}, fmt.Errorf("%w: controllers.ddns.spec.records[%d] is not a mapping", resources.ErrInvalid, i)
		}
		setRecordNode(seq.Content[i], recs[i], want)
		env.Touch(Name)
		return resources.ApplyResult{Action: resources.ActionConfigured}, nil
	}
	n := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	setRecordNode(n, RecordSpec{}, want)
	seq.Content = append(seq.Content, n)
	env.Touch(Name)
	return resources.ApplyResult{Action: resources.ActionCreated}, nil
}

func (recordHandler) Delete(_ context.Context, env *resources.Env, d *config.Doc, name string) (resources.ApplyResult, error) {
	s, err := currentSpec(env.Config())
	if err != nil {
		return resources.ApplyResult{}, err
	}
	target := resources.NormalizeName(name)
	idx := -1
	for i, n := range recordNames(s.Records) {
		if n == target {
			idx = i
		}
	}
	if idx < 0 {
		return resources.ApplyResult{}, fmt.Errorf("%w: DNSRecord %q (list them with `hearthctl get dnsrecords`)", resources.ErrNotFound, name)
	}
	seq, err := recordsSeq(d)
	if err != nil {
		return resources.ApplyResult{}, err
	}
	if idx >= len(seq.Content) {
		return resources.ApplyResult{}, fmt.Errorf("%w: DNSRecord %q", resources.ErrNotFound, name)
	}
	seq.Content = append(seq.Content[:idx], seq.Content[idx+1:]...)
	env.Touch(Name)
	return resources.ApplyResult{Name: target, Action: resources.ActionDeleted, Message: RecordDeleteNote}, nil
}
