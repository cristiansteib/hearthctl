package tui

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/cristiansteib/hearthctl/internal/api"
	"github.com/cristiansteib/hearthctl/internal/config"
	"github.com/cristiansteib/hearthctl/internal/controllers/ddns"
	"github.com/cristiansteib/hearthctl/internal/runtime"
	"github.com/cristiansteib/hearthctl/internal/secrets"
)

type fakeClient struct {
	ctrls    []runtime.ControllerStatus
	err      error
	reloads  int
	zones    []api.Zone
	zonesErr error
}

func (f *fakeClient) CloudflareZones(context.Context) ([]api.Zone, error) {
	return f.zones, f.zonesErr
}

func (f *fakeClient) Health(context.Context) (api.Health, error) {
	if f.err != nil {
		return api.Health{}, f.err
	}
	return api.Health{Status: "ok", Version: "test", StartedAt: time.Now(), Controllers: len(f.ctrls)}, nil
}
func (f *fakeClient) ListControllers(context.Context) ([]runtime.ControllerStatus, error) {
	return f.ctrls, f.err
}
func (f *fakeClient) GetController(_ context.Context, name string) (runtime.ControllerStatus, error) {
	if f.err != nil {
		return runtime.ControllerStatus{}, f.err
	}
	for _, c := range f.ctrls {
		if c.Name == name {
			return c, nil
		}
	}
	return runtime.ControllerStatus{}, &api.Error{Code: api.CodeNotFound, Message: "no such controller"}
}
func (f *fakeClient) Reconcile(ctx context.Context, name string, _ api.ReconcileRequest) (runtime.ControllerStatus, error) {
	return f.GetController(ctx, name)
}
func (f *fakeClient) Events(context.Context, string, int) ([]runtime.Event, error) { return nil, f.err }
func (f *fakeClient) Reload(context.Context) (api.Health, error) {
	f.reloads++
	return api.Health{}, f.err
}

func (f *fakeClient) CheckController(ctx context.Context, name string) (runtime.ControllerStatus, error) {
	return f.GetController(ctx, name)
}
func (f *fakeClient) ListSecrets(context.Context) ([]secrets.Info, error) { return nil, f.err }
func (f *fakeClient) PutSecret(context.Context, string, string) (secrets.Info, error) {
	return secrets.Info{}, f.err
}
func (f *fakeClient) DeleteSecret(context.Context, string) error { return f.err }

func testEnv(t *testing.T, c api.Client) *env {
	t.Helper()
	return newEnv(context.Background(), Options{
		Client:  c,
		Paths:   config.Paths{Config: filepath.Join(t.TempDir(), "config.yaml")},
		Version: "test",
	})
}

// drive runs a command and feeds its message back, ignoring non-data messages.
func drive(t *testing.T, s screen, cmd tea.Cmd) {
	t.Helper()
	if cmd == nil {
		return
	}
	switch m := cmd().(type) {
	case tea.BatchMsg:
		for _, c := range m {
			drive(t, s, c)
		}
	case dashDataMsg, detailDataMsg, actionDoneMsg:
		drive(t, s, s.Update(m))
	}
}

func TestDashboardRendersControllers(t *testing.T) {
	now := time.Now()
	fc := &fakeClient{ctrls: []runtime.ControllerStatus{
		{Name: "ddns", Enabled: true, Phase: runtime.PhaseReady, LastSuccessTime: &now},
		{Name: "backups", Phase: runtime.PhaseDisabled},
		{Name: "bad", Enabled: true, Phase: runtime.PhaseFailed, LastError: "boom happened"},
	}}
	d := newDashboard(testEnv(t, fc))
	drive(t, d, d.Init())
	v := d.View()
	for _, want := range []string{"ddns", "backups", "Ready", "Disabled", "Failed", "boom happened", "OK"} {
		if !strings.Contains(v, want) {
			t.Errorf("view missing %q:\n%s", want, v)
		}
	}
	d.Update(tea.KeyMsg{Type: tea.KeyDown})
	if d.cursor != 1 {
		t.Errorf("cursor = %d", d.cursor)
	}
}

