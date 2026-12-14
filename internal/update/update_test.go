package update

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cristiansteib/hearthctl/internal/safefs"
)

func TestParseAndCompare(t *testing.T) {
	for _, s := range []string{"dev", "abc123-dirty", "1.2", "v1.2.3.4", "v01.2.3", "v1.2.3-", "v1.2.3-a..b", "", "v1.2.x"} {
		if !IsDevBuild(s) {
			t.Errorf("%q should be a dev build", s)
		}
	}
	for _, s := range []string{"v1.2.3-4-gdeadbee", "v1.2.3-4-gdeadbee-dirty", "v1.2.3-dirty"} {
		if !IsDevBuild(s) {
			t.Errorf("git describe %q should be a dev build", s)
		}
	}
	for _, s := range []string{"v1.2.3", "1.2.3", "v0.0.1-rc.1", "v1.0.0+build.5", "v1.0.0-alpha-1"} {
		if IsDevBuild(s) {
			t.Errorf("%q should parse", s)
		}
	}
	ordered := []string{"v0.9.9", "v1.0.0-alpha", "v1.0.0-alpha.1", "v1.0.0-alpha.beta", "v1.0.0-beta", "v1.0.0-beta.2", "v1.0.0-beta.11", "v1.0.0-rc.1", "v1.0.0", "v1.0.1", "v1.10.0", "v2.0.0"}
	for i := range ordered {
		for j := range ordered {
			want := 0
			if i < j {
				want = -1
			} else if i > j {
				want = 1
			}
			if got := CompareVersions(ordered[i], ordered[j]); got != want {
				t.Errorf("compare(%s,%s)=%d want %d", ordered[i], ordered[j], got, want)
			}
		}
	}
	if CompareVersions("dev", "v0.0.1") != -1 || CompareVersions("v1.0.0+a", "v1.0.0+b") != 0 {
		t.Error("dev/build-metadata compare")
	}
}

func TestAssetNames(t *testing.T) {
	if got := AssetName("v1.2.3", "linux", assetArch("arm", "7")); got != "hearthctl_1.2.3_linux_armv7.tar.gz" {
		t.Error(got)
	}
	if assetArch("arm", "") != "armv6" || assetArch("arm64", "") != "arm64" {
		t.Error("arch mapping")
	}
	if !ValidRepo("cristiansteib/hearthctl") || ValidRepo("a/../b") || ValidRepo("nope") || ValidRepo("a/b/c") {
		t.Error("ValidRepo")
	}
}

func TestChecksumsAndSignature(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	data := []byte(strings.Repeat("a", 64) + "  hearthctl_1.0.0_linux_amd64.tar.gz\n" + strings.Repeat("B", 64) + " *other.tar.gz\n")
	m, err := ParseChecksums(data)
	if err != nil || m["hearthctl_1.0.0_linux_amd64.tar.gz"] != strings.Repeat("a", 64) || m["other.tar.gz"] != strings.Repeat("b", 64) {
		t.Fatalf("%v %v", m, err)
	}
	for _, bad := range []string{"", "xyz  f\n", strings.Repeat("a", 64) + "  ../f\n", strings.Repeat("a", 64) + "  f\n" + strings.Repeat("a", 64) + "  f\n"} {
		if _, err := ParseChecksums([]byte(bad)); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	sig := []byte(base64.StdEncoding.EncodeToString(ed25519.Sign(priv, data)) + "\n")
	if err := VerifySignature(pub, data, sig); err != nil {
		t.Fatal(err)
	}
	if VerifySignature(pub, append(data, 'x'), sig) == nil || VerifySignature(pub, data, []byte("!!")) == nil {
		t.Fatal("tampered data or bad signature accepted")
	}
	if _, err := PublicKey(); err != nil {
		t.Fatalf("embedded key: %v", err)
	}
}

type entry struct {
	name string
	typ  byte
	body string
}

func makeTarGz(t *testing.T, entries ...entry) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	for _, e := range entries {
		h := &tar.Header{Name: e.name, Typeflag: e.typ, Mode: 0o755, Size: int64(len(e.body))}
		if e.typ == tar.TypeSymlink {
			h.Linkname, h.Size = "/etc/passwd", 0
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(e.body)); err != nil {
			t.Fatal(err)
		}
	}
	tw.Close()
	zw.Close()
	return buf.Bytes()
}

