package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/cristiansteib/hearthctl/internal/api"
	_ "github.com/cristiansteib/hearthctl/internal/controllers/ddns"
	_ "github.com/cristiansteib/hearthctl/internal/controllers/selfupdate"
	"github.com/cristiansteib/hearthctl/internal/resources"
	"github.com/cristiansteib/hearthctl/internal/secrets"
)

type result struct {
	code int
	out  string
	err  string
}

func (r result) decode(t *testing.T, v any) {
	t.Helper()
	dec := json.NewDecoder(strings.NewReader(r.out))
	if err := dec.Decode(v); err != nil {
		t.Fatalf("stdout is not JSON: %v\n%s", err, r.out)
	}
	if dec.More() {
		t.Fatalf("stdout holds more than one JSON document:\n%s", r.out)
	}
}

func (r result) errDoc(t *testing.T) api.Error {
	t.Helper()
	var er api.ErrorResponse
	r.decode(t, &er)
	if er.Error.Code == "" {
		t.Fatalf("no error code in %s", r.out)
	}
	return er.Error
}

func exec(t *testing.T, stdin string, args ...string) result {
	t.Helper()
	var out, errb bytes.Buffer
	code := run(args, strings.NewReader(stdin), &out, &errb, "test")
	return result{code, out.String(), errb.String()}
}

func setupEnv(t *testing.T) (cfgPath, secretsDir string) {
	t.Helper()
	dir := t.TempDir()
	cfgPath = filepath.Join(dir, "etc", "config.yaml")
	secretsDir = filepath.Join(dir, "creds")
	t.Setenv("HEARTHCTL_CONFIG", cfgPath)
	t.Setenv("HEARTHCTL_SECRETS_DIR", secretsDir)
	t.Setenv("HEARTHCTL_STATE_DIR", filepath.Join(dir, "state"))
	t.Setenv("HEARTHCTL_SOCKET", filepath.Join(dir, "no-daemon.sock"))
	t.Setenv("CREDENTIALS_DIRECTORY", "")
	return
}

func TestExitCodeMapping(t *testing.T) {
	cases := map[string]int{
		api.CodeInvalidArgument:  2,
		api.CodeNotFound:         3,
		api.CodeUnavailable:      4,
		api.CodePermissionDenied: 5,
		api.CodeTimeout:          6,
		CodeNotReady:             7,
		CodeConflict:             8,
		api.CodeInternal:         1,
		"something_else":         1,
	}
	for code, want := range cases {
		if got := exitCode(&api.Error{Code: code}); got != want {
			t.Errorf("%s: got %d want %d", code, got, want)
		}
	}
	if exitCode(nil) != 0 {
		t.Error("nil should be 0")
	}
	if got := exitCode(&exitError{code: 7}); got != 7 {
		t.Errorf("exitError: %d", got)
	}
}

func TestNormalize(t *testing.T) {
	err := normalize(fmt.Errorf("wrap: %w", os.ErrPermission))
	ae, ok := err.(*api.Error)
	if !ok || ae.Code != api.CodePermissionDenied || !strings.Contains(ae.Hint, "sudo") {
		t.Fatalf("permission: %#v", err)
	}
	orig := &api.Error{Code: api.CodeUnavailable, Message: "down", Hint: "start it"}
	if got := normalize(fmt.Errorf("x: %w", orig)); got != error(orig) {
		t.Errorf("api.Error must pass through as-is, got %#v", got)
	}
	if ae := normalize(os.ErrNotExist).(*api.Error); ae.Code != api.CodeInternal {
		t.Errorf("default should be internal: %v", ae)
	}
}

