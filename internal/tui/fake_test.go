package tui

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/cristiansteib/hearthctl/internal/api"
	"github.com/cristiansteib/hearthctl/internal/resources"
	"github.com/cristiansteib/hearthctl/internal/runtime"
	"github.com/cristiansteib/hearthctl/internal/secrets"
)

// fakeStore is an in-memory resources.Store with the four real kinds.
type fakeStore struct {
	mu       sync.Mutex
	kinds    []resources.Kind
	objs     map[string][]resources.Object
	applied  int
	deleted  []string
	conflict int // Apply fails with ErrConflict this many times
}

func specVal(o resources.Object, key string) string {
	n := specNode(o)
	if n == nil {
		return ""
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Value == key {
			return n.Content[i+1].Value
		}
	}
	return ""
}

func statusMap(o resources.Object) map[string]string {
	m, _ := o.Status.(map[string]string)
	return m
}

func node(s string) *yaml.Node {
	var n yaml.Node
	if err := yaml.Unmarshal([]byte(s), &n); err != nil {
		panic(err)
	}
	return n.Content[0]
}

const recTemplate = `apiVersion: hearthctl/v1
kind: DNSRecord
metadata:
  # The full name to keep pointed at this host.
  name: home.example.com
spec:
  zone: example.com
  # A, AAAA or both.
  type: A
`

