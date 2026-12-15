package cli

import (
	"context"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cristiansteib/hearthctl/internal/api"
	"github.com/cristiansteib/hearthctl/internal/providers/cloudflare"
	"github.com/cristiansteib/hearthctl/internal/runtime"
	"github.com/cristiansteib/hearthctl/internal/secrets"
)

// fakeDaemon is an api.Backend backed by a real FileStore, so the CLI is
// exercised end to end over a real unix socket.
type fakeDaemon struct {
	store     *secrets.EncryptedStore
	checkErr  string
	checkedOK bool
	zones     []cloudflare.Zone
	zonesErr  error
}

func (f *fakeDaemon) CloudflareZones(context.Context) ([]cloudflare.Zone, error) {
	return f.zones, f.zonesErr
}

func (f *fakeDaemon) Health() runtime.HealthInfo { return runtime.HealthInfo{} }
func (f *fakeDaemon) Statuses() []runtime.ControllerStatus {
	return nil
}
func (f *fakeDaemon) Status(string) (runtime.ControllerStatus, bool) {
	return runtime.ControllerStatus{}, false
}
func (f *fakeDaemon) Trigger(context.Context, string, time.Duration) (runtime.ControllerStatus, error) {
	return runtime.ControllerStatus{}, runtime.ErrUnknownController
}
func (f *fakeDaemon) Events(string, int) []runtime.Event { return nil }
func (f *fakeDaemon) Reload() error                      { return nil }
func (f *fakeDaemon) Watch() (<-chan runtime.Change, func()) {
	return make(chan runtime.Change), func() {}
}
func (f *fakeDaemon) Check(_ context.Context, name string) (runtime.ControllerStatus, error) {
	f.checkedOK = true
	if name != "ddns" {
		return runtime.ControllerStatus{}, runtime.ErrUnknownController
	}
	st := runtime.ControllerStatus{Name: name, DryRun: true, Phase: runtime.PhaseReady, Conditions: []runtime.Condition{}}
	if f.checkErr != "" {
		st.LastError, st.Phase, st.ConsecutiveFailures = f.checkErr, runtime.PhaseDegraded, 1
	}
	return st, nil
}
func (f *fakeDaemon) ListSecrets() ([]secrets.Info, error) { return f.store.List() }
func (f *fakeDaemon) PutSecret(name string, v []byte) (secrets.Info, error) {
	if err := f.store.Put(name, v); err != nil {
		return secrets.Info{}, err
	}
	return f.store.Stat(name)
}
func (f *fakeDaemon) DeleteSecret(name string) error { return f.store.Delete(name) }

// startFakeDaemon serves on a short socket path and points the CLI at it.
func startFakeDaemon(t *testing.T, secretsDir string) *fakeDaemon {
	t.Helper()
	dir, err := os.MkdirTemp("", "hc")
	if err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(dir, "h.sock")
	t.Setenv("HEARTHCTL_SOCKET", sock)
	d := &fakeDaemon{store: secrets.NewEncryptedStore(secretsDir, (&cliEnv{}).keyLoader())}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- api.NewServer(sock, d, "test", slog.New(slog.DiscardHandler)).WithCheckInterval(0).Serve(ctx)
	}()
	t.Cleanup(func() { cancel(); <-done; os.RemoveAll(dir) })
	for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if c, err := net.Dial("unix", sock); err == nil {
			c.Close()
			return d
		}
		if time.Now().After(deadline) {
			t.Fatal("fake daemon did not start")
		}
	}
}