func TestPrinterErrors(t *testing.T) {
	var out, errb bytes.Buffer
	p := &printer{json: true, out: &out, err: &errb}
	code := p.fail(&api.Error{Code: api.CodeNotFound, Message: "nope", Hint: "try x"})
	if code != 3 || errb.Len() != 0 {
		t.Fatalf("json: code=%d stderr=%q", code, errb.String())
	}
	var er api.ErrorResponse
	if err := json.Unmarshal(out.Bytes(), &er); err != nil || er.Error.Hint != "try x" || er.Error.Code != "not_found" {
		t.Fatalf("bad doc %s %v", out.String(), err)
	}
	out.Reset()
	p = &printer{json: false, out: &out, err: &errb}
	code = p.fail(&api.Error{Code: api.CodeUnavailable, Message: "down", Hint: "start it"})
	if code != 4 || out.Len() != 0 || !strings.Contains(errb.String(), "error: down") || !strings.Contains(errb.String(), "hint: start it") {
		t.Fatalf("human: code=%d out=%q err=%q", code, out.String(), errb.String())
	}
}

func TestUnknownCommandAndFlag(t *testing.T) {
	setupEnv(t)
	r := exec(t, "", "--json", "bogus")
	if r.code != 2 || r.errDoc(t).Code != api.CodeInvalidArgument {
		t.Fatalf("unknown command: %+v", r)
	}
	r = exec(t, "", "version", "--json", "--nope")
	if r.code != 2 || r.errDoc(t).Hint == "" {
		t.Fatalf("unknown flag: %+v", r)
	}
	r = exec(t, "", "config", "--json", "bogus")
	if r.code != 2 {
		t.Fatalf("unknown subcommand: %+v", r)
	}
	for _, gone := range [][]string{{"controller", "list"}, {"ddns", "check"}, {"events"}, {"ui"}} {
		if r = exec(t, "", append(gone, "--json")...); r.code != 2 {
			t.Errorf("removed command %v still runs: %+v", gone, r)
		}
	}
	r = exec(t, "", "bogus")
	if r.code != 2 || r.out != "" || !strings.Contains(r.err, "error:") {
		t.Fatalf("human unknown command: %+v", r)
	}
}

func TestVersion(t *testing.T) {
	r := exec(t, "", "version", "--json")
	var v VersionOutput
	r.decode(t, &v)
	if r.code != 0 || v.Version != "test" {
		t.Fatalf("%+v %+v", r, v)
	}
}

func TestSchemaCoversEveryCommand(t *testing.T) {
	r := exec(t, "", "schema")
	if r.code != 0 {
		t.Fatalf("%+v", r)
	}
	var doc SchemaDoc
	r.decode(t, &doc)
	have := map[string]SchemaCommand{}
	for _, c := range doc.Commands {
		have[c.Path] = c
	}
	var walk func(c *cobra.Command)
	walk = func(c *cobra.Command) {
		for _, s := range c.Commands() {
			if s.Name() == "help" || s.Name() == "completion" || s.Hidden {
				continue
			}
			path := strings.TrimPrefix(s.CommandPath(), "hearthctl ")
			sc, ok := have[path]
			if !ok {
				t.Errorf("schema is missing command %q", path)
			} else if sc.Output == "" || sc.NeedsDaemon == "" {
				t.Errorf("%q has incomplete metadata: %+v", path, sc)
			}
			walk(s)
		}
	}
	walk(newRoot(&cliEnv{}))
	for _, want := range []string{"status", "enable", "auth cloudflare", "create", "check", "patch", "get", "config init", "schema", "tui", "logs"} {
		if _, ok := have[want]; !ok {
			t.Errorf("expected %q in schema", want)
		}
	}
	for _, gone := range []string{"ddns add-record", "controller enable", "events", "ui", "daemon"} {
		if _, ok := have[gone]; ok {
			t.Errorf("hidden/deprecated %q must not be in schema", gone)
		}
	}
	add := have["create"]
	if len(add.Args) != 2 || add.Args[0].Name != "kind" || !add.Args[0].Required {
		t.Errorf("args: %+v", add.Args)
	}
	var zone *SchemaFlag
	for i := range add.Flags {
		if add.Flags[i].Name == "zone" {
			zone = &add.Flags[i]
		}
	}
	if zone == nil || zone.Type != "string" || zone.Description == "" {
		t.Errorf("zone flag: %+v", zone)
	}
	if len(doc.ExitCodes) != 9 || len(doc.GlobalFlags) != 5 {
		t.Errorf("exit codes %d global flags %d", len(doc.ExitCodes), len(doc.GlobalFlags))
	}
	if !have["enable"].Mutates || have["status"].Mutates || have["status"].NeedsDaemon != "yes" {
		t.Errorf("bad annotations")
	}
}

