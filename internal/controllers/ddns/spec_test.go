package ddns

import (
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

func TestDefaultSpecValid(t *testing.T) {
	if err := DefaultSpec().Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestConfigureYAML(t *testing.T) {
	src := `
interval: 10m
ipv4: true
ipv6: true
records:
  - zone: Example.com
    name: home.example.com.
  - zone: example.com
    name: v4only.example.com
    type: a
    create: true
sources:
  quorum: 3
`
	var node yaml.Node
	if err := yaml.Unmarshal([]byte(src), &node); err != nil {
		t.Fatal(err)
	}
	c := newController(testDeps(t, nil), options{})
	if err := c.Configure(func(v any) error { return node.Decode(v) }); err != nil {
		t.Fatal(err)
	}
	s, _ := c.snapshot()
	if s.Interval != 10*time.Minute || len(s.Sources.IPv4) != 4 || s.Sources.Quorum != 3 {
		t.Fatalf("spec %+v", s)
	}
	recs := s.expand()
	if len(recs) != 3 || recs[0].key() != "home.example.com A" || recs[1].key() != "home.example.com AAAA" || recs[2].key() != "v4only.example.com A" {
		t.Fatalf("expand %+v", recs)
	}
	if c.ResyncInterval() != 10*time.Minute {
		t.Fatal("resync")
	}
}

func TestValidateRejects(t *testing.T) {
	mod := func(f func(*Spec)) Spec { s := DefaultSpec(); f(&s); return s }
	rec := func(r RecordSpec) func(*Spec) { return func(s *Spec) { s.Records = []RecordSpec{r} } }
	cases := map[string]Spec{
		"short interval":  mod(func(s *Spec) { s.Interval = 30 * time.Second }),
		"no family":       mod(func(s *Spec) { s.IPv4 = false }),
		"quorum 0":        mod(func(s *Spec) { s.Sources.Quorum = 0 }),
		"quorum too big":  mod(func(s *Spec) { s.Sources.Quorum = 5 }),
		"http source":     mod(func(s *Spec) { s.Sources.IPv4[0] = "http://example.com" }),
		"bad source":      mod(func(s *Spec) { s.Sources.IPv4[0] = "nonsense" }),
		"outside zone":    mod(rec(RecordSpec{Zone: "example.com", Name: "home.example.org"})),
		"bad type":        mod(rec(RecordSpec{Zone: "example.com", Name: "a.example.com", Type: "CNAME"})),
		"AAAA without v6": mod(rec(RecordSpec{Zone: "example.com", Name: "a.example.com", Type: "AAAA"})),
		"bad ttl":         mod(rec(RecordSpec{Zone: "example.com", Name: "a.example.com", TTL: 5})),
		"empty zone":      mod(rec(RecordSpec{Name: "a.example.com"})),
		"duplicate": mod(func(s *Spec) {
			s.Records = []RecordSpec{{Zone: "example.com", Name: "a.example.com"}, {Zone: "example.com", Name: "A.example.com", Type: "A"}}
		}),
	}
	for name, s := range cases {
		if err := s.Validate(); err == nil {
			t.Errorf("%s: want error", name)
		}
	}
}

func TestMatchZone(t *testing.T) {
	cases := []struct {
		name  string
		fqdn  string
		zones []string
		want  string
		ok    bool
	}{
		{"simple", "home.example.com", []string{"example.com", "other.org"}, "example.com", true},
		{"public suffix", "home.example.co.uk", []string{"example.co.uk", "co.uk.example"}, "example.co.uk", true},
		{"delegated sub-zone wins", "home.lab.example.com", []string{"example.com", "lab.example.com"}, "lab.example.com", true},
		{"order independent", "home.lab.example.com", []string{"lab.example.com", "example.com"}, "lab.example.com", true},
		{"parent only", "home.lab.example.com", []string{"example.com"}, "example.com", true},
		{"apex", "example.com", []string{"example.com"}, "example.com", true},
		{"label aligned", "myexample.com", []string{"example.com"}, "", false},
		{"no match", "home.example.org", []string{"example.com", "lab.example.com"}, "", false},
		{"no zones", "home.example.com", nil, "", false},
		{"case", "Home.EXAMPLE.com", []string{"Example.COM"}, "example.com", true},
		{"trailing dots", "home.example.com.", []string{"example.com."}, "example.com", true},
	}
	for _, c := range cases {
		got, ok := MatchZone(c.fqdn, c.zones)
		if got != c.want || ok != c.ok {
			t.Errorf("%s: MatchZone(%q, %v) = %q, %v; want %q, %v", c.name, c.fqdn, c.zones, got, ok, c.want, c.ok)
		}
	}
}
