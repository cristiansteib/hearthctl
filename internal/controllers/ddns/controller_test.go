package ddns

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cristiansteib/hearthctl/internal/providers/cloudflare"
	"github.com/cristiansteib/hearthctl/internal/runtime"
	"github.com/cristiansteib/hearthctl/internal/secrets"
)

const (
	testToken = "tok-123"
	publicIP  = "203.0.114.5"
)

// ---- fakes ----

type fakeSecrets struct{ m map[string][]byte }

func (f *fakeSecrets) Get(n string) ([]byte, error) {
	if v, ok := f.m[n]; ok {
		return v, nil
	}
	return nil, secrets.ErrNotFound
}
func (f *fakeSecrets) Put(n string, v []byte) error { f.m[n] = v; return nil }
func (f *fakeSecrets) Delete(n string) error        { delete(f.m, n); return nil }
func (f *fakeSecrets) Stat(string) (secrets.Info, error) {
	return secrets.Info{}, errors.New("unused")
}
func (f *fakeSecrets) List() ([]secrets.Info, error) { return nil, nil }

type fakeStatus struct {
	mu      sync.Mutex
	conds   map[string]runtime.Condition
	details Details
	events  []runtime.Event
}

func (s *fakeStatus) SetCondition(c runtime.Condition) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.conds[c.Type] = c
}

func (s *fakeStatus) SetDetails(v any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, _ := json.Marshal(v) // exercise JSON-marshalability
	s.details = Details{}
	_ = json.Unmarshal(b, &s.details)
}

func (s *fakeStatus) Event(k runtime.EventKind, reason, msg string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, runtime.Event{Kind: k, Reason: reason, Message: msg})
}

func (s *fakeStatus) cond(t string) runtime.Condition {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.conds[t]
}

func (s *fakeStatus) hasEvent(reason string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range s.events {
		if e.Reason == reason {
			return true
		}
	}
	return false
}

type fakeCF struct {
	mu       sync.Mutex
	zones    map[string]string // name -> id
	records  map[string]cloudflare.DNSRecord
	zoneOf   map[string]string // record id -> zone id
	nextID   int
	authFail bool
	dupZone  bool   // /zones returns two active zones per name
	forbid   string // list on this zone id returns 403
	calls    map[string]int
}

func newFakeCF() *fakeCF {
	return &fakeCF{
		zones:   map[string]string{"example.com": "zone1"},
		records: map[string]cloudflare.DNSRecord{},
		zoneOf:  map[string]string{},
		calls:   map[string]int{},
	}
}

func (f *fakeCF) add(zoneID string, r cloudflare.DNSRecord) {
	f.nextID++
	r.ID = fmt.Sprintf("rec%d", f.nextID)
	f.records[r.ID] = r
	f.zoneOf[r.ID] = zoneID
}

func (f *fakeCF) count(k string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[k]
}

func writeOK(w http.ResponseWriter, v any) {
	_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "result": v,
		"result_info": map[string]int{"page": 1, "total_pages": 1}})
}

func writeErr(w http.ResponseWriter, status, code int) {
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"success": false, "errors": []map[string]any{{"code": code, "message": "fake error"}}})
}