func TestDaemonDownIsUnavailable(t *testing.T) {
	setupEnv(t)
	r := exec(t, "", "status", "--json")
	e := r.errDoc(t)
	if r.code != 4 || e.Code != api.CodeUnavailable || e.Hint == "" {
		t.Fatalf("%+v %+v", r, e)
	}
}

func TestConfigInitShowValidate(t *testing.T) {
	cfgPath, _ := setupEnv(t)
	r := exec(t, "", "config", "init", "--json")
	var init ConfigInitOutput
	r.decode(t, &init)
	if r.code != 0 || !init.Created || init.Path != cfgPath {
		t.Fatalf("%+v", r)
	}
	if _, err := os.Stat(cfgPath); err != nil {
		t.Fatal(err)
	}
	// second init refuses without --force
	r = exec(t, "", "config", "init", "--json")
	if r.code != 2 || !strings.Contains(r.errDoc(t).Hint, "--force") {
		t.Fatalf("%+v", r)
	}
	if r = exec(t, "", "config", "init", "--force", "--json"); r.code != 0 {
		t.Fatalf("%+v", r)
	}
	r = exec(t, "", "config", "validate", "--json")
	var val ConfigValidateOutput
	r.decode(t, &val)
	if r.code != 0 || !val.Valid {
		t.Fatalf("%+v", r)
	}
	r = exec(t, "", "config", "show", "--json")
	var show ConfigShowOutput
	r.decode(t, &show)
	if r.code != 0 || !show.Exists || show.Controllers["ddns"].Enabled {
		t.Fatalf("%+v %+v", r, show)
	}
	r = exec(t, "", "config", "path", "--json")
	var cp ConfigPathOutput
	r.decode(t, &cp)
	if cp.Config != cfgPath || !cp.Exists {
		t.Fatalf("%+v", cp)
	}
}

func TestRecordAndControllerVerbs(t *testing.T) {
	setupEnv(t)
	// No zone and no daemon: zones cannot be discovered (not root), so the
	// error says so instead of guessing.
	r := exec(t, "", "create", "rec", "Home.Example.com.", "--json")
	if r.code != 4 || !strings.Contains(r.errDoc(t).Hint, "spec.zone") {
		t.Fatalf("missing zone: %+v", r)
	}
	r = exec(t, "", "create", "rec", "home.example.com", "--zone", "example.com", "--type", "A", "--create", "--json")
	var out ResourceApplyOutput
	r.decode(t, &out)
	if r.code != 0 || out.Results[0].Action != "created" {
		t.Fatalf("%+v %+v", r, out)
	}
	// patch with the same values is a no-op
	r = exec(t, "", "patch", "rec/home.example.com", "-p", `{"spec":{"type":"A","create":true}}`, "--json")
	out = ResourceApplyOutput{}
	r.decode(t, &out)
	if r.code != 0 || out.Results[0].Action != "unchanged" {
		t.Fatalf("idempotent: %+v", r)
	}
	// bad zone relation rejected by ddns validation
	if r = exec(t, "", "create", "rec", "home.other.org", "--zone", "example.com", "--json"); r.code != 2 {
		t.Fatalf("expected validation failure: %+v", r)
	}
	if r = exec(t, "", "patch", "ctl/ddns", "-p", `{"spec":{"settings":{"interval":"10m","sources":{"quorum":1}}}}`, "--json"); r.code != 0 {
		t.Fatalf("settings: %+v", r)
	}
	if r = exec(t, "", "patch", "ctl/ddns", "-p", `{"spec":{"settings":{"interval":"5s"}}}`, "--json"); r.code != 2 {
		t.Fatalf("short interval: %+v", r)
	}
	if r = exec(t, "", "enable", "nope", "--json"); r.code != 3 {
		t.Fatalf("unknown controller: %+v", r)
	}
	if r = exec(t, "", "enable", "ddns", "--json"); r.code != 0 {
		t.Fatalf("enable: %+v", r)
	}
	r = exec(t, "", "get", "controllers", "--json")
	var l resources.List
	r.decode(t, &l)
	if r.code != 0 || len(l.Items) != 5 || l.Items[1].Metadata.Name != "ddns" || l.Items[1].Status != nil ||
		l.Items[1].SpecJSON.(map[string]any)["enabled"] != true {
		t.Fatalf("get controllers: %+v", r)
	}
	if r = exec(t, "", "delete", "rec", "home.example.com", "--json"); r.code != 0 {
		t.Fatalf("delete: %+v", r)
	}
	if r = exec(t, "", "delete", "rec", "home.example.com", "--json"); r.code != 3 {
		t.Fatalf("delete missing: %+v", r)
	}
	if r = exec(t, "", "disable", "ddns", "--json"); r.code != 0 {
		t.Fatalf("disable: %+v", r)
	}
}