func TestDashboardDaemonDown(t *testing.T) {
	fc := &fakeClient{err: &api.Error{Code: api.CodeUnavailable, Message: "daemon not running", Hint: "sudo systemctl start hearthctl"}}
	e := testEnv(t, fc)
	cfg := config.Default()
	cfg.Controllers["ddns"] = config.ControllerConfig{Enabled: true}
	if err := config.Save(e.opts.Paths.Config, cfg); err != nil {
		t.Fatal(err)
	}
	d := newDashboard(e)
	drive(t, d, d.Init())
	v := d.View()
	if !strings.Contains(v, "DAEMON NOT RUNNING") || !strings.Contains(v, "systemctl start hearthctl") {
		t.Errorf("missing banner:\n%s", v)
	}
	if !strings.Contains(v, "ddns") {
		t.Errorf("config fallback row missing:\n%s", v)
	}
}

func TestDetailEnableToggleWritesConfig(t *testing.T) {
	fc := &fakeClient{err: &api.Error{Code: api.CodeUnavailable, Message: "down"}}
	e := testEnv(t, fc)
	d := newDetail(e, runtime.ControllerStatus{Name: "backups"})

	drive(t, d, d.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'e'}}))
	cfg, err := config.Load(e.opts.Paths.Config)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Controller("backups").Enabled {
		t.Fatal("expected backups enabled in config")
	}
	if !strings.Contains(d.st.text, "enabled") || d.st.isErr {
		t.Errorf("status line = %+v", d.st)
	}

	drive(t, d, d.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'d'}}))
	cfg, _ = config.Load(e.opts.Paths.Config)
	if !cfg.Controller("backups").DryRun {
		t.Fatal("expected dry-run on")
	}
	drive(t, d, d.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'e'}}))
	cfg, _ = config.Load(e.opts.Paths.Config)
	if cfg.Controller("backups").Enabled {
		t.Fatal("expected backups disabled again")
	}
}

func TestErrText(t *testing.T) {
	got := errText(&api.Error{Code: api.CodeUnavailable, Message: "down", Hint: "start it"})
	if got != "down (hint: start it)" {
		t.Errorf("got %q", got)
	}
}

