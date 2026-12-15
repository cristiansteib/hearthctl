package cli

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cristiansteib/hearthctl/internal/api"
	"github.com/cristiansteib/hearthctl/internal/update"
)

func fakeReleaseAPI(t *testing.T, tag string) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/cristiansteib/hearthctl/releases/latest" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprintf(w, `{"tag_name":%q}`, tag)
	}))
	t.Cleanup(srv.Close)
	t.Setenv(update.EnvAPIBase, srv.URL)
}

// runAs fakes the euid and running executable; the root-only update state
// dir and lock live in a temp dir (returned as an update.Dir).
func runAs(t *testing.T, euid int, exe string) update.Dir {
	t.Helper()
	g, x, b, sd, lp, ro := selfUpdateGeteuid, selfUpdateExecutable, selfUpdateBinPath, selfUpdateStateDir, selfUpdateLockPath, selfUpdateRequestOwner
	t.Cleanup(func() {
		selfUpdateGeteuid, selfUpdateExecutable, selfUpdateBinPath, selfUpdateStateDir, selfUpdateLockPath, selfUpdateRequestOwner = g, x, b, sd, lp, ro
	})
	tmp := t.TempDir()
	selfUpdateGeteuid = func() int { return euid }
	selfUpdateExecutable = func() (string, error) { return exe, nil }
	selfUpdateBinPath = exe
	selfUpdateStateDir = filepath.Join(tmp, "hearthctl-update")
	selfUpdateLockPath = filepath.Join(tmp, "update.lock")
	selfUpdateRequestOwner = func() int { return os.Getuid() }
	return update.Dir(selfUpdateStateDir)
}

func execVersion(t *testing.T, version string, args ...string) result {
	t.Helper()
	var out, errb strings.Builder
	code := run(args, strings.NewReader(""), &out, &errb, version)
	return result{code, out.String(), errb.String()}
}

func TestSelfUpdateCheck(t *testing.T) {
	setupEnv(t)
	fakeReleaseAPI(t, "v1.2.0")
	runAs(t, 1000, "/x")
	var o SelfUpdateOutput
	r := execVersion(t, "v1.1.0", "self-update", "--check", "--json")
	r.decode(t, &o)
	if r.code != 0 || o.Latest != "v1.2.0" || !o.UpdateAvailable || o.DevBuild {
		t.Fatalf("%+v %+v", r, o)
	}
	r = execVersion(t, "dev", "self-update", "--check", "--json")
	o = SelfUpdateOutput{}
	r.decode(t, &o)
	if r.code != 0 || o.UpdateAvailable || !o.DevBuild {
		t.Fatalf("dev: %+v", o)
	}
}

