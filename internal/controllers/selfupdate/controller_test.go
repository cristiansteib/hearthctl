package selfupdate

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cristiansteib/hearthctl/internal/runtime"
	"github.com/cristiansteib/hearthctl/internal/update"
)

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
	b, _ := json.Marshal(v)
	s.details = Details{}
	_ = json.Unmarshal(b, &s.details)
}

func (s *fakeStatus) Event(k runtime.EventKind, reason, msg string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, runtime.Event{Kind: k, Reason: reason, Message: msg})
}

func (s *fakeStatus) ready() runtime.Condition {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.conds[runtime.ConditionReady]
}

func (s *fakeStatus) count(reason string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, e := range s.events {
		if e.Reason == reason {
			n++
		}
	}
	return n
}

// fakeGitHub serves /repos/o/r/releases{,/latest} with ETag support.
type fakeGitHub struct {
	mu                   sync.Mutex
	latest, pre          string
	requests, notModifed int
}

func (g *fakeGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.requests++
	etag := `"` + g.latest + `"`
	switch r.URL.Path {
	case "/repos/o/r/releases/latest":
		if g.latest == "" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("If-None-Match") == etag {
			g.notModifed++
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", etag)
		fmt.Fprintf(w, `{"tag_name":%q}`, g.latest)
	case "/repos/o/r/releases":
		fmt.Fprintf(w, `[{"tag_name":%q,"prerelease":true},{"tag_name":%q}]`, g.pre, g.latest)
	default:
		http.NotFound(w, r)
	}
}

type env struct {
	c   *controller
	st  *fakeStatus
	gh  *fakeGitHub
	dir update.Dir // request dir (daemon-owned)
	res update.Dir // root-only result dir
}

func setup(t *testing.T, version string, spec Spec, dry bool) *env {
	t.Helper()
	gh := &fakeGitHub{latest: "v1.2.0", pre: "v1.3.0-rc.1"}
	srv := httptest.NewServer(gh)
	t.Cleanup(srv.Close)
	root := t.TempDir()
	st := &fakeStatus{conds: map[string]runtime.Condition{}}
	stateDir := filepath.Join(root, Name)
	os.MkdirAll(stateDir, 0o700)
	c := newController(runtime.Deps{Status: st, StateDir: stateDir, DryRun: dry}, options{
		apiBase: srv.URL, http: srv.Client(),
		version:   func() string { return version },
		jitter:    func(d time.Duration) time.Duration { return d },
		resultDir: update.Dir(filepath.Join(root, "hearthctl-update")),
	})
	spec.Repo = "o/r"
	if err := c.Configure(func(v any) error { *(v.(*Spec)) = spec; return nil }); err != nil {
		t.Fatal(err)
	}
	return &env{c: c, st: st, gh: gh, dir: update.Dir(filepath.Join(root, "update")), res: update.Dir(filepath.Join(root, "hearthctl-update"))}
}

func (e *env) reconcile(t *testing.T) runtime.Result {
	t.Helper()
	res, err := e.c.Reconcile(context.Background(), runtime.Request{Key: runtime.DefaultKey})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func TestSpec(t *testing.T) {
	if err := DefaultSpec().Validate(); err != nil {
		t.Fatal(err)
	}
	if (Spec{Interval: time.Minute, Repo: "x"}).Validate() == nil {
		t.Fatal("bad spec accepted")
	}
	c := newController(runtime.Deps{}, options{})
	if c.Configure(func(v any) error { v.(*Spec).Interval = time.Minute; return nil }) == nil {
		t.Fatal("short interval accepted")
	}
	if !c.snapshot().Auto || c.ResyncInterval() != DefaultInterval {
		t.Fatalf("defaults %+v", c.snapshot())
	}
}

func TestNewerReleaseRequestsUpdateWithETag(t *testing.T) {
	e := setup(t, "v1.1.0", Spec{Interval: 24 * time.Hour, Auto: true}, false)
	if res := e.reconcile(t); res.RequeueAfter != 24*time.Hour {
		t.Fatalf("requeue %v", res.RequeueAfter)
	}
	req, err := e.dir.ReadRequest()
	if err != nil || req.Version != "v1.2.0" || req.RequestedAt.IsZero() {
		t.Fatalf("request %+v %v", req, err)
	}
	d := e.st.details
	if !d.UpdateAvailable || d.Latest != "v1.2.0" || d.Current != "v1.1.0" || d.Requested != "v1.2.0" || d.LastCheck == nil {
		t.Fatalf("details %+v", d)
	}
	if r := e.st.ready(); r.Status != runtime.ConditionTrue || r.Reason != ReasonUpdateRequested {
		t.Fatalf("ready %+v", r)
	}

	// Second pass: conditional request → 304, no duplicate request/event.
	e.dir.Remove(update.RequestFile)
	e.dir.WriteRequest(update.Request{Version: "v1.2.0", RequestedAt: time.Now()})
	fi1, _ := os.Stat(filepath.Join(string(e.dir), update.RequestFile))
	e.reconcile(t)
	fi2, _ := os.Stat(filepath.Join(string(e.dir), update.RequestFile))
	if e.gh.notModifed != 1 || e.st.details.Latest != "v1.2.0" || e.st.count(ReasonUpdateRequested) != 1 || !fi1.ModTime().Equal(fi2.ModTime()) {
		t.Fatalf("304 path: notModified=%d details=%+v events=%d", e.gh.notModifed, e.st.details, e.st.count(ReasonUpdateRequested))
	}

	// ETag survives a restart (new controller, same StateDir).
	c2 := newController(runtime.Deps{Status: e.st, StateDir: e.c.deps.StateDir}, e.c.opts)
	c2.Configure(func(v any) error { *(v.(*Spec)) = e.c.snapshot(); return nil })
	if _, err := c2.Reconcile(context.Background(), runtime.Request{}); err != nil || e.gh.notModifed != 2 {
		t.Fatalf("after restart: %v notModified=%d", err, e.gh.notModifed)
	}
}

func TestUpToDateAndOlder(t *testing.T) {
	for _, v := range []string{"v1.2.0", "v1.5.0"} {
		e := setup(t, v, DefaultSpec(), false)
		e.reconcile(t)
		if r := e.st.ready(); r.Reason != ReasonUpToDate || e.st.details.UpdateAvailable {
			t.Fatalf("%s: %+v", v, r)
		}
		if _, err := e.dir.ReadRequest(); err == nil {
			t.Fatalf("%s: request written", v)
		}
	}
}

func TestPrerelease(t *testing.T) {
	e := setup(t, "v1.2.0", Spec{Interval: time.Hour, Auto: true, Prerelease: true}, false)
	e.reconcile(t)
	if req, _ := e.dir.ReadRequest(); req.Version != "v1.3.0-rc.1" {
		t.Fatalf("prerelease not picked: %+v", e.st.details)
	}
	e = setup(t, "v1.2.0", Spec{Interval: time.Hour, Auto: true}, false)
	e.reconcile(t)
	if e.st.details.UpdateAvailable {
		t.Fatal("prerelease offered with prerelease=false")
	}
}

func TestBadVersionSkipped(t *testing.T) {
	e := setup(t, "v1.1.0", DefaultSpec(), false)
	e.res.AddBadVersion("v1.2.0", "test", time.Now())
	e.res.WriteResult(update.Result{Version: "v1.2.0", Error: "health: timeout"})
	// Results in the daemon's own (writable) update dir are ignored.
	e.dir.WriteResult(update.Result{Version: "v1.2.0", Success: true})
	e.reconcile(t)
	e.reconcile(t)
	if _, err := e.dir.ReadRequest(); err == nil {
		t.Fatal("bad version requested")
	}
	if r := e.st.ready(); r.Reason != ReasonBadVersion || e.st.count("SkippedBadVersion") != 1 {
		t.Fatalf("%+v events=%d", r, e.st.count("SkippedBadVersion"))
	}
	if dg := e.st.conds[runtime.ConditionDegraded]; dg.Status != runtime.ConditionTrue || dg.Reason != ReasonUpdateFailed {
		t.Fatalf("degraded %+v", dg)
	}
	if d := e.st.details; d.LastUpdateResult == nil || len(d.BadVersions) != 1 {
		t.Fatalf("details %+v", d)
	}
}

func TestStaleRequestIsRewritten(t *testing.T) {
	e := setup(t, "v1.1.0", DefaultSpec(), false)
	old := time.Now().Add(-2 * time.Hour).UTC()
	e.dir.WriteRequest(update.Request{Version: "v1.2.0", RequestedAt: old})
	e.reconcile(t)
	req, _ := e.dir.ReadRequest()
	if !req.RequestedAt.After(old.Add(time.Hour)) {
		t.Fatalf("request not rewritten: %+v", req)
	}
	dg := e.st.conds[runtime.ConditionDegraded]
	if dg.Status != runtime.ConditionTrue || dg.Reason != ReasonUpdateNotApplied || !strings.Contains(dg.Message, "systemctl status hearthctl-update.path") {
		t.Fatalf("degraded %+v", dg)
	}
	if e.st.count(ReasonUpdateNotApplied) != 1 {
		t.Fatal("no event")
	}
	// Fresh now: no rewrite, not degraded.
	fi1, _ := os.Stat(filepath.Join(string(e.dir), update.RequestFile))
	e.reconcile(t)
	fi2, _ := os.Stat(filepath.Join(string(e.dir), update.RequestFile))
	if !fi1.ModTime().Equal(fi2.ModTime()) || e.st.conds[runtime.ConditionDegraded].Status != runtime.ConditionFalse {
		t.Fatalf("fresh request rewritten or still degraded: %+v", e.st.conds[runtime.ConditionDegraded])
	}
	// Old request but a result for that version exists: the helper ran; leave it.
	e.dir.WriteRequest(update.Request{Version: "v1.2.0", RequestedAt: old})
	e.res.WriteResult(update.Result{Version: "v1.2.0", Success: true})
	e.reconcile(t)
	if req, _ := e.dir.ReadRequest(); !req.RequestedAt.Equal(old) {
		t.Fatalf("rewritten although a result exists: %+v", req)
	}
}

func TestManualAndDryRunDoNotRequest(t *testing.T) {
	e := setup(t, "v1.1.0", Spec{Interval: time.Hour, Auto: false}, false)
	e.reconcile(t)
	if r := e.st.ready(); r.Reason != ReasonUpdateAvailable || !strings.Contains(r.Message, "self-update") {
		t.Fatalf("%+v", r)
	}
	e2 := setup(t, "v1.1.0", DefaultSpec(), true)
	e2.reconcile(t)
	if r := e2.st.ready(); r.Reason != ReasonDryRun {
		t.Fatalf("%+v", r)
	}
	for _, x := range []*env{e, e2} {
		if _, err := x.dir.ReadRequest(); err == nil {
			t.Fatal("request written")
		}
	}
}

func TestDevBuildNoRequests(t *testing.T) {
	e := setup(t, "abc123-dirty", DefaultSpec(), false)
	e.reconcile(t)
	if r := e.st.ready(); r.Status != runtime.ConditionTrue || r.Reason != ReasonDevBuild || !e.st.details.DevBuild {
		t.Fatalf("%+v", r)
	}
	if e.gh.requests != 0 {
		t.Fatalf("dev build hit the API %d times", e.gh.requests)
	}
}

func TestNoReleaseAndErrors(t *testing.T) {
	e := setup(t, "v1.0.0", DefaultSpec(), false)
	e.gh.latest = ""
	e.reconcile(t)
	if r := e.st.ready(); r.Reason != ReasonNoRelease {
		t.Fatalf("%+v", r)
	}
	e = setup(t, "v1.0.0", DefaultSpec(), false)
	e.c.opts.apiBase = "http://127.0.0.1:1"
	if _, err := e.c.Reconcile(context.Background(), runtime.Request{}); err == nil {
		t.Fatal("expected error")
	}
	if r := e.st.ready(); r.Status != runtime.ConditionFalse || r.Reason != ReasonCheckFailed {
		t.Fatalf("%+v", r)
	}
}

func TestRegistered(t *testing.T) {
	if _, ok := runtime.Registered()[Name]; !ok {
		t.Fatal("not registered")
	}
}

func TestUnitRefreshRequestedAfterSettling(t *testing.T) {
	e := setup(t, "v1.2.0", DefaultSpec(), false)
	units := t.TempDir()
	e.c.opts.unitDir = units
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	e.c.opts.now = func() time.Time { return now }
	e.c.started = now

	// Units match (or are not installed): nothing to ask.
	e.reconcile(t)
	if _, err := e.dir.ReadRequest(); err == nil {
		t.Fatal("request without stale units")
	}
	os.WriteFile(filepath.Join(units, "hearthctl.service"), []byte("[Service]\nold\n"), 0o644)

	// Stale, but the daemon just started (an update may be in its stability window).
	res := e.reconcile(t)
	if _, err := e.dir.ReadRequest(); err == nil {
		t.Fatal("requested before settling")
	}
	if res.RequeueAfter != unitSettle {
		t.Fatalf("requeue %v, want %v", res.RequeueAfter, unitSettle)
	}

	now = now.Add(unitSettle)
	e.reconcile(t)
	r, err := e.dir.ReadRequest()
	if err != nil || !r.RefreshUnits || r.Version != "v1.2.0" || e.st.count(ReasonUnitsRefreshRequested) != 1 {
		t.Fatalf("request %+v %v events=%d", r, err, e.st.count(ReasonUnitsRefreshRequested))
	}
	// Not asked again while the request is fresh; again once it is stale.
	now = now.Add(time.Minute)
	e.reconcile(t)
	if e.st.count(ReasonUnitsRefreshRequested) != 1 {
		t.Fatal("asked again")
	}
	now = now.Add(staleRequestAge)
	e.reconcile(t)
	if e.st.count(ReasonUnitsRefreshRequested) != 2 {
		t.Fatal("stale refresh request not renewed")
	}
}