func TestRenderDetailsGeneric(t *testing.T) {
	st := newStyles()
	raw := []byte(`{"observed":{"ipv4":"1.2.3.4"},"records":[{"name":"a.example.com","type":"A","inSync":true},{"name":"b.example.com","type":"A","inSync":false}]}`)
	out := strings.Join(renderDetails(st, raw, 80), "\n")
	for _, want := range []string{"observed", "1.2.3.4", "a.example.com", "INSYNC"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}

func TestRootPushPop(t *testing.T) {
	fc := &fakeClient{}
	r := newRoot(testEnv(t, fc))
	r.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	r.Update(pushMsg{newAuth(r.e)})
	if len(r.stack) != 2 {
		t.Fatal("push failed")
	}
	r.Update(popMsg{})
	if len(r.stack) != 1 {
		t.Fatal("pop failed")
	}
	if lines := strings.Count(r.View(), "\n") + 1; lines > 24 {
		t.Errorf("view has %d lines", lines)
	}
}

func TestApplySettingsRoundTrip(t *testing.T) {
	spec := ddns.DefaultSpec()
	ns, err := applySettings(spec, settings{Interval: "10m", IPv4: true, IPv6: false, Quorum: "2"})
	if err != nil {
		t.Fatal(err)
	}
	if ns.Interval != 10*time.Minute || len(ns.Sources.IPv4) != len(spec.Sources.IPv4) {
		t.Errorf("unexpected spec %+v", ns)
	}
	if _, err := applySettings(spec, settings{Interval: "x", Quorum: "2"}); err == nil {
		t.Error("expected interval error")
	}
}

const tuiCommented = `# my config
apiVersion: hearthctl/v1
controllers:
  # ddns comment
  ddns:
    enabled: true # on
    spec:
      interval: 5m
      ipv4: true
      ipv6: false
      # records comment
      records: []
`

func recordsEnv(t *testing.T, fc *fakeClient) (*env, *records) {
	t.Helper()
	e := testEnv(t, fc)
	if err := os.WriteFile(e.opts.Paths.Config, []byte(tuiCommented), 0o660); err != nil {
		t.Fatal(err)
	}
	r := newRecords(e)
	r.Update(r.Init()())
	return e, r
}

func press(r *records, k tea.KeyMsg) tea.Cmd { return r.Update(k) }

func TestRecordsAddPrefillsZoneAndKeepsComments(t *testing.T) {
	fc := &fakeClient{zones: []api.Zone{{Name: "example.com"}, {Name: "lab.example.com"}, {Name: "example.co.uk"}}}
	e, r := recordsEnv(t, fc)

	press(r, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'a'}})
	if r.zoneSt != zonesLoading {
		t.Fatalf("zone state = %v", r.zoneSt)
	}
	r.Update(e.zonesCmd()())
	if r.zoneSt != zonesReady || len(r.zones) != 3 {
		t.Fatalf("zones %v %v", r.zoneSt, r.zones)
	}
	r.form.set("fqdn", "Home.Lab.Example.com")
	press(r, tea.KeyMsg{Type: tea.KeyTab})
	if got := r.form.get("zone"); got != "lab.example.com" {
		t.Fatalf("zone prefill = %q", got)
	}
	// Changing the fqdn re-derives an auto-filled zone...
	r.form.set("fqdn", "nas.example.co.uk")
	press(r, tea.KeyMsg{Type: tea.KeyTab})
	if got := r.form.get("zone"); got != "example.co.uk" {
		t.Fatalf("zone re-derive = %q", got)
	}
	// ...but never a zone the user typed.
	r.form.set("zone", "custom.org")
	r.form.set("fqdn", "x.example.com")
	press(r, tea.KeyMsg{Type: tea.KeyTab})
	if got := r.form.get("zone"); got != "custom.org" {
		t.Fatalf("user zone overwritten: %q", got)
	}
	r.form.set("zone", "")
	r.form.set("fqdn", "home.example.com")
	r.lastFQDN = ""
	cmd := press(r, tea.KeyMsg{Type: tea.KeyCtrlS})
	if cmd == nil {
		t.Fatalf("submit rejected: %q", r.formEr)
	}
	r.Update(cmd())
	if r.st.isErr || r.mode != recList || len(r.spec.Records) != 1 || r.spec.Records[0].Zone != "example.com" {
		t.Fatalf("saved %+v %+v err=%q", r.st, r.spec.Records, r.formEr)
	}

	// Remove + settings keep working, and every comment survives.
	r.mode = recConfirm
	r.Update(r.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'y'}})())
	if len(r.spec.Records) != 0 {
		t.Fatalf("not removed: %+v", r.spec.Records)
	}
	press(r, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'s'}})
	r.form.set("interval", "10m")
	r.Update(press(r, tea.KeyMsg{Type: tea.KeyCtrlS})())
	if r.spec.Interval != 10*time.Minute {
		t.Fatalf("settings: %v err=%q %+v", r.spec.Interval, r.formEr, r.st)
	}
	b, _ := os.ReadFile(e.opts.Paths.Config)
	for _, want := range []string{"# my config", "# ddns comment", "# on", "# records comment", "interval: 10m"} {
		if !strings.Contains(string(b), want) {
			t.Errorf("lost %q in:\n%s", want, b)
		}
	}
}

func TestRecordsAddZoneLookupFailureFallsBack(t *testing.T) {
	fc := &fakeClient{zonesErr: &api.Error{Code: api.CodeNotFound, Message: "no Cloudflare token stored", Hint: "hearthctl auth cloudflare"}}
	e, r := recordsEnv(t, fc)
	press(r, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'a'}})
	r.Update(e.zonesCmd()())
	if r.zoneSt != zonesFailed || !strings.Contains(r.View(), "zone lookup failed") {
		t.Fatalf("state %v view:\n%s", r.zoneSt, r.View())
	}
	r.form.set("fqdn", "home.example.com")
	if cmd := press(r, tea.KeyMsg{Type: tea.KeyCtrlS}); cmd != nil || !strings.Contains(r.formEr, "lookup failed") {
		t.Fatalf("empty zone must not be guessed: cmd=%v err=%q", cmd != nil, r.formEr)
	}
	// Typing the zone still works.
	r.form.set("zone", "example.com")
	cmd := press(r, tea.KeyMsg{Type: tea.KeyCtrlS})
	if cmd == nil {
		t.Fatalf("rejected: %q", r.formEr)
	}
	r.Update(cmd())
	if len(r.spec.Records) != 1 {
		t.Fatalf("%+v", r.spec.Records)
	}
}