func newFakeStore() *fakeStore {
	st := func(k string) func(resources.Object) string {
		return func(o resources.Object) string { return statusMap(o)[k] }
	}
	sp := func(k string) func(resources.Object) string {
		return func(o resources.Object) string { return specVal(o, k) }
	}
	inSyncHealth := func(o resources.Object) string {
		switch statusMap(o)["inSync"] {
		case "yes":
			return "ok"
		case "no":
			return "bad"
		}
		return ""
	}
	phaseHealth := func(o resources.Object) string {
		switch statusMap(o)["phase"] {
		case "Ready":
			return "ok"
		case "Degraded":
			return "warn"
		case "Failed":
			return "bad"
		}
		return ""
	}
	name := func(o resources.Object) string { return o.Metadata.Name }
	f := &fakeStore{
		kinds: []resources.Kind{
			{Name: resources.KindController, Plural: "controllers", ShortNames: []string{"ctl"}, Description: "Background jobs that keep things in shape",
				Columns: []resources.Column{
					{Name: "Name", MinWidth: 12, Value: name},
					{Name: "Status", MinWidth: 9, Value: st("phase"), Health: phaseHealth},
					{Name: "CPU", Priority: 1, MinWidth: 5, Value: st("cpu")},
					{Name: "CPU peak", Priority: 2, MinWidth: 8, Value: st("cpuPeak")},
					{Name: "Memory", Priority: 1, MinWidth: 6, Value: st("mem")},
					{Name: "Mem peak", Priority: 2, MinWidth: 8, Value: st("memPeak")},
					{Name: "Enabled", Priority: 1, MinWidth: 7, Value: sp("enabled")},
					{Name: "Message", Priority: 4, MinWidth: 20, Value: st("message")},
				}},
			{Name: resources.KindDNSRecord, Plural: "dnsrecords", ShortNames: []string{"rec"}, Description: "DNS records kept pointed at this host",
				Creatable: true, Deletable: true, Template: func() string { return recTemplate },
				DeleteNote: "This stops hearthctl managing the record. It is not deleted in Cloudflare.",
				Columns: []resources.Column{
					{Name: "Name", MinWidth: 20, Value: name},
					{Name: "Type", Priority: 1, MinWidth: 4, Value: sp("type")},
					{Name: "Zone", Priority: 1, MinWidth: 12, Value: sp("zone")},
					{Name: "Current", Priority: 2, MinWidth: 15, Value: st("current")},
					{Name: "In sync", MinWidth: 7, Value: st("inSync"), Health: inSyncHealth},
					{Name: "Age", Priority: 3, MinWidth: 4, Value: st("age")},
				}},
			{Name: resources.KindEvent, Plural: "events", ShortNames: []string{"ev"}, Description: "What the controllers did recently", ReadOnly: true,
				Columns: []resources.Column{
					{Name: "Age", MinWidth: 4, Value: st("age")},
					{Name: "Reason", MinWidth: 12, Value: st("reason")},
					{Name: "Message", MinWidth: 30, Value: st("message")},
				}},
			{Name: resources.KindSecret, Plural: "secrets", ShortNames: []string{"sec"}, Description: "Stored credentials (values never shown)", ReadOnly: true,
				Columns: []resources.Column{
					{Name: "Name", MinWidth: 16, Value: name},
					{Name: "Status", MinWidth: 7, Value: st("present")},
				}},
		},
		objs: map[string][]resources.Object{},
	}
	ctl := func(n, phase string, enabled bool, cpu, cpuPeak, mem, memPeak string) resources.Object {
		return resources.Object{APIVersion: resources.APIVersion, Kind: resources.KindController, Metadata: resources.Metadata{Name: n},
			Spec:   node(fmt.Sprintf("enabled: %v\ndryRun: false\n", enabled)),
			Status: map[string]string{"phase": phase, "cpu": cpu, "cpuPeak": cpuPeak, "mem": mem, "memPeak": memPeak}}
	}
	f.objs[resources.KindController] = []resources.Object{
		ctl("ddns", "Ready", true, "0.4%", "3.1%", "9.8Mi", "12Mi"),
		ctl("selfupdate", "Ready", true, "0.0%", "1.2%", "8.1Mi", "8.9Mi"),
	}
	rec := func(n, typ, zone, cur, sync, age string) resources.Object {
		return resources.Object{APIVersion: resources.APIVersion, Kind: resources.KindDNSRecord,
			Metadata: resources.Metadata{Name: n, Owner: "ddns"},
			Spec:     node(fmt.Sprintf("zone: %s\ntype: %s\n", zone, typ)),
			Status:   map[string]string{"current": cur, "inSync": sync, "age": age}}
	}
	f.objs[resources.KindDNSRecord] = []resources.Object{
		rec("vpn.example.com", "A", "example.com", "203.0.113.7", "yes", "3h"),
		rec("nas.home.example.com", "A", "example.com", "203.0.113.7", "yes", "2d"),
		rec("ipv6.example.org", "AAAA", "example.org", "2001:db8::7", "no", "12m"),
	}
	created := time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)
	f.objs[resources.KindEvent] = []resources.Object{{APIVersion: resources.APIVersion, Kind: resources.KindEvent,
		Metadata: resources.Metadata{Name: "ddns.1", Owner: "ddns", Created: &created},
		Status:   map[string]string{"age": "3h", "reason": "Updated", "message": "updated vpn.example.com A 203.0.113.7"}}}
	f.objs[resources.KindSecret] = []resources.Object{{APIVersion: resources.APIVersion, Kind: resources.KindSecret,
		Metadata: resources.Metadata{Name: "cloudflare-token"}, Status: map[string]string{"present": "Present"}}}
	return f
}

func (f *fakeStore) Kinds() []resources.Kind { return f.kinds }

func (f *fakeStore) Kind(n string) (resources.Kind, bool) {
	n = strings.ToLower(n)
	for _, k := range f.kinds {
		if strings.ToLower(k.Name) == n || k.Plural == n {
			return k, true
		}
		for _, s := range k.ShortNames {
			if s == n {
				return k, true
			}
		}
	}
	return resources.Kind{}, false
}

func (f *fakeStore) List(_ context.Context, kind string) ([]resources.Object, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	k, ok := f.Kind(kind)
	if !ok {
		return nil, resources.ErrUnknownKind
	}
	return append([]resources.Object(nil), f.objs[k.Name]...), nil
}

func (f *fakeStore) Get(_ context.Context, kind, name string) (resources.Object, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	k, _ := f.Kind(kind)
	for _, o := range f.objs[k.Name] {
		if o.Metadata.Name == name {
			// Deep-copy the spec so callers can't mutate the store.
			if o.Spec != nil {
				b, _ := yaml.Marshal(o.Spec)
				o.Spec = node(string(b))
			}
			return o, nil
		}
	}
	return resources.Object{}, resources.ErrNotFound
}

