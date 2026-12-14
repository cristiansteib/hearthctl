package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cristiansteib/hearthctl/internal/config"
	"github.com/cristiansteib/hearthctl/internal/jsonc"
	"github.com/cristiansteib/hearthctl/internal/providers/cloudflare"
	"github.com/cristiansteib/hearthctl/internal/secrets"
)

const fakeName = "zz-fake"

type fakeSpec struct {
	Value   string `yaml:"value"`
	Fail    bool   `yaml:"fail"`
	Panic   bool   `yaml:"panic"`
	Warn    bool   `yaml:"warn"`    // fail after recording its own Warning event
	RetryMs int    `yaml:"retryMs"` // with fail: error carries this Retry-After hint
	Exit    bool   `yaml:"exit"`    // exit the process (controller host tests)
	Hang    bool   `yaml:"hang"`    // block, ignoring cancellation (controller host tests)
}

// fakeLog records reconciles across controller instances (tests are sequential).
var fakeLog struct {
	mu      sync.Mutex
	times   []time.Time
	values  []string
	reasons []string
}

func resetFake() {
	fakeLog.mu.Lock()
	defer fakeLog.mu.Unlock()
	fakeLog.times, fakeLog.values, fakeLog.reasons = nil, nil, nil
}

func fakeCalls() ([]time.Time, []string) {
	fakeLog.mu.Lock()
	defer fakeLog.mu.Unlock()
	return append([]time.Time(nil), fakeLog.times...), append([]string(nil), fakeLog.values...)
}

type retryErr struct{ d time.Duration }

func (e retryErr) Error() string             { return "rate limited" }
func (e retryErr) RetryAfter() time.Duration { return e.d }

type fakeCtrl struct {
	deps Deps
	spec fakeSpec
}

func init() {
	Register(Registration{Name: fakeName, Description: "test controller", Factory: func(d Deps) Controller { return &fakeCtrl{deps: d} }})
}

func (*fakeCtrl) Name() string                  { return fakeName }
func (*fakeCtrl) Description() string           { return "test controller" }
func (*fakeCtrl) Sources() []Source             { return nil }
func (*fakeCtrl) ResyncInterval() time.Duration { return time.Hour }

func (c *fakeCtrl) Configure(decode func(any) error) error {
	var s fakeSpec
	if err := decode(&s); err != nil {
		return err
	}
	if s.Value == "bad" {
		return errors.New("value must not be bad")
	}
	c.spec = s
	return nil
}

func (c *fakeCtrl) Reconcile(ctx context.Context, req Request) (Result, error) {
	fakeLog.mu.Lock()
	fakeLog.times = append(fakeLog.times, time.Now())
	fakeLog.values = append(fakeLog.values, c.spec.Value)
	fakeLog.reasons = append(fakeLog.reasons, req.Reason)
	fakeLog.mu.Unlock()
	if c.spec.Panic {
		panic("boom")
	}
	if c.spec.Exit {
		os.Exit(3)
	}
	if c.spec.Hang {
		time.Sleep(time.Hour)
	}
	if c.spec.Warn {
		c.deps.Status.Event(EventWarning, "NoCredentials", "synthetic own warning")
		return Result{}, errors.New("synthetic own warning")
	}
	if c.spec.Fail && c.spec.RetryMs > 0 {
		return Result{}, fmt.Errorf("wrapped: %w", retryErr{time.Duration(c.spec.RetryMs) * time.Millisecond})
	}
	if c.spec.Fail {
		return Result{}, errors.New("synthetic failure")
	}
	c.deps.Status.SetDetails(map[string]string{"value": c.spec.Value})
	return Result{}, nil
}

type testEnv struct {
	m      *Manager
	paths  config.Paths
	cancel context.CancelFunc
	done   chan error
	once   sync.Once
}

func writeCfg(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o640); err != nil {
		t.Fatal(err)
	}
}

func fakeCfg(enabled bool, spec string) string {
	return "apiVersion: hearthctl/v1\ncontrollers:\n  " + fakeName + ":\n    enabled: " +
		map[bool]string{true: "true", false: "false"}[enabled] + "\n    spec: " + spec + "\n"
}

func startManager(t *testing.T, cfg string) *testEnv { return startManagerWith(t, cfg, nil) }