func TestAuthThroughDaemon(t *testing.T) {
	_, secretsDir := setupEnv(t)
	old := geteuid
	geteuid = func() int { return 1000 } // a plain group member: must not touch files itself
	t.Cleanup(func() { geteuid = old })
	startFakeDaemon(t, secretsDir)
	srv := fakeCloudflare(t, "active", "example.com")
	cloudflareBaseURL = srv.URL
	t.Cleanup(func() { cloudflareBaseURL = "" })

	r := exec(t, "bad-token\n", "auth", "cloudflare", "--token-stdin", "--json")
	if r.code != 2 {
		t.Fatalf("bad token: %+v", r)
	}
	r = exec(t, "good-token\n", "auth", "cloudflare", "--token-stdin", "--json")
	var out AuthCloudflareOutput
	r.decode(t, &out)
	if r.code != 0 || !out.Stored || !out.Verified || out.Via != "daemon" || strings.Contains(r.out+r.err, "good-token") {
		t.Fatalf("store: %+v %+v", r, out)
	}
	if b, err := os.ReadFile(filepath.Join(secretsDir, "cloudflare-token.enc")); err != nil || strings.Contains(string(b), "good-token") {
		t.Fatalf("daemon did not store the token encrypted: %q %v", b, err)
	}
	if b, err := (&cliEnv{}).store().Get(secrets.CloudflareToken); err != nil || string(b) != "good-token" {
		t.Fatalf("stored token: %q %v", b, err)
	}

	r = exec(t, "", "auth", "status", "--offline", "--json")
	var st AuthStatusOutput
	r.decode(t, &st)
	if r.code != 0 || !st.Providers[0].Stored || st.Providers[0].Via != "daemon" || st.Providers[0].Source != "file" {
		t.Fatalf("status: %+v %+v", r, st)
	}

	r = exec(t, "", "auth", "remove", "cloudflare", "--json")
	var rm AuthRemoveOutput
	r.decode(t, &rm)
	if r.code != 0 || !rm.Removed || rm.Via != "daemon" {
		t.Fatalf("remove: %+v", r)
	}
	r = exec(t, "", "auth", "remove", "cloudflare", "--json")
	rm = AuthRemoveOutput{}
	r.decode(t, &rm)
	if r.code != 0 || rm.Removed {
		t.Fatalf("remove again: %+v", r)
	}
}

func TestCheckThroughDaemon(t *testing.T) {
	_, secretsDir := setupEnv(t)
	d := startFakeDaemon(t, secretsDir)

	r := exec(t, "", "check", "ddns", "--json")
	var out CheckOutput
	r.decode(t, &out)
	if r.code != 0 || !out.OK || !out.DryRun || out.Via != "daemon" || !d.checkedOK {
		t.Fatalf("%+v %+v", r, out)
	}

	d.checkErr = "NoCredentials: no cloudflare token"
	r = exec(t, "", "check", "ddns", "--json")
	out = CheckOutput{}
	r.decode(t, &out)
	if r.code != ExitNotReady || out.OK || out.Via != "daemon" || out.Error != d.checkErr {
		t.Fatalf("%+v %+v", r, out)
	}
}

func TestCheckInProcessWithoutDaemon(t *testing.T) {
	setupEnv(t)
	r := exec(t, "", "check", "ddns", "--json")
	var out CheckOutput
	r.decode(t, &out)
	if out.Via != "in-process" || !out.DryRun || out.OK {
		t.Fatalf("%+v %+v", r, out)
	}
}

// recordZone returns the zone of a managed record (via get).
func recordZone(t *testing.T, name string) string {
	t.Helper()
	r := exec(t, "", "get", "rec/"+name, "--json")
	if r.code != 0 {
		t.Fatalf("get %s: %+v", name, r)
	}
	var o struct {
		Spec map[string]any `json:"spec"`
	}
	r.decode(t, &o)
	z, _ := o.Spec["zone"].(string)
	return z
}