func fakeCloudflare(t *testing.T, status string, zones ...string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Header.Get("Authorization") != "Bearer good-token" {
			w.WriteHeader(http.StatusUnauthorized)
			fmt.Fprint(w, `{"success":false,"errors":[{"code":1000,"message":"Invalid API Token"}],"result":null}`)
			return
		}
		switch {
		case strings.HasSuffix(r.URL.Path, "/user/tokens/verify"):
			fmt.Fprintf(w, `{"success":true,"errors":[],"result":{"id":"tok123","status":%q}}`, status)
		case strings.HasSuffix(r.URL.Path, "/zones"):
			var zs []string
			for i, z := range zones {
				zs = append(zs, fmt.Sprintf(`{"id":"z%d","name":%q,"status":"active"}`, i, z))
			}
			fmt.Fprintf(w, `{"success":true,"errors":[],"result":[%s],"result_info":{"page":1,"per_page":50,"total_pages":1,"count":%d,"total_count":%d}}`, strings.Join(zs, ","), len(zs), len(zs))
		default:
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"success":false,"errors":[{"code":7003,"message":"not found"}]}`)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// asRoot makes the CLI behave as euid 0 with an existing "hearthctl" service
// user, recording chown calls instead of performing them.
func asRoot(t *testing.T) *[]string {
	t.Helper()
	var chowned []string
	oldE, oldL, oldC := geteuid, lookupUser, chownFile
	geteuid = func() int { return 0 }
	lookupUser = func(name string) (*user.User, error) {
		if name != ServiceUser {
			return nil, user.UnknownUserError(name)
		}
		return &user.User{Username: name, Uid: "4242", Gid: "4343"}, nil
	}
	chownFile = func(f *os.File, uid, gid int) error {
		chowned = append(chowned, fmt.Sprintf("%s %d:%d", f.Name(), uid, gid))
		return nil
	}
	t.Cleanup(func() { geteuid, lookupUser, chownFile = oldE, oldL, oldC })
	return &chowned
}

func TestAuthNoDaemonNonRootIsUnavailable(t *testing.T) {
	_, secretsDir := setupEnv(t)
	old := geteuid
	geteuid = func() int { return 1000 }
	t.Cleanup(func() { geteuid = old })
	for _, args := range [][]string{{"auth", "remove", "cloudflare", "--json"}} {
		r := exec(t, "", args...)
		e := r.errDoc(t)
		if r.code != 4 || e.Code != api.CodeUnavailable || e.Hint == "" {
			t.Fatalf("%v: %+v %+v", args, r, e)
		}
	}
	srv := fakeCloudflare(t, "active", "example.com")
	cloudflareBaseURL = srv.URL
	t.Cleanup(func() { cloudflareBaseURL = "" })
	r := exec(t, "good-token\n", "auth", "cloudflare", "--token-stdin", "--json")
	if r.code != 4 || r.errDoc(t).Code != api.CodeUnavailable {
		t.Fatalf("store: %+v", r)
	}
	if _, err := os.Stat(filepath.Join(secretsDir, "cloudflare-token")); err == nil {
		t.Fatal("non-root wrote credentials directly")
	}
	// status is read-only: reports "not stored" rather than failing.
	r = exec(t, "", "auth", "status", "--offline", "--json")
	var st AuthStatusOutput
	r.decode(t, &st)
	if r.code != 0 || st.Providers[0].Stored {
		t.Fatalf("status: %+v", r)
	}
}

func TestAuthCloudflareFlow(t *testing.T) {
	_, secretsDir := setupEnv(t)
	chowned := asRoot(t)
	srv := fakeCloudflare(t, "active", "example.com", "a.org")
	cloudflareBaseURL = srv.URL
	t.Cleanup(func() { cloudflareBaseURL = "" })

	// non-interactive without a token: invalid_argument naming the flag
	r := exec(t, "", "auth", "cloudflare", "--json")
	if r.code != 2 || !strings.Contains(r.errDoc(t).Hint, "--token-stdin") {
		t.Fatalf("no token: %+v", r)
	}
	// bad token: refused, nothing stored
	r = exec(t, "bad-token\n", "auth", "cloudflare", "--token-stdin", "--json")
	if r.code != 2 {
		t.Fatalf("bad token: %+v", r)
	}
	if _, err := os.Stat(filepath.Join(secretsDir, "cloudflare-token.enc")); err == nil {
		t.Fatal("invalid token was stored")
	}
	r = exec(t, "good-token\n", "auth", "cloudflare", "--token-stdin", "--json")
	var out AuthCloudflareOutput
	r.decode(t, &out)
	if r.code != 0 || !out.Stored || !out.Verified || len(out.Zones) != 2 || out.Zones[0] != "a.org" || out.Method != "stdin" || out.Via != "file" {
		t.Fatalf("store: %+v %+v", r, out)
	}
	// The directory, then the new file before it is renamed into place.
	if len(*chowned) != 2 || (*chowned)[0] != secretsDir+" 4242:4343" ||
		!strings.Contains((*chowned)[1], "/.cloudflare-token.enc.tmp-") || !strings.HasSuffix((*chowned)[1], " 4242:4343") {
		t.Fatalf("chown to service user: %v", *chowned)
	}
	if strings.Contains(r.out, "good-token") || strings.Contains(r.err, "good-token") {
		t.Fatal("token leaked in output")
	}
	// Encrypted at rest: the file never holds the token; the store decrypts it.
	if b, err := os.ReadFile(filepath.Join(secretsDir, "cloudflare-token.enc")); err != nil || strings.Contains(string(b), "good-token") {
		t.Fatalf("stored file: %q %v", b, err)
	}
	b, err := (&cliEnv{}).store().Get(secrets.CloudflareToken)
	if err != nil || string(b) != "good-token" {
		t.Fatalf("stored secret: %q %v", b, err)
	}

	r = exec(t, "", "auth", "status", "--json")
	var st AuthStatusOutput
	r.decode(t, &st)
	if r.code != 0 || len(st.Providers) != 1 || !st.Providers[0].Stored || !st.Providers[0].Verified || strings.Contains(r.out, "good-token") {
		t.Fatalf("status: %+v %+v", r, st)
	}
	r = exec(t, "", "auth", "status", "--offline", "--json")
	st = AuthStatusOutput{}
	r.decode(t, &st)
	if !st.Providers[0].Stored || st.Providers[0].Verified {
		t.Fatalf("offline: %+v", st)
	}

	r = exec(t, "", "auth", "remove", "cloudflare", "--json")
	var rm AuthRemoveOutput
	r.decode(t, &rm)
	if r.code != 0 || !rm.Removed {
		t.Fatalf("remove: %+v", r)
	}
	r = exec(t, "", "auth", "remove", "cloudflare", "--json")
	rm = AuthRemoveOutput{}
	r.decode(t, &rm)
	if r.code != 0 || rm.Removed || rm.Via != "file" {
		t.Fatalf("remove again: %+v", r)
	}
	if r = exec(t, "", "auth", "remove", "gcp", "--json"); r.code != 3 {
		t.Fatalf("unknown provider: %+v", r)
	}
}

func TestAuthInactiveTokenRefused(t *testing.T) {
	setupEnv(t)
	asRoot(t)
	srv := fakeCloudflare(t, "disabled", "example.com")
	cloudflareBaseURL = srv.URL
	t.Cleanup(func() { cloudflareBaseURL = "" })
	r := exec(t, "good-token", "auth", "cloudflare", "--token-stdin", "--json")
	if r.code != 2 || !strings.Contains(r.errDoc(t).Message, "not active") {
		t.Fatalf("%+v", r)
	}
}

func TestPermissionDeniedMapping(t *testing.T) {
	dir := t.TempDir()
	ro := filepath.Join(dir, "ro")
	if err := os.Mkdir(ro, 0o500); err != nil {
		t.Fatal(err)
	}
	if os.Geteuid() == 0 {
		t.Skip("root bypasses permission checks")
	}
	t.Setenv("HEARTHCTL_CONFIG", filepath.Join(ro, "sub", "config.yaml"))
	t.Setenv("HEARTHCTL_SOCKET", filepath.Join(dir, "x.sock"))
	r := exec(t, "", "config", "init", "--json")
	e := r.errDoc(t)
	if r.code != 5 || e.Code != api.CodePermissionDenied || !strings.Contains(e.Hint, "sudo") {
		t.Fatalf("%+v %+v", r, e)
	}
}

func TestConfigEditsKeepComments(t *testing.T) {
	cfgPath, _ := setupEnv(t)
	if r := exec(t, "", "config", "init", "--json"); r.code != 0 {
		t.Fatalf("init: %+v", r)
	}
	for _, args := range [][]string{
		{"patch", "ctl/ddns", "-p", `{"spec":{"enabled":true,"dryRun":true}}`},
		{"create", "rec", "home.example.com", "--zone", "example.com", "--create"},
		{"patch", "ctl/ddns", "-p", `{"spec":{"settings":{"interval":"10m","sources":{"quorum":1}}}}`},
		{"patch", "rec/home.example.com", "-p", `{"spec":{"ttl":120}}`},
		{"disable", "selfupdate"},
	} {
		if r := exec(t, "", append(args, "--json")...); r.code != 0 {
			t.Fatalf("%v: %+v", args, r)
		}
	}
	b, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	got := string(b)
	// Every comment line of the template, in order, plus key order.
	pos := 0
	for _, line := range strings.Split(defaultConfigTemplate, "\n") {
		l := strings.TrimSpace(line)
		if !strings.HasPrefix(l, "#") {
			continue
		}
		i := strings.Index(got[pos:], l)
		if i < 0 {
			t.Fatalf("comment %q lost or reordered in:\n%s", l, got)
		}
		pos += i + len(l)
	}
	order := []string{"apiVersion:", "daemon:", "controllers:", "ddns:", "enabled: true", "dryRun: true", "spec:", "interval: 10m", "ipv4:", "ipv6:", "records:", "name: home.example.com", "ttl: 120", "sources:", "quorum: 1", "selfupdate:", "enabled: false", "auto: true"}
	pos = 0
	for _, k := range order {
		i := strings.Index(got[pos:], k)
		if i < 0 {
			t.Fatalf("key %q missing or out of order in:\n%s", k, got)
		}
		pos += i + len(k)
	}
}