func startManagerWith(t *testing.T, cfg string, store secrets.Store) *testEnv {
	t.Helper()
	return startManagerOpts(t, cfg, store, nil)
}

func startManagerOpts(t *testing.T, cfg string, store secrets.Store, spawn SpawnFunc) *testEnv {
	t.Helper()
	resetFake()
	dir := t.TempDir()
	paths := config.Paths{Config: filepath.Join(dir, "etc", "config.yaml"), State: filepath.Join(dir, "state"), Socket: filepath.Join(dir, "s.sock")}
	os.MkdirAll(filepath.Dir(paths.Config), 0o755)
	writeCfg(t, paths.Config, cfg)

	m := NewManager(ManagerOptions{Paths: paths, Secrets: store, Log: slog.New(slog.DiscardHandler), Spawn: spawn})
	m.tun.queue = queueConfig{BaseBackoff: 20 * time.Millisecond, MaxBackoff: 200 * time.Millisecond, Factor: 2}
	m.tun.persistDebounce = 10 * time.Millisecond
	m.tun.stopTimeout = time.Second
	m.tun.loopTick = 20 * time.Millisecond
	m.tun.sourceBackoff = 10 * time.Millisecond
	m.notify = func(string) (bool, error) { return false, nil }
	m.wdInterval = func() (time.Duration, bool) { return 0, false }

	ctx, cancel := context.WithCancel(context.Background())
	env := &testEnv{m: m, paths: paths, cancel: cancel, done: make(chan error, 1)}
	go func() { env.done <- m.Run(ctx) }()
	t.Cleanup(env.stop)
	eventually(t, "manager running", func() bool { return m.Reload() == nil || m.Health().ConfigError != "" })
	return env
}

func (e *testEnv) stop() {
	e.once.Do(func() {
		e.cancel()
		select {
		case <-e.done:
		case <-time.After(5 * time.Second):
			panic("manager did not stop")
		}
	})
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for: %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (e *testEnv) status(t *testing.T) ControllerStatus {
	t.Helper()
	s, ok := e.m.Status(fakeName)
	if !ok {
		t.Fatal("fake controller not registered")
	}
	return s
}

func TestManagerReconcilesAndReportsReady(t *testing.T) {
	e := startManager(t, fakeCfg(true, "{value: a}"))
	eventually(t, "Ready", func() bool { return e.status(t).Phase == PhaseReady })
	s := e.status(t)
	if !s.Enabled || s.ConsecutiveFailures != 0 || s.LastSuccessTime == nil || s.NextReconcileTime == nil {
		t.Fatalf("unexpected status %+v", s)
	}
	if string(s.Details) != `{"value":"a"}` {
		t.Fatalf("details = %s", s.Details)
	}
	if fi, err := os.Stat(filepath.Join(e.paths.State, fakeName)); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("state dir: %v %v", fi, err)
	}
	if h := e.m.Health(); h.Running != 1 || h.ConfigError != "" || h.ConfigPath != e.paths.Config {
		t.Fatalf("health %+v", h)
	}
}

func TestManagerFailureBackoffAndRecovery(t *testing.T) {
	e := startManager(t, fakeCfg(true, "{fail: true}"))
	eventually(t, "first failure", func() bool { return e.status(t).ConsecutiveFailures >= 1 })
	if s := e.status(t); s.ConsecutiveFailures < failedThreshold && s.Phase != PhaseDegraded {
		t.Fatalf("phase after %d failures = %s, want Degraded", s.ConsecutiveFailures, s.Phase)
	}
	eventually(t, "Failed phase", func() bool { return e.status(t).Phase == PhaseFailed })
	s := e.status(t)
	if s.ConsecutiveFailures < failedThreshold || !strings.Contains(s.LastError, "synthetic") {
		t.Fatalf("status %+v", s)
	}
	times, _ := fakeCalls()
	if len(times) < 4 {
		t.Fatalf("only %d attempts", len(times))
	}
	// 20ms, 40ms, 80ms: the third gap must clearly exceed the first.
	if g1, g3 := times[1].Sub(times[0]), times[3].Sub(times[2]); g3 < 2*g1 {
		t.Fatalf("backoff did not grow: gaps %v then %v", g1, g3)
	}

	// Fix the spec: the config change is applied immediately (bypassing
	// backoff) and success resets failures.
	writeCfg(t, e.paths.Config, fakeCfg(true, "{value: ok}"))
	if err := e.m.Reload(); err != nil {
		t.Fatal(err)
	}
	eventually(t, "recovered", func() bool { return e.status(t).Phase == PhaseReady })
	if s := e.status(t); s.ConsecutiveFailures != 0 || s.LastError != "" {
		t.Fatalf("not reset: %+v", s)
	}
	evs := e.m.Events(fakeName, 0)
	if len(evs) == 0 || evs[0].Reason != "Recovered" {
		t.Fatalf("events %+v", evs)
	}
}