func TestCreateRecordZoneDiscoveryThroughDaemon(t *testing.T) {
	_, secretsDir := setupEnv(t)
	old := geteuid
	geteuid = func() int { return 1000 }
	t.Cleanup(func() { geteuid = old })
	d := startFakeDaemon(t, secretsDir)
	d.zones = []cloudflare.Zone{{Name: "example.com"}, {Name: "lab.example.com"}, {Name: "example.co.uk"}, {Name: "other.org"}}

	for name, zone := range map[string]string{"home.lab.example.com": "lab.example.com", "nas.example.co.uk": "example.co.uk", "www.example.com": "example.com"} {
		if r := exec(t, "", "create", "rec", name, "--json"); r.code != 0 {
			t.Fatalf("create %s: %+v", name, r)
		}
		if z := recordZone(t, name); z != zone {
			t.Fatalf("%s: zone %q, want %q", name, z, zone)
		}
	}

	r := exec(t, "", "create", "rec", "x.nomatch.net", "--json")
	e := r.errDoc(t)
	if r.code != 2 || e.Code != api.CodeInvalidArgument || !strings.Contains(e.Message, "example.co.uk, example.com, lab.example.com, other.org") || !strings.Contains(e.Message, "spec.zone") {
		t.Fatalf("no match: %+v %+v", r, e)
	}

	// An already-managed record keeps its zone without any lookup.
	d.zonesErr = secrets.ErrNotFound
	if r := exec(t, "", "patch", "rec/home.lab.example.com", "-p", `{"spec":{"ttl":60}}`, "--json"); r.code != 0 || recordZone(t, "home.lab.example.com") != "lab.example.com" {
		t.Fatalf("existing record: %+v", r)
	}
	// An explicit --zone never looks anything up.
	if r := exec(t, "", "create", "rec", "new.example.com", "--zone", "example.com", "--json"); r.code != 0 {
		t.Fatalf("explicit zone: %+v", r)
	}

	r = exec(t, "", "create", "rec", "brand.new.example.com", "--json")
	if e := r.errDoc(t); r.code != 3 || !strings.Contains(e.Hint, "hearthctl auth cloudflare") {
		t.Fatalf("no token: %+v %+v", r, e)
	}
	d.zonesErr = &cloudflare.APIError{StatusCode: 403, Code: 10000, Message: "Authentication error"}
	r = exec(t, "", "create", "rec", "brand.new.example.com", "--json")
	if e := r.errDoc(t); r.code != 5 || !strings.Contains(e.Hint, "hearthctl auth cloudflare") {
		t.Fatalf("rejected token: %+v %+v", r, e)
	}
}

func TestCreateRecordZoneDiscoveryWithoutDaemon(t *testing.T) {
	_, secretsDir := setupEnv(t)
	srv := fakeCloudflare(t, "active", "example.com", "lab.example.com")
	cloudflareBaseURL = srv.URL
	t.Cleanup(func() { cloudflareBaseURL = "" })

	// Non-root: cannot read the token and there is no daemon.
	old := geteuid
	geteuid = func() int { return 1000 }
	r := exec(t, "", "create", "rec", "home.lab.example.com", "--json")
	if e := r.errDoc(t); r.code != 4 || !strings.Contains(e.Hint, "--zone") {
		t.Fatalf("non-root: %+v %+v", r, e)
	}
	geteuid = old

	asRoot(t)
	r = exec(t, "", "create", "rec", "home.lab.example.com", "--json")
	if e := r.errDoc(t); r.code != 3 || !strings.Contains(e.Hint, "hearthctl auth cloudflare") {
		t.Fatalf("no token: %+v %+v", r, e)
	}
	if err := secrets.NewEncryptedStore(secretsDir, (&cliEnv{}).keyLoader()).Put(secrets.CloudflareToken, []byte("good-token\n")); err != nil {
		t.Fatal(err)
	}
	if r = exec(t, "", "create", "rec", "Home.Lab.Example.com.", "--json"); r.code != 0 || recordZone(t, "home.lab.example.com") != "lab.example.com" {
		t.Fatalf("root fallback: %+v", r)
	}
	if err := secrets.NewEncryptedStore(secretsDir, (&cliEnv{}).keyLoader()).Put(secrets.CloudflareToken, []byte("wrong")); err != nil {
		t.Fatal(err)
	}
	if r = exec(t, "", "create", "rec", "other.example.com", "--json"); r.code != 5 {
		t.Fatalf("rejected token: %+v", r)
	}
}

func TestE2ECrashHook(t *testing.T) {
	setupEnv(t)
	old := e2eCrashDaemon
	t.Cleanup(func() { e2eCrashDaemon = old })

	e2eCrashDaemon = "1"
	r := exec(t, "", "daemon")
	if r.code != 1 || !strings.Contains(r.err, "e2e crash hook") {
		t.Fatalf("daemon: %+v", r)
	}
	if _, err := os.Stat(os.Getenv("HEARTHCTL_SOCKET")); err == nil {
		t.Fatal("daemon started despite crash hook")
	}
	var v VersionOutput
	r = exec(t, "", "version", "--json")
	r.decode(t, &v)
	if r.code != 0 || v.Version != "test" {
		t.Fatalf("version: %+v", r)
	}
}

func (f *fakeDaemon) Notify(kind runtime.EventKind, message string) (runtime.Event, error) {
	return runtime.Event{Controller: runtime.NotifySource, Kind: kind, Reason: runtime.ReasonNotification, Message: message}, nil
}