func TestExtractBinary(t *testing.T) {
	var out bytes.Buffer
	ar := makeTarGz(t, entry{"../hearthctl", tar.TypeReg, "evil"}, entry{"LICENSE", tar.TypeReg, "mit"}, entry{"./hearthctl", tar.TypeReg, "BIN"})
	if err := ExtractBinary(bytes.NewReader(ar), &out, 100); err != nil || out.String() != "BIN" {
		t.Fatalf("%q %v", out.String(), err)
	}
	cases := map[string][]byte{
		"missing": makeTarGz(t, entry{"README.md", tar.TypeReg, "x"}),
		"symlink": makeTarGz(t, entry{"hearthctl", tar.TypeSymlink, ""}),
		"toobig":  makeTarGz(t, entry{"hearthctl", tar.TypeReg, strings.Repeat("x", 101)}),
		"notgz":   []byte("plain"),
	}
	for name, ar := range cases {
		if err := ExtractBinary(bytes.NewReader(ar), &bytes.Buffer{}, 100); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestDiscoveryETag(t *testing.T) {
	var hits, notMod int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		if r.Header.Get("User-Agent") == "" || r.Header.Get("Accept") != "application/vnd.github+json" {
			t.Errorf("headers: %v", r.Header)
		}
		switch r.URL.Path {
		case "/repos/o/r/releases/latest":
			if r.Header.Get("If-None-Match") == `"e1"` {
				notMod++
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("ETag", `"e1"`)
			fmt.Fprint(w, `{"tag_name":"v1.2.0","draft":false,"prerelease":false}`)
		case "/repos/o/r/releases":
			fmt.Fprint(w, `[{"tag_name":"v1.3.0-rc.1","prerelease":true},{"tag_name":"v1.4.0","draft":true},{"tag_name":"v1.2.0"},{"tag_name":"nightly"}]`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	d := Discovery{HTTP: srv.Client(), APIBase: srv.URL}
	ctx := context.Background()

	l, err := d.Latest(ctx, "o/r", false, "")
	if err != nil || l.Tag != "v1.2.0" || l.ETag != `"e1"` {
		t.Fatalf("%+v %v", l, err)
	}
	l, err = d.Latest(ctx, "o/r", false, l.ETag)
	if err != nil || !l.NotModified || l.ETag != `"e1"` || notMod != 1 {
		t.Fatalf("%+v %v", l, err)
	}
	if l, err = d.Latest(ctx, "o/r", true, ""); err != nil || l.Tag != "v1.3.0-rc.1" {
		t.Fatalf("prerelease: %+v %v", l, err)
	}
	if _, err = d.Latest(ctx, "o/missing", false, ""); !errors.Is(err, ErrNoRelease) {
		t.Fatalf("404: %v", err)
	}
	if _, err = d.Latest(ctx, "bad", false, ""); err == nil {
		t.Fatal("invalid repo accepted")
	}
}

func TestDirRefusesSymlinks(t *testing.T) {
	base := t.TempDir()
	outside := filepath.Join(base, "outside")
	os.WriteFile(outside, []byte("secret"), 0o600)
	d := Dir(filepath.Join(base, "update"))
	if err := d.WriteRequest(Request{Version: "v1.0.0"}); err != nil {
		t.Fatal(err)
	}
	if r, err := d.ReadRequest(); err != nil || r.Version != "v1.0.0" {
		t.Fatalf("%+v %v", r, err)
	}
	// A symlinked result.jsonc is replaced, not followed.
	os.Symlink(outside, filepath.Join(string(d), ResultFile))
	if err := d.WriteResult(Result{Version: "v1"}); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(outside); string(b) != "secret" {
		t.Fatal("write followed a symlink")
	}
	os.Symlink(outside, filepath.Join(string(d), BadVersionFile))
	if _, err := d.BadVersions(); err == nil {
		t.Fatal("read followed a symlink")
	}
	// A symlinked update dir is refused.
	link := Dir(filepath.Join(base, "link"))
	os.Symlink(base, string(link))
	if err := link.WriteResult(Result{}); err == nil {
		t.Fatal("symlinked dir accepted")
	}
	if _, err := Dir(filepath.Join(base, "none")).ReadResult(); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing: %v", err)
	}
}

func TestRequestDirSafe(t *testing.T) {
	base := t.TempDir()
	outside := filepath.Join(t.TempDir(), "secret")
	os.WriteFile(outside, []byte(`{"version":"v9.9.9"}`), 0o600)
	dir := filepath.Join(base, "update")
	d := Dir(dir)
	if err := d.WriteRequest(Request{Version: "v1.0.0"}); err != nil {
		t.Fatal(err)
	}
	rd, err := OpenRequestDir(dir, os.Getuid())
	if err != nil {
		t.Fatal(err)
	}
	if r, err := rd.Read(); err != nil || r.Version != "v1.0.0" {
		t.Fatalf("%+v %v", r, err)
	}
	if err := rd.Remove(); err != nil {
		t.Fatal(err)
	}
	if _, err := rd.Read(); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("after remove: %v", err)
	}
	if err := rd.Remove(); err != nil {
		t.Fatalf("remove missing: %v", err)
	}
	// symlinked or hard-linked request.jsonc, oversized request: refused.
	os.Symlink(outside, filepath.Join(dir, RequestFile))
	if _, err := rd.Read(); !errors.Is(err, safefs.ErrUnsafe) {
		t.Fatalf("symlink: %v", err)
	}
	os.Remove(filepath.Join(dir, RequestFile))
	os.Link(outside, filepath.Join(dir, RequestFile))
	if _, err := rd.Read(); !errors.Is(err, safefs.ErrUnsafe) {
		t.Fatalf("hardlink: %v", err)
	}
	os.Remove(filepath.Join(dir, RequestFile))
	os.WriteFile(filepath.Join(dir, RequestFile), []byte(strings.Repeat(" ", 5000)), 0o644)
	if _, err := rd.Read(); err == nil {
		t.Fatal("oversized request accepted")
	}
	rd.Close()
	// wrong owner, symlinked dir: refused.
	if _, err := OpenRequestDir(dir, os.Getuid()+1); !errors.Is(err, safefs.ErrUnsafe) {
		t.Fatalf("owner: %v", err)
	}
	os.Symlink(dir, filepath.Join(base, "link"))
	if _, err := OpenRequestDir(filepath.Join(base, "link"), -1); !errors.Is(err, safefs.ErrUnsafe) {
		t.Fatalf("symlinked dir: %v", err)
	}
}

// ---- installer ----

type fakeHost struct {
	mu        sync.Mutex
	active    bool
	activeErr error
	restarts  int // systemctl restart calls
	nrestarts int // systemd's NRestarts
	calls     []string
	sanity    func(path string) ([]byte, error)
	health    func(restarts int) (string, error)
	// overrides for the stability checks
	controllers int
	reconciles  int64
	configErr   string
	healthHook  func(h *Health, polls int)
	polls       int
}

func (h *fakeHost) run(_ context.Context, name string, args ...string) ([]byte, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.calls = append(h.calls, name+" "+strings.Join(args, " "))
	if name == "systemctl" {
		switch args[0] {
		case "is-active":
			if h.activeErr != nil {
				return nil, h.activeErr
			}
			if !h.active {
				return []byte("inactive\n"), errors.New("exit status 3")
			}
			return []byte("active\n"), nil
		case "restart":
			h.restarts++
		case "show":
			return []byte(fmt.Sprintf("%d\n", h.nrestarts)), nil
		}
		return nil, nil
	}
	return h.sanity(name)
}

func (h *fakeHost) healthFn(context.Context) (Health, error) {
	h.mu.Lock()
	n := h.restarts
	h.polls++
	polls := h.polls
	ctrl, rec, cerr := h.controllers, h.reconciles, h.configErr
	h.mu.Unlock()
	v, err := h.health(n)
	if err != nil {
		return Health{}, err
	}
	hl := Health{Version: v, StartedAt: time.Unix(int64(1000+n), 0), Controllers: 1, ReconcilesOK: 1, ConfigError: cerr}
	if ctrl != 0 {
		hl.Controllers = ctrl
	}
	if rec != 0 {
		hl.ReconcilesOK = rec
	}
	if h.healthHook != nil {
		h.healthHook(&hl, polls)
	}
	return hl, nil
}

type relFixture struct {
	srv     *httptest.Server
	pub     ed25519.PublicKey
	archive []byte
	sumsMod func([]byte) []byte
}

func newRelease(t *testing.T, tag, arch, binary string) *relFixture {
	t.Helper()
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	f := &relFixture{pub: pub, archive: makeTarGz(t, entry{"hearthctl", tar.TypeReg, binary}, entry{"LICENSE", tar.TypeReg, "MIT"})}
	asset := AssetName(tag, "linux", arch)
	sum := sha256.Sum256(f.archive)
	sums := []byte(hex.EncodeToString(sum[:]) + "  " + asset + "\n")
	sig := base64.StdEncoding.EncodeToString(ed25519.Sign(priv, sums))
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/" + tag + "/" + ChecksumsFile:
			b := sums
			if f.sumsMod != nil {
				b = f.sumsMod(b)
			}
			w.Write(b)
		case "/" + tag + "/" + SignatureFile:
			fmt.Fprintln(w, sig)
		case "/" + tag + "/" + asset:
			w.Write(f.archive)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func newInstaller(t *testing.T, f *relFixture, h *fakeHost) (*Installer, string) {
	t.Helper()
	root := t.TempDir()
	bin := filepath.Join(root, "bin", "hearthctl")
	os.MkdirAll(filepath.Dir(bin), 0o755)
	os.WriteFile(bin, []byte("OLD"), 0o755)
	return &Installer{
		ReleaseBase: f.srv.URL, HTTP: f.srv.Client(), PublicKey: f.pub,
		BinPath: bin, StateDir: filepath.Join(root, "state"), LockPath: filepath.Join(root, "update.lock"),
		GOOS: "linux", Arch: "arm64",
		Run: h.run, Health: h.healthFn, HealthTimeout: 200 * time.Millisecond, PollInterval: 5 * time.Millisecond,
		StabilityWindow: 40 * time.Millisecond,
	}, bin
}

func okSanity(v string) func(string) ([]byte, error) {
	return func(string) ([]byte, error) {
		return []byte(`{"version":"` + v + `","goos":"linux","goarch":"arm64"}`), nil
	}
}

func readFile(t *testing.T, p string) string {
	t.Helper()
	b, _ := os.ReadFile(p)
	return string(b)
}

func newVersionAfterRestart(v string) func(int) (string, error) {
	return func(n int) (string, error) {
		if n == 0 {
			return "v1.1.0", nil
		}
		return v, nil
	}
}

func privPath(in *Installer, name string) string { return filepath.Join(in.StateDir, PrivateDir, name) }

func TestInstallSuccess(t *testing.T) {
	f := newRelease(t, "v1.2.0", "arm64", "NEW")
	h := &fakeHost{active: true, sanity: okSanity("v1.2.0"), health: newVersionAfterRestart("v1.2.0")}
	in, bin := newInstaller(t, f, h)
	res, err := in.Install(context.Background(), "v1.2.0", "v1.1.0")
	if err != nil || !res.Success || !res.Restarted || res.RolledBack {
		t.Fatalf("%+v %v", res, err)
	}
	if readFile(t, bin) != "NEW" || readFile(t, privPath(in, PrevBinaryFile)) != "OLD" {
		t.Fatal("binary not swapped / backup missing")
	}
	if fi, _ := os.Stat(bin); fi.Mode().Perm() != 0o755 {
		t.Fatalf("mode %v", fi.Mode())
	}
	if r, _ := in.Results().ReadResult(); !r.Success || r.Version != "v1.2.0" || r.Previous != "v1.1.0" {
		t.Fatalf("result.jsonc %+v", r)
	}
	// layout: state 0755 with a world-readable result, private 0700 with no marker left
	for p, want := range map[string]os.FileMode{in.StateDir: 0o755, filepath.Join(in.StateDir, PrivateDir): 0o700, filepath.Join(in.StateDir, ResultFile): 0o644, privPath(in, PrevBinaryFile): 0o600} {
		if fi, err := os.Stat(p); err != nil || fi.Mode().Perm() != want {
			t.Errorf("%s: %v %v want %v", p, fi, err, want)
		}
	}
	if _, err := os.Stat(privPath(in, PendingFile)); !os.IsNotExist(err) {
		t.Fatal("pending marker left behind")
	}
	if ents, _ := os.ReadDir(filepath.Dir(bin)); len(ents) != 1 {
		t.Fatalf("temp files left: %v", ents)
	}
	if !slices.Contains(h.calls, "systemctl show -p NRestarts --value hearthctl.service") {
		t.Fatalf("NRestarts not checked: %v", h.calls)
	}
}

func TestInstallInactiveServiceSkipsRestart(t *testing.T) {
	f := newRelease(t, "v1.2.0", "arm64", "NEW")
	h := &fakeHost{sanity: okSanity("v1.2.0"), health: func(int) (string, error) { return "", errors.New("down") }}
	in, bin := newInstaller(t, f, h)
	if res, err := in.Install(context.Background(), "v1.2.0", "v1.1.0"); err != nil || res.Restarted || h.restarts != 0 {
		t.Fatalf("%+v %v", res, err)
	}
	if readFile(t, bin) != "NEW" {
		t.Fatal("not swapped")
	}
}

func TestInstallServiceStateErrorChangesNothing(t *testing.T) {
	f := newRelease(t, "v1.2.0", "arm64", "NEW")
	h := &fakeHost{activeErr: errors.New("dbus down"), sanity: okSanity("v1.2.0"), health: newVersionAfterRestart("v1.2.0")}
	in, bin := newInstaller(t, f, h)
	res, err := in.Install(context.Background(), "v1.2.0", "v1.1.0")
	if err == nil || res.Success || readFile(t, bin) != "OLD" || h.restarts != 0 {
		t.Fatalf("%+v %v bin=%q", res, err, readFile(t, bin))
	}
}

func TestInstallRollbackOnUnhealthy(t *testing.T) {
	cases := map[string]func(h *fakeHost){
		"old version":    func(h *fakeHost) { h.health = func(int) (string, error) { return "v1.1.0", nil } },
		"no controllers": func(h *fakeHost) { h.controllers = -1 },
		"no reconcile":   func(h *fakeHost) { h.reconciles = -1 },
		"config error":   func(h *fakeHost) { h.configErr = "bad yaml" },
		"never healthy":  func(h *fakeHost) { h.health = func(int) (string, error) { return "", errors.New("x") } },
		"crash in window": func(h *fakeHost) {
			h.healthHook = func(hl *Health, polls int) { hl.StartedAt = hl.StartedAt.Add(time.Duration(polls)) }
		},
		"version flips": func(h *fakeHost) {
			h.healthHook = func(hl *Health, polls int) {
				if polls > 1 {
					hl.Version = "v1.1.0"
				}
			}
		},
		"systemd restarts": func(h *fakeHost) { h.healthHook = func(*Health, int) { h.nrestarts++ } },
	}
	for name, mod := range cases {
		t.Run(name, func(t *testing.T) {
			f := newRelease(t, "v1.2.0", "arm64", "NEW")
			h := &fakeHost{active: true, sanity: okSanity("v1.2.0"), health: newVersionAfterRestart("v1.2.0")}
			mod(h)
			in, bin := newInstaller(t, f, h)
			res, err := in.Install(context.Background(), "v1.2.0", "v1.1.0")
			var se *StepError
			if !errors.As(err, &se) || res.Success || !res.RolledBack {
				t.Fatalf("%+v %v", res, err)
			}
			if readFile(t, bin) != "OLD" || h.restarts != 2 {
				t.Fatalf("not rolled back: bin=%q restarts=%d", readFile(t, bin), h.restarts)
			}
			if !in.Results().IsBad("v1.2.0") {
				t.Fatal("bad version not recorded")
			}
			if r, _ := in.Results().ReadResult(); r.Success || !r.RolledBack || r.Error == "" {
				t.Fatalf("result.jsonc %+v", r)
			}
			if _, err := os.Stat(privPath(in, PendingFile)); !os.IsNotExist(err) {
				t.Fatal("pending marker left after rollback")
			}
		})
	}
}

func TestInstallRefusesTamperedBackup(t *testing.T) {
	f := newRelease(t, "v1.2.0", "arm64", "NEW")
	h := &fakeHost{active: true, sanity: okSanity("v1.2.0")}
	in, bin := newInstaller(t, f, h)
	h.health = func(n int) (string, error) {
		os.WriteFile(privPath(in, PrevBinaryFile), []byte("EVIL"), 0o600)
		return "v1.1.0", nil
	}
	_, err := in.Install(context.Background(), "v1.2.0", "v1.1.0")
	var se *StepError
	if !errors.As(err, &se) || !strings.Contains(err.Error(), "modified") || readFile(t, bin) == "EVIL" {
		t.Fatalf("%v bin=%q", err, readFile(t, bin))
	}
	// The restore failed, so the marker stays for --recover.
	if _, err := os.Stat(privPath(in, PendingFile)); err != nil {
		t.Fatalf("pending marker: %v", err)
	}
}

func TestInstallVerificationFailuresLeaveBinary(t *testing.T) {
	cases := map[string]func(*relFixture, *Installer, *fakeHost){
		"bad signature": func(f *relFixture, _ *Installer, _ *fakeHost) {
			f.sumsMod = func(b []byte) []byte { return append(b, '\n') }
		},
		"wrong key": func(_ *relFixture, in *Installer, _ *fakeHost) {
			in.PublicKey, _, _ = ed25519.GenerateKey(rand.Reader)
		},
		"checksum mismatch": func(f *relFixture, _ *Installer, _ *fakeHost) {
			f.archive = append([]byte{}, f.archive[:len(f.archive)-1]...)
		},
		"no asset for arch": func(_ *relFixture, in *Installer, _ *fakeHost) { in.Arch = "armv6" },
		"sanity exits nonzero": func(_ *relFixture, _ *Installer, h *fakeHost) {
			h.sanity = func(string) ([]byte, error) { return nil, exitErr(t, 3) }
		},
		"transient enoent": func(_ *relFixture, _ *Installer, h *fakeHost) {
			h.sanity = func(string) ([]byte, error) { return nil, fs.ErrNotExist }
		},
		"transient timeout": func(_ *relFixture, _ *Installer, h *fakeHost) {
			h.sanity = func(string) ([]byte, error) { return nil, context.DeadlineExceeded }
		},
		"transient killed": func(_ *relFixture, _ *Installer, h *fakeHost) {
			h.sanity = func(string) ([]byte, error) { return nil, errors.New("signal: killed") }
		},
		"sanity wrong ver": func(_ *relFixture, _ *Installer, h *fakeHost) { h.sanity = okSanity("v9.9.9") },
	}
	for name, mod := range cases {
		t.Run(name, func(t *testing.T) {
			f := newRelease(t, "v1.2.0", "arm64", "NEW")
			h := &fakeHost{active: true, sanity: okSanity("v1.2.0"), health: func(int) (string, error) { return "v1.2.0", nil }}
			in, bin := newInstaller(t, f, h)
			mod(f, in, h)
			res, err := in.Install(context.Background(), "v1.2.0", "v1.1.0")
			if err == nil || res.Success {
				t.Fatal("install succeeded")
			}
			if readFile(t, bin) != "OLD" || h.restarts != 0 {
				t.Fatalf("binary touched: %q restarts=%d", readFile(t, bin), h.restarts)
			}
			if r, _ := in.Results().ReadResult(); r.Success || r.Error == "" {
				t.Fatalf("result.jsonc %+v", r)
			}
			wantBad := strings.HasPrefix(name, "sanity")
			if in.Results().IsBad("v1.2.0") != wantBad {
				t.Fatalf("bad-versions.jsonc: %v", wantBad)
			}
			if ents, _ := os.ReadDir(filepath.Dir(bin)); len(ents) != 1 {
				t.Fatalf("temp files left: %v", ents)
			}
		})
	}
}

func TestInstallRefusesDevTarget(t *testing.T) {
	in := &Installer{StateDir: t.TempDir(), LockPath: filepath.Join(t.TempDir(), "l")}
	if _, err := in.Install(context.Background(), "dev", "v1.0.0"); err == nil {
		t.Fatal("dev target accepted")
	}
	if bad, _ := in.Results().BadVersions(); !slices.Equal(bad, nil) {
		t.Fatal(bad)
	}
}

// Two concurrent self-updates (path unit + a manual run): the second fails
// fast instead of sharing temp files or the backup with the first.
func TestInstallConcurrentFailsFast(t *testing.T) {
	fa := newRelease(t, "v1.2.0", "arm64", "BIN-v1.2.0")
	fb := newRelease(t, "v1.3.0", "arm64", "BIN-v1.3.0")
	inSanity, release := make(chan struct{}), make(chan struct{})
	realSanity := func(path string) ([]byte, error) {
		b, _ := os.ReadFile(path)
		return []byte(`{"version":"` + string(b)[4:] + `","goos":"linux"}`), nil
	}
	ha := &fakeHost{sanity: func(p string) ([]byte, error) {
		close(inSanity)
		<-release
		return realSanity(p)
	}}
	hb := &fakeHost{sanity: realSanity}
	ina, bin := newInstaller(t, fa, ha)
	inb, _ := newInstaller(t, fb, hb)
	inb.BinPath, inb.StateDir, inb.LockPath = bin, ina.StateDir, ina.LockPath

	var wg sync.WaitGroup
	var ea error
	wg.Go(func() { _, ea = ina.Install(context.Background(), "v1.2.0", "v1.1.0") })
	<-inSanity
	_, eb := inb.Install(context.Background(), "v1.3.0", "v1.1.0")
	close(release)
	wg.Wait()
	if ea != nil || !errors.Is(eb, ErrBusy) {
		t.Fatalf("A=%v B=%v", ea, eb)
	}
	if readFile(t, bin) != "BIN-v1.2.0" || ina.Results().IsBad("v1.3.0") {
		t.Fatalf("bin=%q", readFile(t, bin))
	}
	if r, _ := ina.Results().ReadResult(); !r.Success || r.Version != "v1.2.0" {
		t.Fatalf("B overwrote the result: %+v", r)
	}
}

func TestRecoverInterruptedUpdate(t *testing.T) {
	f := newRelease(t, "v1.2.0", "arm64", "NEW")
	h := &fakeHost{active: true, sanity: okSanity("v1.2.0"), health: newVersionAfterRestart("v1.2.0")}
	in, bin := newInstaller(t, f, h)

	// Nothing pending.
	if _, ok, err := in.Recover(context.Background()); ok || err != nil {
		t.Fatalf("%v %v", ok, err)
	}

	// Simulate power loss right after the swap: marker + backup, new binary in place.
	stop := errors.New("power loss")
	h.health = func(int) (string, error) { return "", stop }
	h.activeErr = nil
	in.Health = func(context.Context) (Health, error) { panic(stop) }
	func() {
		defer func() { recover() }()
		in.Install(context.Background(), "v1.2.0", "v1.1.0")
	}()
	if readFile(t, bin) != "NEW" {
		t.Fatal("setup: not swapped")
	}
	if _, err := os.Stat(privPath(in, PendingFile)); err != nil {
		t.Fatalf("setup: no marker: %v", err)
	}
	// The killed process released its lock; a new install refuses to go on
	// before recovering.
	in.Health = h.healthFn
	if _, err := in.Install(context.Background(), "v1.2.0", "v1.1.0"); err == nil || !strings.Contains(err.Error(), "interrupted") {
		t.Fatalf("install over a pending marker: %v", err)
	}
	if readFile(t, bin) != "OLD" || !in.Results().IsBad("v1.2.0") {
		t.Fatalf("not recovered: bin=%q", readFile(t, bin))
	}

	// Again, this time through Recover.
	in.Results().WriteFile(BadVersionFile, nil, 0o644)
	os.WriteFile(bin, []byte("NEW"), 0o755)
	sum := sha256.Sum256([]byte("OLD"))
	in.writePending(mustPriv(t, in), Pending{Version: "v1.2.0", Previous: "v1.1.0", PreviousSHA256: hex.EncodeToString(sum[:])})
	res, ok, err := in.Recover(context.Background())
	if err != nil || !ok || !res.RolledBack || res.Success || readFile(t, bin) != "OLD" {
		t.Fatalf("%+v %v %v bin=%q", res, ok, err, readFile(t, bin))
	}
	if !in.Results().IsBad("v1.2.0") {
		t.Fatal("target not marked bad")
	}
	if r, _ := in.Results().ReadResult(); !r.RolledBack || !strings.Contains(r.Error, "interrupted") {
		t.Fatalf("result %+v", r)
	}
	if _, err := os.Stat(privPath(in, PendingFile)); !os.IsNotExist(err) {
		t.Fatal("marker not cleared")
	}
	if _, ok, _ := in.Recover(context.Background()); ok {
		t.Fatal("recovered twice")
	}
}

func mustPriv(t *testing.T, in *Installer) *safefs.Dir {
	t.Helper()
	p, err := in.openState()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.Close() })
	return p
}

func TestStateDirRefusesSymlink(t *testing.T) {
	f := newRelease(t, "v1.2.0", "arm64", "NEW")
	h := &fakeHost{sanity: okSanity("v1.2.0")}
	in, bin := newInstaller(t, f, h)
	target := t.TempDir()
	os.Symlink(target, in.StateDir)
	if _, err := in.Install(context.Background(), "v1.2.0", "v1.1.0"); !errors.Is(err, safefs.ErrUnsafe) {
		t.Fatalf("%v", err)
	}
	if ents, _ := os.ReadDir(target); len(ents) != 0 || readFile(t, bin) != "OLD" {
		t.Fatalf("wrote through the symlink: %v", ents)
	}
}

func TestStabilityWindowEnv(t *testing.T) {
	t.Setenv(EnvStability, "3s")
	in := &Installer{}
	in.defaults()
	if in.StabilityWindow != 3*time.Second || in.Deadline != 12*time.Minute {
		t.Fatalf("%v %v", in.StabilityWindow, in.Deadline)
	}
	t.Setenv(EnvStability, "")
	in = &Installer{}
	in.defaults()
	if in.StabilityWindow != 45*time.Second {
		t.Fatal(in.StabilityWindow)
	}
}

func exitErr(t *testing.T, code int) error {
	t.Helper()
	err := exec.Command("sh", "-c", fmt.Sprintf("exit %d", code)).Run()
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		t.Fatalf("no exit error: %v", err)
	}
	return fmt.Errorf("run: %w", err)
}

func TestRecoverMarksBadOnlyWhenSwapped(t *testing.T) {
	for _, swapped := range []bool{true, false} {
		t.Run(fmt.Sprintf("swapped=%v", swapped), func(t *testing.T) {
			f := newRelease(t, "v1.2.0", "arm64", "NEW")
			h := &fakeHost{sanity: okSanity("v1.2.0"), health: newVersionAfterRestart("v1.2.0")}
			in, bin := newInstaller(t, f, h)
			priv := mustPriv(t, in)
			if _, err := in.backup(priv); err != nil { // backs up "OLD"
				t.Fatal(err)
			}
			if swapped {
				os.WriteFile(bin, []byte("NEW"), 0o755)
			}
			sum := sha256.Sum256([]byte("OLD"))
			in.writePending(priv, Pending{Version: "v1.2.0", Previous: "v1.1.0", PreviousSHA256: hex.EncodeToString(sum[:])})
			res, ok, err := in.Recover(context.Background())
			if err != nil || !ok || !res.RolledBack || readFile(t, bin) != "OLD" {
				t.Fatalf("%+v %v %v", res, ok, err)
			}
			if got := in.Results().IsBad("v1.2.0"); got != swapped {
				t.Fatalf("IsBad = %v, want %v", got, swapped)
			}
		})
	}
}

func TestInstallHungHealthRollsBackPromptly(t *testing.T) {
	f := newRelease(t, "v1.2.0", "arm64", "NEW")
	h := &fakeHost{active: true, sanity: okSanity("v1.2.0"), health: newVersionAfterRestart("v1.2.0")}
	in, bin := newInstaller(t, f, h)
	in.StabilityWindow = 5 * time.Second
	var calls int
	in.Health = func(ctx context.Context) (Health, error) {
		calls++
		if calls > 1 { // first call passes waitVersion, later ones hang
			<-ctx.Done()
			return Health{}, ctx.Err()
		}
		return h.healthFn(ctx)
	}
	start := time.Now()
	res, err := in.Install(context.Background(), "v1.2.0", "v1.1.0")
	if err == nil || !res.RolledBack || readFile(t, bin) != "OLD" {
		t.Fatalf("%+v %v", res, err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("rollback took %s", d)
	}
}