func (f *fakeCF) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /zones", func(w http.ResponseWriter, r *http.Request) {
		f.calls["zones"]++
		var out []cloudflare.Zone
		if id, ok := f.zones[r.URL.Query().Get("name")]; ok {
			out = append(out, cloudflare.Zone{ID: id, Name: r.URL.Query().Get("name"), Status: "active"})
			if f.dupZone {
				out = append(out, cloudflare.Zone{ID: "other-account", Name: r.URL.Query().Get("name"), Status: "active"})
			}
		}
		writeOK(w, out)
	})
	mux.HandleFunc("GET /zones/{zone}/dns_records", func(w http.ResponseWriter, r *http.Request) {
		f.calls["list"]++
		if f.forbid != "" && r.PathValue("zone") == f.forbid {
			writeErr(w, 403, 9109)
			return
		}
		if !f.zoneExists(r.PathValue("zone")) {
			writeErr(w, 404, 7003)
			return
		}
		out := []cloudflare.DNSRecord{}
		for id, rec := range f.records {
			if f.zoneOf[id] == r.PathValue("zone") && rec.Name == r.URL.Query().Get("name") && rec.Type == r.URL.Query().Get("type") {
				out = append(out, rec)
			}
		}
		writeOK(w, out)
	})
	mux.HandleFunc("POST /zones/{zone}/dns_records", func(w http.ResponseWriter, r *http.Request) {
		f.calls["create"]++
		var rec cloudflare.DNSRecord
		_ = json.NewDecoder(r.Body).Decode(&rec)
		f.add(r.PathValue("zone"), rec)
		writeOK(w, f.records[fmt.Sprintf("rec%d", f.nextID)])
	})
	mux.HandleFunc("GET /zones/{zone}/dns_records/{id}", func(w http.ResponseWriter, r *http.Request) {
		f.calls["get"]++
		rec, ok := f.records[r.PathValue("id")]
		if !ok {
			writeErr(w, 404, 81044)
			return
		}
		writeOK(w, rec)
	})
	mux.HandleFunc("PATCH /zones/{zone}/dns_records/{id}", func(w http.ResponseWriter, r *http.Request) {
		f.calls["patch"]++
		rec, ok := f.records[r.PathValue("id")]
		if !ok {
			writeErr(w, 404, 81044)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if len(body) != 1 {
			writeErr(w, 400, 9000)
			return
		}
		rec.Content = body["content"].(string)
		f.records[rec.ID] = rec
		writeOK(w, rec)
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.authFail || r.Header.Get("Authorization") != "Bearer "+testToken {
			f.calls["auth-fail"]++
			writeErr(w, 401, 10000)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func (f *fakeCF) zoneExists(id string) bool {
	for _, z := range f.zones {
		if z == id {
			return true
		}
	}
	return false
}

func (f *fakeCF) writes() int { return f.count("create") + f.count("patch") }

// ---- harness ----

type harness struct {
	c      *controller
	cf     *fakeCF
	status *fakeStatus
	now    time.Time
}

func testDeps(t *testing.T, st *fakeStatus) runtime.Deps {
	if st == nil {
		st = &fakeStatus{conds: map[string]runtime.Condition{}}
	}
	return runtime.Deps{
		Status:   st,
		Secrets:  &fakeSecrets{m: map[string][]byte{secrets.CloudflareToken: []byte(testToken + "\n")}},
		StateDir: t.TempDir(),
	}
}

func newHarness(t *testing.T, dryRun bool, records ...RecordSpec) *harness {
	t.Helper()
	h := &harness{cf: newFakeCF(), status: &fakeStatus{conds: map[string]runtime.Condition{}}, now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	srv := httptest.NewServer(h.cf.handler())
	t.Cleanup(srv.Close)

	deps := testDeps(t, h.status)
	deps.DryRun = dryRun
	h.c = newController(deps, options{
		cfBaseURL: srv.URL,
		observer:  testObserver(""),
		now:       func() time.Time { return h.now },
	})
	ip := ipServer(t, publicIP)
	spec := DefaultSpec()
	spec.Records = records
	spec.Sources.IPv4 = []string{ip + "/a", ip + "/b"}
	h.setSpec(t, spec)
	return h
}

func (h *harness) setSpec(t *testing.T, s Spec) {
	t.Helper()
	b, _ := json.Marshal(s)
	if err := h.c.Configure(func(v any) error { return json.Unmarshal(b, v) }); err != nil {
		t.Fatal(err)
	}
}

func (h *harness) reconcile() error {
	_, err := h.c.Reconcile(context.Background(), runtime.Request{Key: runtime.DefaultKey})
	return err
}

func (h *harness) reconcileReason(reason string) error {
	_, err := h.c.Reconcile(context.Background(), runtime.Request{Key: runtime.DefaultKey, Reason: reason})
	return err
}

func (h *harness) wantCond(t *testing.T, typ string, s runtime.ConditionStatus, reason string) {
	t.Helper()
	c := h.status.cond(typ)
	if c.Status != s || c.Reason != reason {
		t.Fatalf("%s = %s/%s (%s), want %s/%s", typ, c.Status, c.Reason, c.Message, s, reason)
	}
}

func wantReason(t *testing.T, err error, reason string) {
	t.Helper()
	var re *ReconcileError
	if !errors.As(err, &re) || re.Reason != reason || !strings.HasPrefix(err.Error(), reason+": ") {
		t.Fatalf("want %s error, got %v", reason, err)
	}
}

var homeA = RecordSpec{Zone: "example.com", Name: "home.example.com", Type: "A"}

// ---- tests ----

func TestReconcileInSyncAndFastPath(t *testing.T) {
	h := newHarness(t, false, homeA)
	h.cf.add("zone1", cloudflare.DNSRecord{Name: "home.example.com", Type: "A", Content: publicIP, TTL: 1})

	if err := h.reconcile(); err != nil {
		t.Fatal(err)
	}
	h.wantCond(t, runtime.ConditionReady, runtime.ConditionTrue, ReasonInSync)
	h.wantCond(t, runtime.ConditionDegraded, runtime.ConditionFalse, ReasonInSync)
	if h.cf.writes() != 0 || h.cf.count("list") != 1 {
		t.Fatalf("calls %v", h.cf.calls)
	}
	d := h.status.details
	if len(d.Records) != 1 || !d.Records[0].InSync || d.Records[0].RecordID == "" || d.IPs["ipv4"].Address != publicIP || len(d.IPs["ipv4"].Sources) != 2 {
		t.Fatalf("details %+v", d)
	}
	if d.Zones["example.com"] != "zone1" {
		t.Fatalf("zones %v", d.Zones)
	}
	b, err := os.ReadFile(filepath.Join(h.c.deps.StateDir, cacheFile))
	if err != nil || !strings.Contains(string(b), "zone1") {
		t.Fatalf("cache file: %s %v", b, err)
	}

	// Fast path: no Cloudflare reads within the hour.
	h.now = h.now.Add(10 * time.Minute)
	if err := h.reconcile(); err != nil {
		t.Fatal(err)
	}
	if h.cf.count("list") != 1 || h.cf.count("zones") != 1 || !h.status.details.FastPath {
		t.Fatalf("fast path not taken: %v", h.cf.calls)
	}

	// Hourly full verify.
	h.now = h.now.Add(55 * time.Minute)
	if err := h.reconcile(); err != nil {
		t.Fatal(err)
	}
	if h.cf.count("list") != 2 || h.cf.count("zones") != 1 || h.status.details.FastPath {
		t.Fatalf("full verify not done (zone must come from cache): %v", h.cf.calls)
	}
}

func TestReconcileDriftPatches(t *testing.T) {
	h := newHarness(t, false, homeA)
	h.cf.add("zone1", cloudflare.DNSRecord{Name: "home.example.com", Type: "A", Content: "1.2.3.4", TTL: 300, Proxied: true})

	if err := h.reconcile(); err != nil {
		t.Fatal(err)
	}
	if h.cf.count("patch") != 1 || h.cf.count("get") != 1 || h.cf.count("create") != 0 {
		t.Fatalf("calls %v", h.cf.calls)
	}
	rec := h.cf.records["rec1"]
	if rec.Content != publicIP || rec.TTL != 300 || !rec.Proxied {
		t.Fatalf("record %+v", rec)
	}
	h.wantCond(t, runtime.ConditionReady, runtime.ConditionTrue, ReasonInSync)
	if !h.status.hasEvent("Updated") || h.status.details.Records[0].LastChanged == nil {
		t.Fatalf("events %+v", h.status.events)
	}

	// Manual edit in the dashboard is caught by the next hourly full verify.
	h.cf.records["rec1"] = cloudflare.DNSRecord{ID: "rec1", Name: "home.example.com", Type: "A", Content: "9.9.9.9"}
	h.now = h.now.Add(2 * time.Hour)
	if err := h.reconcile(); err != nil {
		t.Fatal(err)
	}
	if h.cf.count("patch") != 2 || h.cf.records["rec1"].Content != publicIP {
		t.Fatalf("drift not fixed: %v", h.cf.calls)
	}
}

func TestReconcileRecordMissingNoCreate(t *testing.T) {
	h := newHarness(t, false, homeA)
	err := h.reconcile()
	wantReason(t, err, ReasonRecordMissing)
	if h.cf.writes() != 0 {
		t.Fatalf("calls %v", h.cf.calls)
	}
	h.wantCond(t, runtime.ConditionReady, runtime.ConditionFalse, ReasonRecordMissing)
	h.wantCond(t, runtime.ConditionDegraded, runtime.ConditionTrue, ReasonRecordMissing)
}

func TestReconcileCreate(t *testing.T) {
	r := homeA
	r.Create, r.Proxied = true, true
	h := newHarness(t, false, r)
	if err := h.reconcile(); err != nil {
		t.Fatal(err)
	}
	if h.cf.count("create") != 1 || h.cf.count("get") != 1 {
		t.Fatalf("calls %v", h.cf.calls)
	}
	rec := h.cf.records["rec1"]
	if rec.Content != publicIP || !rec.Proxied || rec.TTL != 1 || rec.Name != "home.example.com" {
		t.Fatalf("created %+v", rec)
	}
	h.wantCond(t, runtime.ConditionReady, runtime.ConditionTrue, ReasonInSync)
	if !h.status.hasEvent("Created") {
		t.Fatal("no Created event")
	}
}

func TestReconcileAmbiguous(t *testing.T) {
	h := newHarness(t, false, homeA)
	h.cf.add("zone1", cloudflare.DNSRecord{Name: "home.example.com", Type: "A", Content: "1.2.3.4"})
	h.cf.add("zone1", cloudflare.DNSRecord{Name: "home.example.com", Type: "A", Content: "5.6.7.8"})
	wantReason(t, h.reconcile(), ReasonAmbiguousRecord)
	if h.cf.writes() != 0 {
		t.Fatalf("calls %v", h.cf.calls)
	}
	h.wantCond(t, runtime.ConditionDegraded, runtime.ConditionTrue, ReasonAmbiguousRecord)
}

func TestReconcileAuthFailed(t *testing.T) {
	h := newHarness(t, false, homeA, RecordSpec{Zone: "example.com", Name: "other.example.com", Type: "A"})
	h.cf.authFail = true
	err := h.reconcile()
	wantReason(t, err, ReasonAuthFailed)
	if !cloudflare.IsAuthError(err) || h.cf.count("auth-fail") != 1 {
		t.Fatalf("err %v calls %v", err, h.cf.calls)
	}
	h.wantCond(t, runtime.ConditionReady, runtime.ConditionFalse, ReasonAuthFailed)
	if c := h.status.cond(runtime.ConditionDegraded); !strings.Contains(c.Message, "hearthctl auth cloudflare") {
		t.Fatalf("hint missing: %q", c.Message)
	}
	if strings.Contains(fmt.Sprint(h.status.conds, h.status.details, h.status.events), testToken) {
		t.Fatal("token leaked into status")
	}
}

func TestReconcileDryRun(t *testing.T) {
	create := RecordSpec{Zone: "example.com", Name: "new.example.com", Type: "A", Create: true}
	h := newHarness(t, true, homeA, create)
	h.cf.add("zone1", cloudflare.DNSRecord{Name: "home.example.com", Type: "A", Content: "1.2.3.4"})
	if err := h.reconcile(); err != nil {
		t.Fatal(err)
	}
	if h.cf.writes() != 0 {
		t.Fatalf("dry-run wrote: %v", h.cf.calls)
	}
	h.wantCond(t, runtime.ConditionReady, runtime.ConditionTrue, ReasonDryRun)
	h.wantCond(t, runtime.ConditionDegraded, runtime.ConditionFalse, ReasonDryRun)
	if !h.status.hasEvent("WouldUpdate") || !h.status.hasEvent("WouldCreate") {
		t.Fatalf("events %+v", h.status.events)
	}
	for _, r := range h.status.details.Records {
		if r.InSync || r.Reason != ReasonDryRun {
			t.Fatalf("record %+v", r)
		}
	}
	// Events are not repeated on every reconcile.
	n := len(h.status.events)
	_ = h.reconcile()
	if len(h.status.events) != n || h.cf.writes() != 0 {
		t.Fatalf("repeated events or writes: %+v", h.status.events)
	}
}

func TestReconcileNoCredentials(t *testing.T) {
	h := newHarness(t, false, homeA)
	delete(h.c.deps.Secrets.(*fakeSecrets).m, secrets.CloudflareToken)
	wantReason(t, h.reconcile(), ReasonNoCredentials)
	h.wantCond(t, runtime.ConditionReady, runtime.ConditionFalse, ReasonNoCredentials)
	if len(h.cf.calls) != 0 {
		t.Fatalf("calls %v", h.cf.calls)
	}
	// Re-auth takes effect without restart.
	h.cf.add("zone1", cloudflare.DNSRecord{Name: "home.example.com", Type: "A", Content: publicIP})
	_ = h.c.deps.Secrets.Put(secrets.CloudflareToken, []byte(testToken))
	if err := h.reconcile(); err != nil {
		t.Fatal(err)
	}
	h.wantCond(t, runtime.ConditionReady, runtime.ConditionTrue, ReasonInSync)
}

func TestReconcileNoQuorumTouchesNothing(t *testing.T) {
	h := newHarness(t, false, homeA)
	s, _ := h.c.snapshot()
	s.Sources.IPv4 = []string{ipServer(t, "203.0.114.5"), ipServer(t, "203.0.114.6")}
	h.setSpec(t, s)
	wantReason(t, h.reconcile(), ReasonNoIPQuorum)
	if len(h.cf.calls) != 0 {
		t.Fatalf("calls %v", h.cf.calls)
	}
}

func TestReconcileNonPublicIP(t *testing.T) {
	h := newHarness(t, false, homeA)
	s, _ := h.c.snapshot()
	cg := ipServer(t, "100.64.3.4")
	s.Sources.IPv4 = []string{cg + "/1", cg + "/2"}
	h.setSpec(t, s)
	err := h.reconcile()
	wantReason(t, err, ReasonNonPublicIP)
	if c := h.status.cond(runtime.ConditionDegraded); !strings.Contains(c.Message, "CGNAT") || !strings.Contains(c.Message, "Tunnel") {
		t.Fatalf("hint: %q", c.Message)
	}
	if h.cf.count("list") != 0 {
		t.Fatalf("calls %v", h.cf.calls)
	}
}

func TestReconcileStaleZoneCache(t *testing.T) {
	h := newHarness(t, false, homeA)
	h.cf.add("zone1", cloudflare.DNSRecord{Name: "home.example.com", Type: "A", Content: publicIP})
	if err := h.c.cache.set("example.com", "stale"); err != nil {
		t.Fatal(err)
	}
	if err := h.reconcile(); err != nil {
		t.Fatal(err)
	}
	if id, _ := h.c.cache.get("example.com"); id != "zone1" || h.cf.count("list") != 2 {
		t.Fatalf("cache %q calls %v", id, h.cf.calls)
	}
}

func TestReconcileAmbiguousZone(t *testing.T) {
	h := newHarness(t, false, homeA)
	h.cf.dupZone = true
	err := h.reconcile()
	wantReason(t, err, ReasonAmbiguousZone)
	if h.cf.writes() != 0 || h.cf.count("list") != 0 {
		t.Fatalf("must not touch records: %v", h.cf.calls)
	}
	if _, ok := h.c.cache.get("example.com"); ok {
		t.Fatal("ambiguous zone must not be cached")
	}
	h.wantCond(t, runtime.ConditionReady, runtime.ConditionFalse, ReasonAmbiguousZone)
}

func TestReconcileAuthErrorInvalidatesZoneCache(t *testing.T) {
	h := newHarness(t, false, homeA)
	h.cf.add("zone1", cloudflare.DNSRecord{Name: "home.example.com", Type: "A", Content: publicIP})
	// Cached ID belongs to the previous account; the new token gets 403 on it.
	if err := h.c.cache.set("example.com", "old-account-zone"); err != nil {
		t.Fatal(err)
	}
	h.cf.forbid = "old-account-zone"
	if err := h.reconcile(); err != nil {
		t.Fatal(err)
	}
	if id, _ := h.c.cache.get("example.com"); id != "zone1" {
		t.Fatalf("cache %q", id)
	}
}

func TestReconcileErrorCarriesRetryAfter(t *testing.T) {
	h := newHarness(t, false, homeA)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "120")
		writeErr(w, 429, 0)
	}))
	t.Cleanup(srv.Close)
	h.c.cf = cloudflare.NewClient("", cloudflare.WithBaseURL(srv.URL), cloudflare.WithHTTPClient(h.c.opts.cfHTTP))
	err := h.reconcile()
	var ra runtime.RetryAfterError
	if !errors.As(err, &ra) || ra.RetryAfter() != 120*time.Second {
		t.Fatalf("RetryAfter not visible through %T: %v", err, err)
	}
}

func TestReconcileCloudflare5xxRetryable(t *testing.T) {
	h := newHarness(t, false, homeA)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { writeErr(w, 503, 0) }))
	t.Cleanup(srv.Close)
	h.c.cf = cloudflare.NewClient("", cloudflare.WithBaseURL(srv.URL), cloudflare.WithHTTPClient(h.c.opts.cfHTTP))
	err := h.reconcile()
	wantReason(t, err, ReasonCloudflareError)
	if !cloudflare.IsRetryable(err) {
		t.Fatalf("want retryable: %v", err)
	}
}