func TestSelfUpdateRefusals(t *testing.T) {
	dir := t.TempDir()
	setupEnv(t)
	t.Setenv("HEARTHCTL_STATE_DIR", dir)
	fakeReleaseAPI(t, "v1.2.0")

	runAs(t, 1000, "/usr/local/bin/hearthctl")
	r := execVersion(t, "v1.1.0", "self-update", "--json")
	if e := r.errDoc(t); r.code != ExitPermission || e.Hint != "sudo hearthctl self-update" {
		t.Fatalf("non-root: %+v", r)
	}

	runAs(t, 0, filepath.Join(dir, "hearthctl"))
	selfUpdateBinPath = "/usr/local/bin/hearthctl"
	r = execVersion(t, "v1.1.0", "self-update", "--json")
	if e := r.errDoc(t); r.code != ExitUsage || !strings.Contains(e.Hint, "mise upgrade hearthctl") {
		t.Fatalf("mise copy: %+v", r)
	}

	results := runAs(t, 0, filepath.Join(dir, "hearthctl"))
	if err := os.WriteFile(filepath.Join(dir, "hearthctl"), []byte("bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		version string
		args    []string
		want    string
	}{
		"downgrade":  {"v1.3.0", []string{"--version", "v1.2.0"}, "allow-downgrade"},
		"dev build":  {"dev", nil, "replace this dev build"},
		"bad target": {"v1.0.0", []string{"--version", "latest"}, "release tag"},
	} {
		r := execVersion(t, tc.version, append([]string{"self-update", "--json"}, tc.args...)...)
		if e := r.errDoc(t); r.code != ExitUsage || e.Code != api.CodeInvalidArgument || !strings.Contains(e.Hint, tc.want) {
			t.Errorf("%s: %+v", name, r)
		}
	}

	var o SelfUpdateOutput
	r = execVersion(t, "v1.2.0", "self-update", "--json")
	r.decode(t, &o)
	if r.code != 0 || o.Updated || o.Message != "already up to date" {
		t.Fatalf("same version: %+v", r)
	}

	// --from-request: nothing pending, then a bad version is skipped and the request consumed.
	o = SelfUpdateOutput{}
	r = execVersion(t, "v1.1.0", "self-update", "--from-request", "--json")
	r.decode(t, &o)
	if r.code != 0 || o.Updated || !strings.Contains(o.Message, "no pending") {
		t.Fatalf("no request: %+v", r)
	}
	ud := update.Dir(filepath.Join(dir, "update"))
	ud.WriteRequest(update.Request{Version: "v1.2.0"})
	ud.AddBadVersion("v1.2.0", "test", time.Time{}) // in the daemon-writable dir: ignored
	results.AddBadVersion("v1.2.0", "test", time.Time{})
	o = SelfUpdateOutput{}
	r = execVersion(t, "v1.1.0", "self-update", "--from-request", "--json")
	r.decode(t, &o)
	if r.code != 0 || o.Updated || !strings.Contains(o.Message, "bad-versions") {
		t.Fatalf("bad request: %+v", r)
	}
	if _, err := ud.ReadRequest(); err == nil {
		t.Fatal("request file not removed")
	}

	// A unit refresh request runs the refresh (not an install), even for the
	// running version, and is consumed.
	refreshed := 0
	ru := selfUpdateRefreshUnits
	t.Cleanup(func() { selfUpdateRefreshUnits = ru })
	selfUpdateRefreshUnits = func(context.Context) error { refreshed++; return nil }
	ud.WriteRequest(update.Request{Version: "v1.1.0", RefreshUnits: true})
	o = SelfUpdateOutput{}
	r = execVersion(t, "v1.1.0", "self-update", "--from-request", "--json")
	r.decode(t, &o)
	if r.code != 0 || o.Updated || refreshed != 1 || o.Message != "service units refreshed" {
		t.Fatalf("refresh request: %+v refreshed=%d", r, refreshed)
	}
	if _, err := ud.ReadRequest(); err == nil {
		t.Fatal("refresh request not removed")
	}
}

func TestVersionJSONFields(t *testing.T) {
	r := exec(t, "", "version", "--json")
	var m map[string]any
	r.decode(t, &m)
	for _, k := range []string{"version", "goos", "goarch", "goarm", "asset"} {
		if _, ok := m[k]; !ok {
			t.Errorf("missing %q in %v", k, m)
		}
	}
}

func TestSelfUpdateHumanOutputHasNoPlaceholders(t *testing.T) {
	dir := t.TempDir()
	setupEnv(t)
	t.Setenv("HEARTHCTL_STATE_DIR", dir)
	fakeReleaseAPI(t, "v1.9.0")
	results := runAs(t, 0, "/usr/local/bin/hearthctl")

	// --version: nothing was queried, so no "latest" row; the target is shown.
	r := execVersion(t, "v1.2.0", "self-update", "--version", "v1.2.0")
	if r.code != 0 || strings.Contains(r.out, "latest") || strings.Contains(r.out, ": -") ||
		!strings.Contains(r.out, "target") || !strings.Contains(r.out, "v1.2.0") || !strings.Contains(r.out, "already up to date") {
		t.Fatalf("--version: %+v", r)
	}

	// --from-request: the target comes from the request file.
	ud := update.Dir(filepath.Join(dir, "update"))
	ud.WriteRequest(update.Request{Version: "v1.2.0"})
	results.AddBadVersion("v1.2.0", "test", time.Time{})
	r = execVersion(t, "v1.1.0", "self-update", "--from-request")
	if r.code != 0 || strings.Contains(r.out, "latest") || strings.Contains(r.out, ": -") || !strings.Contains(r.out, "target") || !strings.Contains(r.out, "bad-versions") {
		t.Fatalf("--from-request: %+v", r)
	}
	r = execVersion(t, "v1.1.0", "self-update", "--from-request")
	if r.code != 0 || strings.Contains(r.out, "latest") || strings.Contains(r.out, "update available") || !strings.Contains(r.out, "no pending") {
		t.Fatalf("no request: %+v", r)
	}

	// Default and --check query GitHub, so "latest" is real.
	r = execVersion(t, "v1.9.0", "self-update")
	if r.code != 0 || !strings.Contains(r.out, "latest") || !strings.Contains(r.out, "v1.9.0") || strings.Contains(r.out, ": -") {
		t.Fatalf("default: %+v", r)
	}
	r = execVersion(t, "v1.1.0", "self-update", "--check")
	if r.code != 0 || !strings.Contains(r.out, "latest") || !strings.Contains(r.out, "v1.9.0") || !strings.Contains(r.out, "yes") {
		t.Fatalf("--check: %+v", r)
	}
}
