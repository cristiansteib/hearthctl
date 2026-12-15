package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cristiansteib/hearthctl/internal/providers/cloudflare"
	"github.com/cristiansteib/hearthctl/internal/runtime"
	"github.com/cristiansteib/hearthctl/internal/secrets"
)

type fakeBackend struct {
	zones     []cloudflare.Zone
	zonesErr  error
	reloadErr error
	waited    time.Duration
	secrets   map[string]string
}

func (f *fakeBackend) Check(_ context.Context, name string) (runtime.ControllerStatus, error) {
	switch name {
	case "ddns", "off":
		return runtime.ControllerStatus{Name: name, DryRun: true, Phase: runtime.PhaseReady}, nil
	case "bad":
		return runtime.ControllerStatus{}, runtime.ErrInvalidSpec
	}
	return runtime.ControllerStatus{}, runtime.ErrUnknownController
}
func (f *fakeBackend) ListSecrets() ([]secrets.Info, error) {
	var out []secrets.Info
	for n := range f.secrets {
		out = append(out, secrets.Info{Name: n, Source: secrets.SourceFile})
	}
	return out, nil
}
func (f *fakeBackend) PutSecret(name string, v []byte) (secrets.Info, error) {
	if name == "BAD" {
		return secrets.Info{}, secrets.ErrInvalidName
	}
	if f.secrets == nil {
		f.secrets = map[string]string{}
	}
	f.secrets[name] = string(v)
	return secrets.Info{Name: name, Source: secrets.SourceFile}, nil
}
func (f *fakeBackend) DeleteSecret(name string) error {
	if _, ok := f.secrets[name]; !ok {
		return secrets.ErrNotFound
	}
	delete(f.secrets, name)
	return nil
}

func (f *fakeBackend) CloudflareZones(context.Context) ([]cloudflare.Zone, error) {
	return f.zones, f.zonesErr
}

func (f *fakeBackend) Health() runtime.HealthInfo {
	return runtime.HealthInfo{Running: 1, ConfigPath: "/etc/x.yaml", ReconcilesOK: 7}
}
func (f *fakeBackend) Statuses() []runtime.ControllerStatus {
	return []runtime.ControllerStatus{{Name: "ddns", Enabled: true, Phase: runtime.PhaseReady}, {Name: "off", Phase: runtime.PhaseDisabled}}
}
func (f *fakeBackend) Status(name string) (runtime.ControllerStatus, bool) {
	for _, s := range f.Statuses() {
		if s.Name == name {
			return s, true
		}
	}
	return runtime.ControllerStatus{}, false
}
func (f *fakeBackend) Trigger(_ context.Context, name string, wait time.Duration) (runtime.ControllerStatus, error) {
	f.waited = wait
	switch name {
	case "ddns":
		s, _ := f.Status(name)
		return s, nil
	case "off":
		return runtime.ControllerStatus{}, runtime.ErrControllerDisabled
	case "slow":
		return runtime.ControllerStatus{}, runtime.ErrTriggerTimeout
	}
	return runtime.ControllerStatus{}, runtime.ErrUnknownController
}
func (f *fakeBackend) Events(c string, limit int) []runtime.Event {
	return []runtime.Event{{Controller: c, Reason: "R", Message: "m"}}[:min(limit, 1)]
}
func (f *fakeBackend) Reload() error { return f.reloadErr }

func (f *fakeBackend) Watch() (<-chan runtime.Change, func()) {
	ch := make(chan runtime.Change, 4)
	ch <- runtime.Change{Type: runtime.ChangeAdded, Kind: runtime.KindEvent, Name: "ddns.1", Controller: "ddns"}
	ch <- runtime.Change{Type: runtime.ChangeModified, Kind: runtime.KindController, Name: "node", Controller: "node"}
	return ch, func() {}
}

func socketPath(t *testing.T) string {
	dir, err := os.MkdirTemp("", "hc") // short: sun_path is limited to ~108 bytes
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return filepath.Join(dir, "run", "h.sock")
}

func serve(t *testing.T, b Backend) (Client, string) {
	t.Helper()
	return serveAt(t, b, socketPath(t))
}