func TestManagerPanicRecovery(t *testing.T) {
	e := startManager(t, fakeCfg(true, "{panic: true}"))
	eventually(t, "panic recorded", func() bool { return e.status(t).ConsecutiveFailures >= 2 })
	if s := e.status(t); !strings.Contains(s.LastError, "panic") {
		t.Fatalf("LastError = %q", s.LastError)
	}
	// Still alive and controllable.
	writeCfg(t, e.paths.Config, fakeCfg(true, "{value: fine}"))
	if err := e.m.Reload(); err != nil {
		t.Fatal(err)
	}
	eventually(t, "recovered", func() bool { return e.status(t).Phase == PhaseReady })
}

func TestManagerReloadDisables(t *testing.T) {
	e := startManager(t, fakeCfg(true, "{value: a}"))
	eventually(t, "Ready", func() bool { return e.status(t).Phase == PhaseReady })
	writeCfg(t, e.paths.Config, fakeCfg(false, "{value: a}"))
	if err := e.m.Reload(); err != nil {
		t.Fatal(err)
	}
	if s := e.status(t); s.Phase != PhaseDisabled || s.Enabled {
		t.Fatalf("status %+v", s)
	}
	if h := e.m.Health(); h.Running != 0 {
		t.Fatalf("running = %d", h.Running)
	}
	if _, err := e.m.Trigger(context.Background(), fakeName, 0); !errors.Is(err, ErrControllerDisabled) {
		t.Fatalf("trigger err = %v", err)
	}
	// And back on.
	writeCfg(t, e.paths.Config, fakeCfg(true, "{value: b}"))
	if err := e.m.Reload(); err != nil {
		t.Fatal(err)
	}
	eventually(t, "re-enabled", func() bool { _, v := fakeCalls(); return len(v) > 0 && v[len(v)-1] == "b" })
}

