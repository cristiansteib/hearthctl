package resources_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/cristiansteib/hearthctl/internal/config"
	_ "github.com/cristiansteib/hearthctl/internal/controllers/ddns"
	_ "github.com/cristiansteib/hearthctl/internal/controllers/selfupdate"
	"github.com/cristiansteib/hearthctl/internal/resources"
)

const baseConfig = `apiVersion: hearthctl/v1
daemon:
  logLevel: info
controllers:
  # ddns comment survives
  ddns:
    enabled: false
    spec:
      interval: 5m # resync
      ipv4: true
      ipv6: false
      records:
        # home record
        - zone: example.com
          name: home.example.com
          type: A
          proxied: false
          create: false
  selfupdate:
    enabled: true
    spec:
      interval: 24h
      auto: true
`

func newStore(t *testing.T, cfg string) (resources.Store, string) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "config.yaml")
	if cfg != "" {
		if err := os.WriteFile(p, []byte(cfg), 0o660); err != nil {
			t.Fatal(err)
		}
	}
	st := resources.NewStore(resources.StoreOptions{
		ConfigPath: p,
		ZoneNames:  func(context.Context) ([]string, error) { return []string{"example.com", "lab.example.com"}, nil },
	})
	return st, p
}

func decode(t *testing.T, y string) []resources.Object {
	t.Helper()
	objs, err := resources.DecodeObjects(strings.NewReader(y))
	if err != nil {
		t.Fatal(err)
	}
	return objs
}