func serveAt(t *testing.T, b Backend, sock string) (Client, string) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- NewServer(sock, b, "v1.2.3", slog.New(slog.DiscardHandler)).Serve(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("serve: %v", err)
		}
		if _, err := os.Stat(sock); !os.IsNotExist(err) {
			t.Error("socket not removed on shutdown")
		}
	})
	deadline := time.Now().Add(2 * time.Second)
	for {
		if c, err := net.Dial("unix", sock); err == nil {
			c.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("server did not start")
		}
		time.Sleep(5 * time.Millisecond)
	}
	return NewClient(sock), sock
}

func apiErr(t *testing.T, err error) *Error {
	t.Helper()
	var e *Error
	if !errors.As(err, &e) {
		t.Fatalf("want *api.Error, got %T %v", err, err)
	}
	return e
}

func TestRoundTrip(t *testing.T) {
	b := &fakeBackend{}
	c, sock := serve(t, b)
	ctx := context.Background()

	if fi, _ := os.Stat(sock); fi.Mode().Perm() != 0o660 {
		t.Fatalf("socket mode %v", fi.Mode())
	}
	h, err := c.Health(ctx)
	if err != nil || h.Version != "v1.2.3" || h.Status != "ok" || h.Controllers != 1 {
		t.Fatalf("%+v %v", h, err)
	}
	list, err := c.ListControllers(ctx)
	if err != nil || len(list) != 2 {
		t.Fatalf("%+v %v", list, err)
	}
	if s, err := c.GetController(ctx, "ddns"); err != nil || s.Phase != runtime.PhaseReady {
		t.Fatalf("%+v %v", s, err)
	}
	if e := apiErr(t, func() error { _, err := c.GetController(ctx, "nope"); return err }()); e.Code != CodeNotFound {
		t.Fatalf("%+v", e)
	}
	if _, err := c.Reconcile(ctx, "ddns", ReconcileRequest{Wait: 3 * time.Second}); err != nil || b.waited != 3*time.Second {
		t.Fatalf("%v waited=%v", err, b.waited)
	}
	e := apiErr(t, func() error { _, err := c.Reconcile(ctx, "off", ReconcileRequest{}); return err }())
	if e.Code != CodeInvalidArgument || e.Hint != "hearthctl enable off" {
		t.Fatalf("%+v", e)
	}
	if e := apiErr(t, func() error { _, err := c.Reconcile(ctx, "slow", ReconcileRequest{}); return err }()); e.Code != CodeTimeout {
		t.Fatalf("%+v", e)
	}
	if evs, err := c.Events(ctx, "ddns", 1); err != nil || len(evs) != 1 || evs[0].Controller != "ddns" {
		t.Fatalf("%+v %v", evs, err)
	}
	if e := apiErr(t, func() error { _, err := c.Events(ctx, "nope", 1); return err }()); e.Code != CodeNotFound {
		t.Fatalf("%+v", e)
	}
	if _, err := c.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	b.reloadErr = errors.New("bad yaml")
	if e := apiErr(t, func() error { _, err := c.Reload(ctx); return err }()); e.Code != CodeInvalidArgument {
		t.Fatalf("%+v", e)
	}
}

func TestServeRefusesLiveSocket(t *testing.T) {
	_, sock := serve(t, &fakeBackend{})
	err := NewServer(sock, &fakeBackend{}, "", slog.New(slog.DiscardHandler)).Serve(context.Background())
	if err == nil {
		t.Fatal("second server started on a live socket")
	}
}