func TestManagerInvalidSpecKeepsOld(t *testing.T) {
	e := startManager(t, fakeCfg(true, "{value: a}"))
	eventually(t, "Ready", func() bool { return e.status(t).Phase == PhaseReady })

	writeCfg(t, e.paths.Config, fakeCfg(true, "{value: bad}"))
	if err := e.m.Reload(); err != nil {
		t.Fatal(err) // file is structurally fine; the spec is the controller's business
	}
	s, err := e.m.Trigger(context.Background(), fakeName, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if s.Phase != PhaseDegraded {
		t.Fatalf("phase = %s, want Degraded", s.Phase)
	}
	var found bool
	for _, c := range s.Conditions {
		found = found || (c.Type == ConditionDegraded && c.Status == ConditionTrue && c.Reason == reasonInvalidSpec)
	}
	if !found {
		t.Fatalf("no InvalidSpec condition: %+v", s.Conditions)
	}
	if _, v := fakeCalls(); v[len(v)-1] != "a" {
		t.Fatalf("reconciled with %q, want previous spec a", v[len(v)-1])
	}

	// Unknown fields are rejected too (strict decode).
	writeCfg(t, e.paths.Config, fakeCfg(true, "{valeu: x}"))
	_ = e.m.Reload()
	if _, err := e.m.Trigger(context.Background(), fakeName, 2*time.Second); err != nil {
		t.Fatal(err)
	}
	if _, v := fakeCalls(); v[len(v)-1] != "a" {
		t.Fatal("typo'd spec was applied")
	}

	writeCfg(t, e.paths.Config, fakeCfg(true, "{value: c}"))
	_ = e.m.Reload()
	eventually(t, "valid spec applied", func() bool { s := e.status(t); return s.Phase == PhaseReady && string(s.Details) == `{"value":"c"}` })
}

func TestManagerInvalidConfigKeepsLastGood(t *testing.T) {
	e := startManager(t, fakeCfg(true, "{value: a}"))
	eventually(t, "Ready", func() bool { return e.status(t).Phase == PhaseReady })
	writeCfg(t, e.paths.Config, "apiVersion: hearthctl/v1\ncontrollers: [not, a, map\n")
	if err := e.m.Reload(); err == nil {
		t.Fatal("expected reload error")
	}
	h := e.m.Health()
	if h.ConfigError == "" || h.Running != 1 {
		t.Fatalf("health %+v", h)
	}
	if s := e.status(t); s.Phase != PhaseReady {
		t.Fatalf("phase %s", s.Phase)
	}
}

func TestManagerFsnotifyReload(t *testing.T) {
	e := startManager(t, fakeCfg(false, "{}"))
	// Editor-style rename-replace.
	tmp := e.paths.Config + ".swp"
	writeCfg(t, tmp, fakeCfg(true, "{value: w}"))
	if err := os.Rename(tmp, e.paths.Config); err != nil {
		t.Fatal(err)
	}
	eventually(t, "watch-triggered start", func() bool { return e.status(t).Phase == PhaseReady })
}

func TestManagerTrigger(t *testing.T) {
	e := startManager(t, fakeCfg(true, "{value: a}"))
	if _, err := e.m.Trigger(context.Background(), "nope", 0); !errors.Is(err, ErrUnknownController) {
		t.Fatalf("err = %v", err)
	}
	eventually(t, "Ready", func() bool { return e.status(t).Phase == PhaseReady })
	before, _ := fakeCalls()
	if _, err := e.m.Trigger(context.Background(), fakeName, 2*time.Second); err != nil {
		t.Fatal(err)
	}
	if after, _ := fakeCalls(); len(after) != len(before)+1 {
		t.Fatalf("calls %d -> %d", len(before), len(after))
	}
}

func TestManagerStatusPersisted(t *testing.T) {
	e := startManager(t, fakeCfg(true, "{value: p}"))
	eventually(t, "Ready", func() bool { return e.status(t).Phase == PhaseReady })
	e.stop()

	data, err := os.ReadFile(filepath.Join(e.paths.State, "status.jsonc"))
	if err != nil {
		t.Fatal(err)
	}
	var f statusFile
	if err := jsonc.Unmarshal(data, &f); err != nil {
		t.Fatal(err)
	}
	var det map[string]string
	if json.Unmarshal(f.Controllers[fakeName].Details, &det); det["value"] != "p" {
		t.Fatalf("persisted %s", data)
	}

	m2 := NewManager(ManagerOptions{Paths: e.paths})
	if err := m2.book.load(); err != nil {
		t.Fatal(err)
	}
	s, _ := m2.Status(fakeName)
	det = nil
	if json.Unmarshal(s.Details, &det); s.LastSuccessTime == nil || det["value"] != "p" || s.Phase != PhaseDisabled {
		t.Fatalf("restored %+v", s)
	}
}

func TestWatchdogDetectsStuckWorker(t *testing.T) {
	m := NewManager(ManagerOptions{Paths: config.Paths{State: t.TempDir()}})
	var now time.Duration = time.Hour // fake monotonic clock
	m.monoNow = func() time.Duration { return now }
	m.loopBeat.Store(m.mono())
	r := &runner{name: "x", exited: make(chan struct{})}
	m.runners["x"] = r
	if why := m.stuck(); why != "" {
		t.Fatalf("idle reported stuck: %s", why)
	}
	r.busySince.Store(m.mono())
	m.loopBeat.Store(m.mono())
	now += m.tun.reconcileTimeout + m.tun.watchdogGrace + time.Second
	m.loopBeat.Store(m.mono())
	if why := m.stuck(); !strings.Contains(why, "x") {
		t.Fatalf("stuck = %q", why)
	}
	r.busySince.Store(0)
	now += 2 * m.tun.loopStale
	if why := m.stuck(); !strings.Contains(why, "main loop") {
		t.Fatalf("stuck = %q", why)
	}
}

// A wall-clock step (timesyncd after boot on a Pi without RTC) must not
// look like a stale heartbeat: the watchdog only uses monotonic offsets.
func TestWatchdogIgnoresWallClockJump(t *testing.T) {
	m := NewManager(ManagerOptions{Paths: config.Paths{State: t.TempDir()}})
	mono := time.Second
	// The watchdog reads only monoNow, so stepping the wall clock (not
	// modelled: nothing to step) cannot change its decisions.
	m.monoNow = func() time.Duration { return mono }
	r := &runner{name: "x", exited: make(chan struct{})}
	m.runners["x"] = r
	m.loopBeat.Store(m.mono())
	r.busySince.Store(m.mono())

	mono += 10 * time.Millisecond // real elapsed time is tiny
	if why := m.stuck(); why != "" {
		t.Fatalf("wall jump caused stuck report: %s", why)
	}
	// Stored values are small offsets, not unix timestamps.
	if v := m.loopBeat.Load(); v > int64(time.Hour) {
		t.Fatalf("loopBeat %d looks like a wall-clock timestamp", v)
	}
	// Default clock is monotonic-based (offset since construction).
	m2 := NewManager(ManagerOptions{Paths: config.Paths{State: t.TempDir()}})
	if d := m2.monoNow(); d < 0 || d > time.Minute {
		t.Fatalf("default monoNow = %v", d)
	}
}

func TestRetryDelay(t *testing.T) {
	cases := []struct {
		name string
		back time.Duration
		err  error
		want time.Duration
	}{
		{"no hint", time.Second, errors.New("x"), time.Second},
		{"hint larger", time.Second, fmt.Errorf("w: %w", retryErr{30 * time.Second}), 30 * time.Second},
		{"backoff larger", time.Minute, retryErr{time.Second}, time.Minute},
		{"capped", time.Second, retryErr{48 * time.Hour}, time.Hour},
	}
	for _, c := range cases {
		if got := retryDelay(c.back, c.err); got != c.want {
			t.Errorf("%s: got %v want %v", c.name, got, c.want)
		}
	}
}

func TestManagerHonoursRetryAfter(t *testing.T) {
	startManager(t, fakeCfg(true, "{fail: true, retryMs: 400}"))
	eventually(t, "two attempts", func() bool { ts, _ := fakeCalls(); return len(ts) >= 2 })
	ts, _ := fakeCalls()
	if gap := ts[1].Sub(ts[0]); gap < 380*time.Millisecond {
		t.Fatalf("retried after %v, want >= Retry-After 400ms (backoff is 20ms)", gap)
	}
}

func TestManagerCountsReconcilesOK(t *testing.T) {
	e := startManager(t, fakeCfg(true, "{value: a}"))
	eventually(t, "reconcile ok", func() bool { return e.m.Health().ReconcilesOK >= 1 })
	f := startManager(t, fakeCfg(true, "{fail: true}"))
	time.Sleep(150 * time.Millisecond)
	if n := f.m.Health().ReconcilesOK; n != 0 {
		t.Fatalf("failures counted as ok: %d", n)
	}
}

func TestManagerSecretsCap(t *testing.T) {
	store := secrets.NewEncryptedStore(filepath.Join(t.TempDir(), "creds"), testKey(t))
	e := startManagerWith(t, fakeCfg(false, "{}"), store)
	for i := range MaxSecrets {
		if _, err := e.m.PutSecret(fmt.Sprintf("s%02d", i), []byte("v")); err != nil {
			t.Fatalf("put %d: %v", i, err)
		}
	}
	if _, err := e.m.PutSecret("extra", []byte("v")); !errors.Is(err, ErrTooManySecrets) {
		t.Fatalf("err = %v", err)
	}
	if _, err := e.m.PutSecret("s00", []byte("v2")); err != nil {
		t.Fatalf("overwrite at cap: %v", err)
	}
}

func TestMemoryStatus(t *testing.T) {
	s := NewMemoryStatus("ddns", "d")
	if p := s.Snapshot().Phase; p != PhaseStarting {
		t.Fatalf("phase %s", p)
	}
	s.SetCondition(Condition{Type: ConditionReady, Status: ConditionTrue})
	t0 := s.Snapshot().Conditions[0].LastTransitionTime
	s.SetCondition(Condition{Type: ConditionReady, Status: ConditionTrue, Message: "again"})
	snap := s.Snapshot()
	if snap.Phase != PhaseReady || !snap.Conditions[0].LastTransitionTime.Equal(t0) || snap.Conditions[0].Message != "again" {
		t.Fatalf("snapshot %+v", snap)
	}
	s.SetCondition(Condition{Type: ConditionReady, Status: ConditionFalse, Reason: "X"})
	if s.Snapshot().Phase != PhaseDegraded {
		t.Fatal("Ready=False should be Degraded")
	}
	for range eventRingSize + 5 {
		s.Event(EventNormal, "R", "m")
	}
	if n := len(s.Events()); n != eventRingSize {
		t.Fatalf("ring len %d", n)
	}
}

func TestManagerSecretsTriggerReconcile(t *testing.T) {
	store := secrets.NewEncryptedStore(filepath.Join(t.TempDir(), "creds"), testKey(t))
	e := startManagerWith(t, fakeCfg(true, "{value: a}"), store)
	eventually(t, "Ready", func() bool { return e.status(t).Phase == PhaseReady })
	before, _ := fakeCalls()

	info, err := e.m.PutSecret("cloudflare-token", []byte("tok"))
	if err != nil || info.Name != "cloudflare-token" {
		t.Fatalf("%+v %v", info, err)
	}
	eventually(t, "reconcile after PutSecret", func() bool { after, _ := fakeCalls(); return len(after) > len(before) })
	if l, err := e.m.ListSecrets(); err != nil || len(l) != 1 {
		t.Fatalf("%+v %v", l, err)
	}
	if _, err := e.m.PutSecret("../x", []byte("v")); !errors.Is(err, secrets.ErrInvalidName) {
		t.Fatalf("err = %v", err)
	}
	if err := e.m.DeleteSecret("cloudflare-token"); err != nil {
		t.Fatal(err)
	}
	if err := e.m.DeleteSecret("cloudflare-token"); !errors.Is(err, secrets.ErrNotFound) {
		t.Fatalf("err = %v", err)
	}
}

func TestManagerSecretsWithoutStore(t *testing.T) {
	e := startManager(t, fakeCfg(false, "{}"))
	if _, err := e.m.PutSecret("x", []byte("v")); !errors.Is(err, ErrNoSecrets) {
		t.Fatalf("err = %v", err)
	}
}

func TestManagerCheck(t *testing.T) {
	// Disabled controller: Check still works, leaves live status untouched.
	e := startManager(t, fakeCfg(false, "{value: a}"))
	before, _ := fakeCalls()
	st, err := e.m.Check(context.Background(), fakeName)
	if err != nil || !st.DryRun || st.Enabled || st.Phase != PhaseReady || string(st.Details) != `{"value":"a"}` {
		t.Fatalf("%+v %v", st, err)
	}
	if after, _ := fakeCalls(); len(after) != len(before)+1 {
		t.Fatalf("calls %d -> %d", len(before), len(after))
	}
	if live := e.status(t); live.Phase != PhaseDisabled || live.LastReconcileTime != nil {
		t.Fatalf("live status touched: %+v", live)
	}
	if _, err := e.m.Check(context.Background(), "nope"); !errors.Is(err, ErrUnknownController) {
		t.Fatalf("err = %v", err)
	}

	// Failing reconcile is reported in the snapshot, not as an error.
	e = startManager(t, fakeCfg(true, "{value: a, fail: true}"))
	st, err = e.m.Check(context.Background(), fakeName)
	if err != nil || st.LastError != "synthetic failure" || st.Phase != PhaseDegraded {
		t.Fatalf("%+v %v", st, err)
	}

	// Panics are contained.
	e = startManager(t, fakeCfg(false, "{panic: true}"))
	if st, err = e.m.Check(context.Background(), fakeName); err != nil || st.LastError == "" {
		t.Fatalf("%+v %v", st, err)
	}
}

func TestManagerCheckInvalidSpec(t *testing.T) {
	e := startManager(t, fakeCfg(false, "{value: bad}"))
	if _, err := e.m.Check(context.Background(), fakeName); !errors.Is(err, ErrInvalidSpec) {
		t.Fatalf("err = %v", err)
	}
}

func fakeReasons() []string {
	fakeLog.mu.Lock()
	defer fakeLog.mu.Unlock()
	return append([]string(nil), fakeLog.reasons...)
}

func TestManagerTriggerPassesManualReasonOnce(t *testing.T) {
	e := startManager(t, fakeCfg(true, "{value: a}"))
	eventually(t, "Ready", func() bool { return e.status(t).Phase == PhaseReady })
	if _, err := e.m.Trigger(context.Background(), fakeName, 2*time.Second); err != nil {
		t.Fatal(err)
	}
	rs := fakeReasons()
	if len(rs) < 2 || rs[len(rs)-1] != "manual" {
		t.Fatalf("reasons = %v, want last manual", rs)
	}
	// The follow-up periodic run must not inherit "manual".
	e.m.mu.RLock()
	r := e.m.runners[fakeName]
	e.m.mu.RUnlock()
	eventually(t, "requeued as resync", func() bool {
		r.q.mu.Lock()
		defer r.q.mu.Unlock()
		d := r.q.delayed[DefaultKey]
		return d != nil && d.req.Reason == "resync"
	})
}

func TestManagerSuppressesDuplicateReconcileFailed(t *testing.T) {
	e := startManager(t, fakeCfg(true, "{warn: true}"))
	eventually(t, "failure", func() bool { return e.status(t).ConsecutiveFailures >= 1 })
	var own, dup int
	for _, ev := range e.m.Events(fakeName, 0) {
		switch ev.Reason {
		case "NoCredentials":
			own++
		case "ReconcileFailed":
			dup++
		}
	}
	if own < 1 || dup != 0 {
		t.Fatalf("own=%d ReconcileFailed=%d, want >=1 and 0", own, dup)
	}

	// Without a controller warning the manager still reports the failure.
	writeCfg(t, e.paths.Config, fakeCfg(true, "{fail: true}"))
	if err := e.m.Reload(); err != nil {
		t.Fatal(err)
	}
	eventually(t, "ReconcileFailed", func() bool {
		for _, ev := range e.m.Events(fakeName, 0) {
			if ev.Reason == "ReconcileFailed" {
				return true
			}
		}
		return false
	})
}

func TestQueueKeepsStrongestReason(t *testing.T) {
	q := testQueue()
	q.Add(Request{Key: "a", Reason: "resync"})
	q.AddNow(Request{Key: "a", Reason: "manual"})
	q.Add(Request{Key: "a", Reason: "resync"})
	r, ok := getWithin(t, q, time.Second)
	if !ok || r.Reason != "manual" {
		t.Fatalf("got %+v ok=%v, want reason manual", r, ok)
	}
	// Dirtied while processing.
	q.Add(Request{Key: "a", Reason: "resync"})
	q.AddNow(Request{Key: "a", Reason: "manual"})
	q.Done("a")
	if r, ok := getWithin(t, q, time.Second); !ok || r.Reason != "manual" {
		t.Fatalf("dirty: got %+v ok=%v", r, ok)
	}
}

func TestManagerCloudflareZones(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			w.WriteHeader(http.StatusForbidden)
			io.WriteString(w, `{"success":false,"errors":[{"code":10000,"message":"Authentication error"}]}`)
			return
		}
		io.WriteString(w, `{"success":true,"result":[{"id":"z1","name":"example.com","status":"active"}],"result_info":{"page":1,"total_pages":1}}`)
	}))
	defer srv.Close()
	t.Setenv("HEARTHCTL_CLOUDFLARE_API_BASE", srv.URL)

	store := secrets.NewEncryptedStore(t.TempDir(), testKey(t))
	e := startManagerWith(t, fakeCfg(false, "{}"), store)
	if _, err := e.m.CloudflareZones(context.Background()); !errors.Is(err, secrets.ErrNotFound) {
		t.Fatalf("no token: %v", err)
	}
	store.Put(secrets.CloudflareToken, []byte("bad\n"))
	if _, err := e.m.CloudflareZones(context.Background()); !cloudflare.IsAuthError(err) {
		t.Fatalf("bad token: %v", err)
	}
	store.Put(secrets.CloudflareToken, []byte(" tok\n"))
	zs, err := e.m.CloudflareZones(context.Background())
	if err != nil || len(zs) != 1 || zs[0].Name != "example.com" {
		t.Fatalf("%+v %v", zs, err)
	}
	if _, err := startManager(t, fakeCfg(false, "{}")).m.CloudflareZones(context.Background()); !errors.Is(err, ErrNoSecrets) {
		t.Fatalf("no store: %v", err)
	}
}

func testKey(t *testing.T) secrets.KeySource {
	t.Helper()
	k, err := secrets.NewDataKey()
	if err != nil {
		t.Fatal(err)
	}
	return secrets.StaticKey(k)
}