func read(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestListGetKinds(t *testing.T) {
	st, _ := newStore(t, baseConfig)
	ctx := context.Background()
	for _, n := range []string{"rec", "DNSRecords", "dnsrecord", "ctl", "ev", "sec", "Controller"} {
		if _, ok := st.Kind(n); !ok {
			t.Errorf("kind %q not resolved", n)
		}
	}
	if _, err := st.List(ctx, "pods"); !errors.Is(err, resources.ErrUnknownKind) {
		t.Errorf("unknown kind: %v", err)
	}
	recs, err := st.List(ctx, "rec")
	if err != nil || len(recs) != 1 {
		t.Fatalf("records: %v %v", recs, err)
	}
	r := recs[0]
	if r.Metadata.Name != "home.example.com" || r.Metadata.Owner != "ddns" || r.Status != nil ||
		resources.SpecValue(r, "zone") != "example.com" || r.Metadata.ResourceVersion == "" {
		t.Errorf("record: %+v", r)
	}
	if m, ok := r.SpecJSON.(map[string]any); !ok || m["type"] != "A" {
		t.Errorf("SpecJSON: %#v", r.SpecJSON)
	}
	ctl, err := st.Get(ctx, "ctl", "ddns")
	if err != nil {
		t.Fatal(err)
	}
	if resources.SpecValue(ctl, "settings", "interval") != "5m" || resources.SpecValue(ctl, "settings", "records") != "" {
		t.Errorf("ddns settings: %s", mustYAML(t, ctl))
	}
	if strings.Contains(mustYAML(t, ctl), "records") {
		t.Errorf("ddns settings must exclude records:\n%s", mustYAML(t, ctl))
	}
	if _, err := st.Get(ctx, "rec", "HOME.example.com."); err != nil {
		t.Errorf("normalized get: %v", err)
	}
	if _, err := st.Get(ctx, "rec", "nope.example.com"); !errors.Is(err, resources.ErrNotFound) {
		t.Errorf("not found: %v", err)
	}
}

func mustYAML(t *testing.T, o resources.Object) string {
	b, err := resources.ObjectYAML(o)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestApplyCreateUpdateUnchangedDryRunDelete(t *testing.T) {
	st, p := newStore(t, baseConfig)
	ctx := context.Background()

	// get -o yaml round trip through apply = unchanged, nothing written.
	all, _ := st.List(ctx, "rec")
	ctls, _ := st.List(ctx, "ctl")
	var buf bytes.Buffer
	if err := resources.EncodeYAML(&buf, append(all, ctls...)...); err != nil {
		t.Fatal(err)
	}
	before := read(t, p)
	res, err := st.Apply(ctx, decode(t, buf.String()), false)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range res {
		if r.Action != resources.ActionUnchanged {
			t.Errorf("round trip: %+v", r)
		}
	}
	if read(t, p) != before {
		t.Error("unchanged apply rewrote the file")
	}

	// Create with zone discovery (longest zone wins), dry run first.
	add := `apiVersion: hearthctl/v1
kind: DNSRecord
metadata: {name: nas.lab.example.com}
spec: {type: A, ttl: 300}
`
	res, err = st.Apply(ctx, decode(t, add), true)
	if err != nil || res[0].Action != resources.ActionCreated || !res[0].DryRun {
		t.Fatalf("dry-run create: %+v %v", res, err)
	}
	if read(t, p) != before {
		t.Error("dry run wrote the file")
	}
	res, err = st.Apply(ctx, decode(t, add), false)
	if err != nil || res[0].Action != resources.ActionCreated {
		t.Fatalf("create: %+v %v", res, err)
	}
	got, err := st.Get(ctx, "rec", "nas.lab.example.com")
	if err != nil || resources.SpecValue(got, "zone") != "lab.example.com" || resources.SpecValue(got, "ttl") != "300" {
		t.Fatalf("created: %+v %v", got, err)
	}
	// Update, comments preserved.
	upd := `apiVersion: hearthctl/v1
kind: DNSRecord
metadata: {name: home.example.com}
spec: {type: A, ttl: 120, proxied: false, create: true}
`
	res, err = st.Apply(ctx, decode(t, upd), false)
	if err != nil || res[0].Action != resources.ActionConfigured {
		t.Fatalf("update: %+v %v", res, err)
	}
	cfg := read(t, p)
	for _, c := range []string{"# ddns comment survives", "# resync", "# home record", "ttl: 120", "create: true"} {
		if !strings.Contains(cfg, c) {
			t.Errorf("config lacks %q:\n%s", c, cfg)
		}
	}
	// Explicit AAAA next to the A record gets the /AAAA name.
	enableV6 := `apiVersion: hearthctl/v1
kind: Controller
metadata: {name: ddns}
spec: {settings: {interval: 5m, ipv4: true, ipv6: true}}
---
apiVersion: hearthctl/v1
kind: DNSRecord
metadata: {name: home.example.com/AAAA}
spec: {}
`
	if _, err := st.Apply(ctx, decode(t, enableV6), false); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Get(ctx, "rec", "home.example.com/AAAA"); err != nil {
		t.Fatalf("AAAA: %v\n%s", err, read(t, p))
	}

	// Delete: dry run, then for real.
	dr, err := st.Delete(ctx, "rec", "nas.lab.example.com", true)
	if err != nil || dr.Action != resources.ActionDeleted || !strings.Contains(dr.Message, "stays in Cloudflare") {
		t.Fatalf("dry delete: %+v %v", dr, err)
	}
	if _, err := st.Get(ctx, "rec", "nas.lab.example.com"); err != nil {
		t.Fatal("dry-run delete removed the record")
	}
	if _, err := st.Delete(ctx, "rec", "nas.lab.example.com", false); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Get(ctx, "rec", "nas.lab.example.com"); !errors.Is(err, resources.ErrNotFound) {
		t.Fatalf("still there: %v", err)
	}
	if _, err := st.Delete(ctx, "ctl", "ddns", false); !errors.Is(err, resources.ErrInvalid) {
		t.Errorf("controller delete: %v", err)
	}
	if _, err := st.Delete(ctx, "ev", "x", false); !errors.Is(err, resources.ErrReadOnly) {
		t.Errorf("event delete: %v", err)
	}
}

func TestApplyRejectsBadInput(t *testing.T) {
	st, p := newStore(t, baseConfig)
	ctx := context.Background()
	before := read(t, p)
	for name, y := range map[string]string{
		"unknown spec field":     "apiVersion: hearthctl/v1\nkind: DNSRecord\nmetadata: {name: home.example.com}\nspec: {tll: 300}\n",
		"unknown top field":      "apiVersion: hearthctl/v1\nkind: DNSRecord\nmetadata: {name: home.example.com}\nspek: {}\n",
		"unknown metadata field": "apiVersion: hearthctl/v1\nkind: DNSRecord\nmetadata: {name: home.example.com, nmae: x}\n",
		"unknown settings field": "apiVersion: hearthctl/v1\nkind: Controller\nmetadata: {name: ddns}\nspec: {settings: {intervall: 5m}}\n",
		"records in settings":    "apiVersion: hearthctl/v1\nkind: Controller\nmetadata: {name: ddns}\nspec: {settings: {records: []}}\n",
		"bad ttl":                "apiVersion: hearthctl/v1\nkind: DNSRecord\nmetadata: {name: home.example.com}\nspec: {zone: example.com, ttl: 5}\n",
		"name outside zone":      "apiVersion: hearthctl/v1\nkind: DNSRecord\nmetadata: {name: home.other.org}\nspec: {zone: example.com}\n",
		"wrong apiVersion":       "apiVersion: v1\nkind: DNSRecord\nmetadata: {name: home.example.com}\n",
	} {
		objs, err := resources.DecodeObjects(strings.NewReader(y))
		if err == nil {
			_, err = st.Apply(ctx, objs, false)
		}
		if !errors.Is(err, resources.ErrInvalid) {
			t.Errorf("%s: want ErrInvalid, got %v", name, err)
		}
		if name == "unknown spec field" && !strings.Contains(err.Error(), "spec.tll") {
			t.Errorf("field path missing: %v", err)
		}
		if name == "unknown settings field" && !strings.Contains(err.Error(), "spec.settings.intervall") {
			t.Errorf("settings path missing: %v", err)
		}
	}
	if _, err := st.Apply(ctx, decode(t, "apiVersion: hearthctl/v1\nkind: Event\nmetadata: {name: x}\n"), false); !errors.Is(err, resources.ErrReadOnly) {
		t.Errorf("read-only: %v", err)
	}
	if read(t, p) != before {
		t.Error("a rejected apply wrote the config")
	}
}

func TestControllerApply(t *testing.T) {
	st, p := newStore(t, baseConfig)
	ctx := context.Background()
	y := "apiVersion: hearthctl/v1\nkind: Controller\nmetadata: {name: ddns}\nspec: {enabled: true, dryRun: true}\n"
	res, err := st.Apply(ctx, decode(t, y), false)
	if err != nil || res[0].Action != resources.ActionConfigured {
		t.Fatalf("%+v %v", res, err)
	}
	cfg, _ := config.Load(p)
	if cc := cfg.Controller("ddns"); !cc.Enabled || !cc.DryRun {
		t.Errorf("not applied: %+v", cc)
	}
	// Settings replace; records stay.
	y = "apiVersion: hearthctl/v1\nkind: Controller\nmetadata: {name: ddns}\nspec: {settings: {interval: 10m, ipv4: true}}\n"
	if _, err := st.Apply(ctx, decode(t, y), false); err != nil {
		t.Fatal(err)
	}
	out := read(t, p)
	if !strings.Contains(out, "interval: 10m # resync") || !strings.Contains(out, "home.example.com") || strings.Contains(out, "ipv6") {
		t.Errorf("settings apply:\n%s", out)
	}
	// Invalid settings for an enabled controller are refused.
	y = "apiVersion: hearthctl/v1\nkind: Controller\nmetadata: {name: selfupdate}\nspec: {settings: {interval: 1m}}\n"
	if _, err := st.Apply(ctx, decode(t, y), false); !errors.Is(err, resources.ErrInvalid) {
		t.Errorf("selfupdate interval 1m: %v", err)
	}
	if _, err := st.Apply(ctx, decode(t, "apiVersion: hearthctl/v1\nkind: Controller\nmetadata: {name: backups}\nspec: {}\n"), false); !errors.Is(err, resources.ErrNotFound) {
		t.Errorf("unknown controller: %v", err)
	}
}

// ---- ACID ----

// Atomicity: object 2 is invalid, so object 1 is not written either.
func TestApplyAtomic(t *testing.T) {
	st, p := newStore(t, baseConfig)
	before := read(t, p)
	y := `apiVersion: hearthctl/v1
kind: DNSRecord
metadata: {name: a.example.com}
spec: {zone: example.com}
---
apiVersion: hearthctl/v1
kind: DNSRecord
metadata: {name: b.example.com}
spec: {zone: example.com, ttl: 7}
`
	if _, err := st.Apply(context.Background(), decode(t, y), false); !errors.Is(err, resources.ErrInvalid) {
		t.Fatalf("want invalid, got %v", err)
	}
	if read(t, p) != before {
		t.Fatal("first object was written although the second was invalid")
	}
}

// Consistency + durability: a validation error never replaces the config
// and leaves no temp file behind.
func TestRejectedApplyLeavesNoTempFile(t *testing.T) {
	st, p := newStore(t, baseConfig)
	y := "apiVersion: hearthctl/v1\nkind: Controller\nmetadata: {name: ddns}\nspec: {enabled: true, settings: {interval: 10s, ipv4: true}}\n"
	if _, err := st.Apply(context.Background(), decode(t, y), false); !errors.Is(err, resources.ErrInvalid) {
		t.Fatalf("want invalid, got %v", err)
	}
	if read(t, p) != baseConfig {
		t.Fatal("config replaced")
	}
	ents, _ := os.ReadDir(filepath.Dir(p))
	for _, e := range ents {
		if strings.Contains(e.Name(), ".tmp-") {
			t.Errorf("temp file left: %s", e.Name())
		}
	}
}

// Optimistic concurrency: read at v1, someone else changes it, apply v1 → conflict.
func TestApplyConflict(t *testing.T) {
	st, p := newStore(t, baseConfig)
	ctx := context.Background()
	mine, err := st.Get(ctx, "rec", "home.example.com")
	if err != nil {
		t.Fatal(err)
	}
	other := "apiVersion: hearthctl/v1\nkind: DNSRecord\nmetadata: {name: home.example.com}\nspec: {zone: example.com, type: A, ttl: 600}\n"
	if _, err := st.Apply(ctx, decode(t, other), false); err != nil {
		t.Fatal(err)
	}
	after := read(t, p)
	b := mustYAML(t, mine)
	b = strings.Replace(b, "create: false", "create: true", 1)
	objs := decode(t, b)
	if objs[0].Metadata.ResourceVersion == "" {
		t.Fatal("resourceVersion not round-tripped")
	}
	if _, err := st.Apply(ctx, objs, false); !errors.Is(err, resources.ErrConflict) {
		t.Fatalf("want conflict, got %v", err)
	}
	if read(t, p) != after {
		t.Fatal("conflicting apply wrote")
	}
	// A fresh read applies fine; without resourceVersion last writer wins.
	fresh, _ := st.Get(ctx, "rec", "home.example.com")
	if fresh.Metadata.ResourceVersion == mine.Metadata.ResourceVersion {
		t.Fatal("resourceVersion did not change")
	}
	objs[0].Metadata.ResourceVersion = ""
	if _, err := st.Apply(ctx, objs, false); err != nil {
		t.Fatal(err)
	}
	// Delete precondition.
	vd := st.(resources.VersionedDeleter)
	if _, err := vd.DeleteVersion(ctx, "rec", "home.example.com", fresh.Metadata.ResourceVersion, false); !errors.Is(err, resources.ErrConflict) {
		t.Fatalf("stale delete: %v", err)
	}
	cur, _ := st.Get(ctx, "rec", "home.example.com")
	if _, err := vd.DeleteVersion(ctx, "rec", "home.example.com", cur.Metadata.ResourceVersion, false); err != nil {
		t.Fatal(err)
	}
	// Re-creating something read before it was deleted is a conflict.
	if _, err := st.Apply(ctx, decode(t, mustYAML(t, cur)), false); !errors.Is(err, resources.ErrConflict) {
		t.Fatalf("apply of a deleted object with resourceVersion: %v", err)
	}
}

// Isolation: concurrent appliers serialize; every record lands.
func TestConcurrentApplies(t *testing.T) {
	st, p := newStore(t, baseConfig)
	var wg sync.WaitGroup
	errs := make(chan error, 20)
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			y := fmt.Sprintf("apiVersion: hearthctl/v1\nkind: DNSRecord\nmetadata: {name: r%d.example.com}\nspec: {zone: example.com}\n", i)
			objs, _ := resources.DecodeObjects(strings.NewReader(y))
			if _, err := st.Apply(context.Background(), objs, false); err != nil {
				errs <- err
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	recs, _ := st.List(context.Background(), "rec")
	if len(recs) != 21 {
		t.Fatalf("want 21 records, got %d\n%s", len(recs), read(t, p))
	}
	// Two writers with the same resourceVersion: exactly one wins.
	cur, _ := st.Get(context.Background(), "rec", "r1.example.com")
	var ok, conflict int
	var mu sync.Mutex
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(ttl int) {
			defer wg.Done()
			o := cur
			n, _ := resources.SpecNode(map[string]any{"zone": "example.com", "ttl": ttl})
			o.Spec = n
			_, err := st.Apply(context.Background(), []resources.Object{o}, false)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				ok++
			case errors.Is(err, resources.ErrConflict):
				conflict++
			default:
				t.Error(err)
			}
		}(300 + i)
	}
	wg.Wait()
	if ok != 1 || conflict != 1 {
		t.Fatalf("ok=%d conflict=%d", ok, conflict)
	}
}

func TestCodecMultiDocAndList(t *testing.T) {
	objs := decode(t, `
---
apiVersion: hearthctl/v1
kind: List
items:
  - {apiVersion: hearthctl/v1, kind: DNSRecord, metadata: {name: a.example.com}, spec: {zone: example.com}}
---
{"apiVersion":"hearthctl/v1","kind":"DNSRecord","metadata":{"name":"b.example.com"},"spec":{"zone":"example.com"},"status":{"inSync":true}}
`)
	if len(objs) != 2 || objs[1].Metadata.Name != "b.example.com" {
		t.Fatalf("%+v", objs)
	}
	var buf bytes.Buffer
	if err := resources.EncodeYAML(&buf, objs...); err != nil || strings.Count(buf.String(), "---") != 1 {
		t.Fatalf("multi-doc: %q %v", buf.String(), err)
	}
}

// Durability: a write is an atomic replace (temp file, fsync, rename, dir
// fsync in safefs.WriteFile): the config gets a new inode, keeps its mode,
// and readers never see a partial file.
func TestApplyReplacesAtomically(t *testing.T) {
	st, p := newStore(t, baseConfig)
	if err := os.Chmod(p, 0o640); err != nil {
		t.Fatal(err)
	}
	before, _ := os.Stat(p)
	y := "apiVersion: hearthctl/v1\nkind: DNSRecord\nmetadata: {name: x.example.com}\nspec: {zone: example.com}\n"
	if _, err := st.Apply(context.Background(), decode(t, y), false); err != nil {
		t.Fatal(err)
	}
	after, _ := os.Stat(p)
	if os.SameFile(before, after) {
		t.Error("config was rewritten in place, not replaced by rename")
	}
	if after.Mode().Perm() != 0o640 {
		t.Errorf("mode %v not kept", after.Mode())
	}
	if _, err := config.Load(p); err != nil {
		t.Fatal(err)
	}
}