func TestClientUnavailable(t *testing.T) {
	sock := socketPath(t)
	c := NewClient(sock)
	e := apiErr(t, func() error { _, err := c.Health(context.Background()); return err }())
	if e.Code != CodeUnavailable || e.Hint == "" {
		t.Fatalf("missing socket: %+v", e)
	}
	// Stale socket file with nobody listening -> connection refused.
	os.MkdirAll(filepath.Dir(sock), 0o755)
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	ln.(*net.UnixListener).SetUnlinkOnClose(false)
	ln.Close()
	e = apiErr(t, func() error { _, err := c.Health(context.Background()); return err }())
	if e.Code != CodeUnavailable {
		t.Fatalf("refused: %+v", e)
	}
	// A stale socket is cleaned up by a new server.
	c2, _ := serveAt(t, &fakeBackend{}, sock)
	if _, err := c2.Health(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestClientPermissionDenied(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses socket permissions")
	}
	c, sock := serve(t, &fakeBackend{})
	os.Chmod(sock, 0o000)
	defer os.Chmod(sock, 0o660)
	e := apiErr(t, func() error { _, err := c.Health(context.Background()); return err }())
	if e.Code != CodePermissionDenied {
		t.Fatalf("%+v", e)
	}
}

func TestSecretsAndCheck(t *testing.T) {
	b := &fakeBackend{}
	c, sock := serve(t, b)
	ctx := context.Background()

	if l, err := c.ListSecrets(ctx); err != nil || l == nil || len(l) != 0 {
		t.Fatalf("empty list: %#v %v", l, err)
	}
	info, err := c.PutSecret(ctx, "cloudflare-token", "s3cret")
	if err != nil || info.Name != "cloudflare-token" || b.secrets["cloudflare-token"] != "s3cret" {
		t.Fatalf("%+v %v", info, err)
	}
	if l, err := c.ListSecrets(ctx); err != nil || len(l) != 1 {
		t.Fatalf("%+v %v", l, err)
	}
	if e := apiErr(t, func() error { _, err := c.PutSecret(ctx, "BAD", "x"); return err }()); e.Code != CodeInvalidArgument {
		t.Fatalf("%+v", e)
	}
	if e := apiErr(t, func() error { _, err := c.PutSecret(ctx, "empty", ""); return err }()); e.Code != CodeInvalidArgument {
		t.Fatalf("%+v", e)
	}
	big := string(make([]byte, 20<<10))
	e := apiErr(t, func() error { _, err := c.PutSecret(ctx, "big", big); return err }())
	if e.Code != CodeInvalidArgument || b.secrets["big"] != "" {
		t.Fatalf("oversize body accepted: %+v", e)
	}
	if err := c.DeleteSecret(ctx, "cloudflare-token"); err != nil {
		t.Fatal(err)
	}
	if e := apiErr(t, c.DeleteSecret(ctx, "cloudflare-token")); e.Code != CodeNotFound {
		t.Fatalf("%+v", e)
	}

	if st, err := c.CheckController(ctx, "off"); err != nil || !st.DryRun {
		t.Fatalf("%+v %v", st, err)
	}
	if e := apiErr(t, func() error { _, err := c.CheckController(ctx, "nope"); return err }()); e.Code != CodeNotFound {
		t.Fatalf("%+v", e)
	}
	if e := apiErr(t, func() error { _, err := c.CheckController(ctx, "bad"); return err }()); e.Code != CodeInvalidArgument {
		t.Fatalf("%+v", e)
	}
	_ = sock
}

func TestCloudflareZones(t *testing.T) {
	b := &fakeBackend{zones: []cloudflare.Zone{{ID: "z1", Name: "example.com", Status: "active"}}}
	c, _ := serve(t, b)
	zl, ok := c.(ZoneLister)
	if !ok {
		t.Fatal("client does not implement ZoneLister")
	}
	ctx := context.Background()
	zs, err := zl.CloudflareZones(ctx)
	if err != nil || len(zs) != 1 || zs[0] != (Zone{ID: "z1", Name: "example.com", Status: "active"}) {
		t.Fatalf("%+v %v", zs, err)
	}
	b.zones = nil
	if zs, err := zl.CloudflareZones(ctx); err != nil || zs == nil || len(zs) != 0 {
		t.Fatalf("empty must be [] not null: %#v %v", zs, err)
	}

	for _, tc := range []struct {
		err  error
		code string
		hint string
	}{
		{secrets.ErrNotFound, CodeNotFound, "hearthctl auth cloudflare"},
		{&cloudflare.APIError{StatusCode: 403, Code: 10000, Message: "Authentication error"}, CodePermissionDenied, "hearthctl auth cloudflare"},
		{&cloudflare.APIError{StatusCode: 503, Message: "down"}, CodeUnavailable, ""},
		{runtime.ErrNoSecrets, CodeUnavailable, ""},
	} {
		b.zonesErr = tc.err
		_, err := zl.CloudflareZones(ctx)
		e := apiErr(t, err)
		if e.Code != tc.code || !strings.Contains(e.Hint, tc.hint) {
			t.Fatalf("%v: got %+v, want code %s hint %q", tc.err, e, tc.code, tc.hint)
		}
	}
}

func TestHealthReconcilesOK(t *testing.T) {
	s := NewServer("", &fakeBackend{}, "v", nil)
	if h := s.healthDoc(); h.ReconcilesOK != 7 {
		t.Fatalf("ReconcilesOK = %d", h.ReconcilesOK)
	}
	b, _ := json.Marshal(s.healthDoc())
	if !strings.Contains(string(b), `"reconcilesOK":7`) {
		t.Fatalf("json: %s", b)
	}
}

func TestCheckRateLimits(t *testing.T) {
	b := &fakeBackend{}
	s := NewServer("", b, "v", nil)
	now := time.Unix(1000, 0)
	s.now = func() time.Time { return now }
	h := s.Handler()
	post := func(name string) *httptest.ResponseRecorder {
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, httptest.NewRequest("POST", "/v1/controllers/"+name+"/check", nil))
		return rr
	}
	if rr := post("ddns"); rr.Code != 200 {
		t.Fatalf("first: %d %s", rr.Code, rr.Body)
	}
	rr := post("ddns")
	var er ErrorResponse
	_ = json.Unmarshal(rr.Body.Bytes(), &er)
	if rr.Code != 429 || er.Error.Code != CodeUnavailable || !strings.Contains(er.Error.Hint, "retry in") || rr.Header().Get("Retry-After") == "" {
		t.Fatalf("per-controller limit: %d %s", rr.Code, rr.Body)
	}
	if rr := post("off"); rr.Code != 200 {
		t.Fatalf("other controller must be allowed: %d", rr.Code)
	}
	now = now.Add(11 * time.Second)
	if rr := post("ddns"); rr.Code != 200 {
		t.Fatalf("after interval: %d %s", rr.Code, rr.Body)
	}

	// Concurrency: hold the semaphore as a running check would.
	s.checkSem <- struct{}{}
	rr = post("off")
	_ = json.Unmarshal(rr.Body.Bytes(), &er)
	if rr.Code != 429 || er.Error.Hint != "a check is already running; retry shortly" {
		t.Fatalf("concurrent: %d %s", rr.Code, rr.Body)
	}
	<-s.checkSem
}