func (f *fakeStore) Apply(_ context.Context, objs []resources.Object, dryRun bool) ([]resources.ApplyResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.conflict > 0 {
		f.conflict--
		return nil, resources.ErrConflict
	}
	var res []resources.ApplyResult
	for _, o := range objs {
		k, ok := f.Kind(o.Kind)
		if !ok {
			return nil, fmt.Errorf("%w %q", resources.ErrUnknownKind, o.Kind)
		}
		if k.ReadOnly {
			return nil, resources.ErrReadOnly
		}
		if k.Name == resources.KindDNSRecord {
			if t := specVal(o, "type"); t != "A" && t != "AAAA" {
				return nil, fmt.Errorf("%w: spec.type must be A or AAAA, got %q", resources.ErrInvalid, t)
			}
		}
		action := "created"
		list := f.objs[k.Name]
		for i := range list {
			if list[i].Metadata.Name == o.Metadata.Name {
				o.Status = list[i].Status
				o.Metadata.Owner = list[i].Metadata.Owner
				list[i] = o
				action = "configured"
			}
		}
		if action == "created" {
			list = append(list, o)
		}
		f.objs[k.Name] = list
		res = append(res, resources.ApplyResult{Kind: k.Name, Name: o.Metadata.Name, Action: action})
	}
	f.applied++
	return res, nil
}

func (f *fakeStore) Delete(_ context.Context, kind, name string, dryRun bool) (resources.ApplyResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	k, _ := f.Kind(kind)
	if !k.Deletable {
		return resources.ApplyResult{}, resources.ErrReadOnly
	}
	list := f.objs[k.Name]
	for i := range list {
		if list[i].Metadata.Name == name {
			f.objs[k.Name] = append(list[:i:i], list[i+1:]...)
			f.deleted = append(f.deleted, name)
			return resources.ApplyResult{Kind: k.Name, Name: name, Action: "deleted"}, nil
		}
	}
	return resources.ApplyResult{}, resources.ErrNotFound
}

// fakeClient is a daemon API client with fixed answers.
type fakeClient struct {
	started    time.Time
	err        error
	reconciled []string
}

func (f *fakeClient) Health(context.Context) (api.Health, error) {
	if f.err != nil {
		return api.Health{}, f.err
	}
	return api.Health{Status: "ok", Version: "test", StartedAt: f.started,
		Process: &runtime.ProcessStats{PID: 100, CPUPercent: 0.2, CPUPeakPercent: 2.5, MemoryBytes: 14 << 20, MemoryPeakBytes: 16 << 20}}, nil
}

func (f *fakeClient) ListControllers(context.Context) ([]runtime.ControllerStatus, error) {
	if f.err != nil {
		return nil, f.err
	}
	return []runtime.ControllerStatus{
		{Name: "ddns", Enabled: true, Phase: runtime.PhaseReady, Details: []byte(`{"ips":{"ipv4":{"address":"198.51.100.20"}}}`)},
		{Name: "selfupdate", Enabled: true, Phase: runtime.PhaseReady},
	}, nil
}

func (f *fakeClient) GetController(context.Context, string) (runtime.ControllerStatus, error) {
	return runtime.ControllerStatus{}, f.err
}

func (f *fakeClient) Reconcile(_ context.Context, name string, _ api.ReconcileRequest) (runtime.ControllerStatus, error) {
	f.reconciled = append(f.reconciled, name)
	return runtime.ControllerStatus{Name: name, Phase: runtime.PhaseReady}, f.err
}

func (f *fakeClient) Events(context.Context, string, int) ([]runtime.Event, error) { return nil, f.err }
func (f *fakeClient) Reload(context.Context) (api.Health, error)                   { return api.Health{}, f.err }
func (f *fakeClient) CheckController(context.Context, string) (runtime.ControllerStatus, error) {
	return runtime.ControllerStatus{}, f.err
}
func (f *fakeClient) ListSecrets(context.Context) ([]secrets.Info, error) { return nil, f.err }
func (f *fakeClient) PutSecret(context.Context, string, string) (secrets.Info, error) {
	return secrets.Info{}, f.err
}
func (f *fakeClient) DeleteSecret(context.Context, string) error { return f.err }