func TestManualAndConfigReasonSkipFastPath(t *testing.T) {
	h := newHarness(t, false, homeA)
	h.cf.add("zone1", cloudflare.DNSRecord{Name: "home.example.com", Type: "A", Content: publicIP, TTL: 1})
	if err := h.reconcile(); err != nil {
		t.Fatal(err)
	}
	for i, reason := range []string{"resync", "manual", "resync", "config", "netlink"} {
		h.now = h.now.Add(time.Minute)
		before := h.cf.count("list")
		if err := h.reconcileReason(reason); err != nil {
			t.Fatal(err)
		}
		full := reason == "manual" || reason == "config"
		if got := h.cf.count("list") - before; (got == 1) != full || h.status.details.FastPath == full {
			t.Fatalf("step %d reason %q: list calls +%d fastPath=%v", i, reason, got, h.status.details.FastPath)
		}
	}
}

func TestReconcileZoneScopedAuthContinuesOtherZones(t *testing.T) {
	a := RecordSpec{Zone: "a.com", Name: "home.a.com", Type: "A"}
	a2 := RecordSpec{Zone: "a.com", Name: "other.a.com", Type: "A"}
	b := RecordSpec{Zone: "b.com", Name: "home.b.com", Type: "A"}
	h := newHarness(t, false, a, a2, b)
	h.cf.zones = map[string]string{"a.com": "zoneA", "b.com": "zoneB"}
	h.cf.forbid = "zoneA"
	h.cf.add("zoneA", cloudflare.DNSRecord{Name: "home.a.com", Type: "A", Content: "1.1.1.1"})
	h.cf.add("zoneB", cloudflare.DNSRecord{Name: "home.b.com", Type: "A", Content: "1.1.1.1"})
	err := h.reconcile()
	wantReason(t, err, ReasonAuthFailed)
	if h.cf.count("patch") != 1 {
		t.Fatalf("b.com not updated: %v", h.cf.calls)
	}
	for _, r := range h.status.details.Records {
		switch r.Zone {
		case "a.com":
			if r.Reason != ReasonAuthFailed || r.InSync {
				t.Fatalf("%s: %+v", r.Name, r)
			}
		case "b.com":
			if r.Reason == ReasonAuthFailed || r.Current != publicIP && r.Desired != publicIP {
				t.Fatalf("%s: %+v", r.Name, r)
			}
		}
	}
	h.wantCond(t, runtime.ConditionReady, runtime.ConditionFalse, ReasonAuthFailed)
}