func TestClientMapsTooManyRequests(t *testing.T) {
	if codeForStatus(http.StatusTooManyRequests) != CodeUnavailable {
		t.Fatal("429 must map to unavailable")
	}
}

func TestSecretsCapMapsToInvalidArgument(t *testing.T) {
	s := NewServer("", &capBackend{}, "v", nil)
	rr := httptest.NewRecorder()
	req := httptest.NewRequest("PUT", "/v1/secrets/x", strings.NewReader(`{"value":"v"}`))
	s.Handler().ServeHTTP(rr, req)
	var er ErrorResponse
	_ = json.Unmarshal(rr.Body.Bytes(), &er)
	if rr.Code != 400 || er.Error.Code != CodeInvalidArgument {
		t.Fatalf("%d %s", rr.Code, rr.Body)
	}
}

type capBackend struct{ fakeBackend }

func (*capBackend) PutSecret(string, []byte) (secrets.Info, error) {
	return secrets.Info{}, fmt.Errorf("%w (limit 32)", runtime.ErrTooManySecrets)
}

func TestWatchStreamsChanges(t *testing.T) {
	c, _ := serve(t, &fakeBackend{})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var got []string
	stop := errors.New("enough")
	err := c.(Watcher).Watch(ctx, func(ch runtime.Change) error {
		got = append(got, ch.Kind+"/"+ch.Name)
		if len(got) == 2 {
			return stop
		}
		return nil
	})
	if !errors.Is(err, stop) {
		t.Fatalf("Watch: %v", err)
	}
	if want := "Event/ddns.1 Controller/node"; strings.Join(got, " ") != want {
		t.Fatalf("got %v, want %s", got, want)
	}
}

func (f *fakeBackend) Notify(kind runtime.EventKind, message string) (runtime.Event, error) {
	if message == "" {
		return runtime.Event{}, runtime.ErrInvalidNotification
	}
	return runtime.Event{Controller: runtime.NotifySource, Kind: kind, Reason: runtime.ReasonNotification, Message: message}, nil
}

func TestNotify(t *testing.T) {
	c, _ := serve(t, &fakeBackend{})
	n, ok := c.(Notifier)
	if !ok {
		t.Fatal("client is not a Notifier")
	}
	e, err := n.Notify(context.Background(), "", "hello")
	if err != nil || e.Kind != runtime.EventNormal || e.Message != "hello" {
		t.Fatalf("%+v %v", e, err)
	}
	if _, err := n.Notify(context.Background(), runtime.EventWarning, ""); err == nil || err.(*Error).Code != CodeInvalidArgument {
		t.Fatalf("empty message: %v", err)
	}
}
