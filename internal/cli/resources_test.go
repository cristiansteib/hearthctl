package cli

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cristiansteib/hearthctl/internal/agentskill"
	"github.com/cristiansteib/hearthctl/internal/resources"
)

const resConfig = `apiVersion: hearthctl/v1
controllers:
  # keep me
  ddns:
    enabled: false
    spec:
      interval: 5m
      ipv4: true
      ipv6: false
      records:
        - zone: example.com
          name: home.example.com
          type: A
          proxied: false
          create: false
`

func setupResources(t *testing.T) string {
	t.Helper()
	cfg, _ := setupEnv(t)
	os.MkdirAll(filepath.Dir(cfg), 0o755)
	if err := os.WriteFile(cfg, []byte(resConfig), 0o660); err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestResourceVerbs(t *testing.T) {
	cfg := setupResources(t)

	r := exec(t, "", "api-resources", "--json")
	var ar APIResourcesOutput
	r.decode(t, &ar)
	if r.code != 0 || len(ar.Resources) != 4 {
		t.Fatalf("api-resources: %+v", r)
	}

	r = exec(t, "", "get", "rec")
	if r.code != 0 || !strings.Contains(r.out, "home.example.com") || !strings.Contains(r.out, "STATUS") || !strings.Contains(r.out, "Unknown") {
		t.Fatalf("get table: %+v", r)
	}
	r = exec(t, "", "get", "dnsrecords", "--json")
	var l resources.List
	r.decode(t, &l)
	if l.Kind != "List" || len(l.Items) != 1 || l.Items[0].Metadata.ResourceVersion == "" {
		t.Fatalf("get json: %s", r.out)
	}

	// get -o yaml round trip through apply = unchanged, file untouched.
	before, _ := os.ReadFile(cfg)
	y := exec(t, "", "get", "dnsrecords", "-o", "yaml")
	if y.code != 0 {
		t.Fatal(y)
	}
	r = exec(t, y.out, "apply", "-f", "-", "--json")
	var ao ResourceApplyOutput
	r.decode(t, &ao)
	if r.code != 0 || ao.Results[0].Action != "unchanged" {
		t.Fatalf("round trip: %+v", r)
	}
	ctl := exec(t, "", "get", "controllers", "-o", "yaml")
	if r = exec(t, ctl.out, "apply", "-f", "-"); r.code != 0 || strings.Count(r.out, "unchanged") != 2 {
		t.Fatalf("controllers round trip: %+v", r)
	}
	if after, _ := os.ReadFile(cfg); string(after) != string(before) {
		t.Fatal("round trip rewrote the config")
	}

	// Change ttl via sed-like edit -> configured.
	changed := strings.Replace(y.out, "ttl: 0", "ttl: 300", 1)
	if r = exec(t, changed, "apply", "-f", "-"); r.code != 0 || !strings.Contains(r.out, "dnsrecord/home.example.com configured") {
		t.Fatalf("apply ttl: %+v", r)
	}
	if b, _ := os.ReadFile(cfg); !strings.Contains(string(b), "ttl: 300") || !strings.Contains(string(b), "# keep me") {
		t.Fatalf("config: %s", b)
	}
	// Same old YAML again: its resourceVersion is stale -> conflict, exit 8.
	r = exec(t, y.out, "apply", "-f", "-", "--json")
	if r.code != ExitConflict || r.errDoc(t).Code != CodeConflict || !strings.Contains(r.errDoc(t).Hint, "get dnsrecord") {
		t.Fatalf("conflict: %+v", r)
	}

	// Unknown field -> invalid_argument with the path.
	r = exec(t, strings.Replace(changed, "ttl: 300", "tll: 300", 1), "apply", "-f", "-", "--json")
	if r.code != 2 || !strings.Contains(r.errDoc(t).Message, "spec.tll") {
		t.Fatalf("unknown field: %+v", r)
	}

	r = exec(t, "", "describe", "rec", "home.example.com")
	if r.code != 0 || !strings.Contains(r.out, "Spec:") || !strings.Contains(r.out, "ttl: 300") || !strings.Contains(r.out, "Events:") {
		t.Fatalf("describe: %+v", r)
	}
	r = exec(t, "", "describe", "rec", "nope.example.com", "--json")
	if r.code != 3 {
		t.Fatalf("describe missing: %+v", r)
	}
	if r = exec(t, "", "get", "pods", "--json"); r.code != 2 || !strings.Contains(r.errDoc(t).Hint, "api-resources") {
		t.Fatalf("unknown kind: %+v", r)
	}

	r = exec(t, "", "delete", "dnsrecord", "home.example.com", "--dry-run")
	if r.code != 0 || !strings.Contains(r.out, "(dry run)") || !strings.Contains(r.out, "stays in Cloudflare") {
		t.Fatalf("delete dry-run: %+v", r)
	}
	if r = exec(t, "", "delete", "dnsrecord", "home.example.com", "--resource-version", "0000000000000000", "--json"); r.code != ExitConflict {
		t.Fatalf("delete stale: %+v", r)
	}
	if r = exec(t, "", "delete", "dnsrecord", "home.example.com", "--json"); r.code != 0 {
		t.Fatalf("delete: %+v", r)
	}
	if r = exec(t, "", "get", "rec", "home.example.com", "--json"); r.code != 3 {
		t.Fatalf("deleted record still there: %+v", r)
	}
	if r = exec(t, "", "create", "rec", "home.example.com", "--zone", "example.com", "--json"); r.code != 0 {
		t.Fatalf("re-create: %+v", r)
	}
}

// fakeEditor installs an editor script that runs the given shell steps in
// order, one per invocation, and returns how to count invocations.
func fakeEditor(t *testing.T, steps ...string) func() int {
	t.Helper()
	dir := t.TempDir()
	counter := filepath.Join(dir, "n")
	var b strings.Builder
	b.WriteString("#!/bin/sh\nf=\"$1\"\nn=$(cat " + counter + " 2>/dev/null || echo 0)\nn=$((n+1))\necho $n > " + counter + "\ncp \"$f\" " + dir + "/seen$n\ncase $n in\n")
	for i, s := range steps {
		fmt.Fprintf(&b, "%d) %s ;;\n", i+1, s)
	}
	b.WriteString("esac\n")
	ed := filepath.Join(dir, "editor.sh")
	if err := os.WriteFile(ed, []byte(b.String()), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("VISUAL", "")
	t.Setenv("EDITOR", ed)
	old := editIsTTY
	editIsTTY = func(*cliEnv) bool { return true }
	t.Cleanup(func() { editIsTTY = old })
	return func() int {
		b, _ := os.ReadFile(counter)
		var n int
		fmt.Sscan(string(b), &n)
		return n
	}
}

func seen(t *testing.T, n int) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(filepath.Dir(os.Getenv("EDITOR")), fmt.Sprintf("seen%d", n)))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestEditErrorReopenLoop(t *testing.T) {
	cfg := setupResources(t)
	calls := fakeEditor(t,
		`sed -i 's/ttl: 0/ttl: 5/' "$f"`,   // invalid ttl -> reopened with # error:
		`sed -i 's/ttl: 5/ttl: 300/' "$f"`, // fixed -> applied
	)
	r := exec(t, "", "edit", "rec", "home.example.com")
	if r.code != 0 || calls() != 2 || !strings.Contains(r.out, "configured") {
		t.Fatalf("edit: %+v calls=%d", r, calls())
	}
	if s := seen(t, 2); !strings.HasPrefix(s, "# error: ") || !strings.Contains(s, "ttl 5") {
		t.Fatalf("second open lacks the error:\n%s", s)
	}
	if b, _ := os.ReadFile(cfg); !strings.Contains(string(b), "ttl: 300") {
		t.Fatalf("not applied: %s", b)
	}
}

func TestEditCancelAndNonTTY(t *testing.T) {
	cfg := setupResources(t)
	before, _ := os.ReadFile(cfg)
	fakeEditor(t, "true")
	r := exec(t, "", "edit", "rec", "home.example.com")
	if r.code != 0 || !strings.Contains(r.out, "Edit cancelled, no changes made.") {
		t.Fatalf("cancel: %+v", r)
	}
	if after, _ := os.ReadFile(cfg); string(after) != string(before) {
		t.Fatal("cancelled edit wrote")
	}
	// An error the user does not fix: exit with it, nothing written.
	fakeEditor(t, `sed -i 's/ttl: 0/ttl: 5/' "$f"`, "true")
	if r = exec(t, "", "edit", "rec", "home.example.com"); r.code != 2 {
		t.Fatalf("unfixed error: %+v", r)
	}
	if r = exec(t, "", "edit", "rec", "home.example.com", "--json"); r.code != 2 || !strings.Contains(r.errDoc(t).Hint, "apply -f") {
		t.Fatalf("--json edit: %+v", r)
	}
	editIsTTY = func(*cliEnv) bool { return false }
	if r = exec(t, "", "edit", "rec", "home.example.com"); r.code != 2 {
		t.Fatalf("non-tty edit: %+v", r)
	}
}

func TestEditConflictReopensCurrent(t *testing.T) {
	cfg := setupResources(t)
	// Round 1: someone else writes the config while the editor is open, and
	// the user changes create. Round 2: user re-applies on the fresh object.
	concurrent := fmt.Sprintf(`sed -i 's/create: false/create: true/' "$f"; sed -i 's/^\(        \)- zone: example.com/\1- zone: example.com\n\1  ttl: 600/' %s`, cfg)
	calls := fakeEditor(t, concurrent, `sed -i 's/create: false/create: true/' "$f"`)
	r := exec(t, "", "edit", "rec", "home.example.com")
	if r.code != 0 || calls() != 2 {
		t.Fatalf("edit: %+v calls=%d\n%s", r, calls(), seen(t, 2))
	}
	s := seen(t, 2)
	if !strings.Contains(s, "# error: ") || !strings.Contains(s, "conflict") && !strings.Contains(s, "changed since") ||
		!strings.Contains(s, "# your change (not applied):") || !strings.Contains(s, "ttl: 600") {
		t.Fatalf("conflict reopen:\n%s", s)
	}
	b, _ := os.ReadFile(cfg)
	if !strings.Contains(string(b), "ttl: 600") || !strings.Contains(string(b), "create: true") {
		t.Fatalf("lost update: %s", b)
	}
}

func TestSkillInstall(t *testing.T) {
	setupEnv(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	r := exec(t, "", "skill", "print")
	if r.code != 0 || !strings.Contains(r.out, "name: hearthctl") || strings.Contains(r.out, agentskill.VersionPlaceholder) || !strings.Contains(r.out, "hearthctl test") {
		t.Fatalf("print: %+v", r)
	}
	if n := strings.Count(string(agentskill.Render("x")), "\n"); n > 60 {
		t.Errorf("SKILL.md has %d lines (max 60)", n)
	}
	r = exec(t, "", "skill", "install", "--json")
	var out SkillInstallOutput
	r.decode(t, &out)
	want := filepath.Join(home, ".claude", "skills", "hearthctl", "SKILL.md")
	if r.code != 0 || !out.Changed || out.Path != want {
		t.Fatalf("install: %+v", r)
	}
	fi, err := os.Stat(want)
	if err != nil || fi.Mode().Perm() != 0o644 {
		t.Fatalf("file: %v %v", fi, err)
	}
	if di, _ := os.Stat(filepath.Dir(want)); di.Mode().Perm() != 0o755 {
		t.Errorf("dir mode %v", di.Mode())
	}
	b, _ := os.ReadFile(want)
	if !strings.Contains(string(b), "skill for hearthctl test") {
		t.Errorf("placeholder not replaced: %s", b)
	}
	r = exec(t, "", "skill", "install", "--json")
	out = SkillInstallOutput{}
	r.decode(t, &out)
	if r.code != 0 || out.Changed {
		t.Fatalf("second install must be unchanged: %+v", r)
	}
	if r = exec(t, "", "skill", "path"); strings.TrimSpace(r.out) != want {
		t.Fatalf("path: %+v", r)
	}

	// Symlinked component refused, target untouched.
	home2 := t.TempDir()
	elsewhere := t.TempDir()
	os.Symlink(elsewhere, filepath.Join(home2, ".claude"))
	t.Setenv("HOME", home2)
	r = exec(t, "", "skill", "install", "--json")
	if r.code != ExitPermission || !strings.Contains(r.errDoc(t).Hint, "--dir") {
		t.Fatalf("symlink: %+v", r)
	}
	if ents, _ := os.ReadDir(elsewhere); len(ents) != 0 {
		t.Fatal("wrote through the symlink")
	}
	// --dir with a real path works.
	d := filepath.Join(t.TempDir(), "sk")
	if r = exec(t, "", "skill", "install", "--dir", d); r.code != 0 {
		t.Fatalf("--dir: %+v", r)
	}
	if _, err := os.Stat(filepath.Join(d, "SKILL.md")); err != nil {
		t.Fatal(err)
	}
}

func TestInstallAgentSkillStep(t *testing.T) {
	f := newFakeSystem(t)
	homes := map[string]string{"alice": "/home/alice", "bob": "/home/bob"}
	os.MkdirAll(f.path("/home/alice/.claude"), 0o755)
	os.MkdirAll(f.path("/home/bob"), 0o755)
	f.has["runuser"] = true
	in := f.installer()
	in.LookupHome = func(n string) (string, bool) { h, ok := homes[n]; return h, ok }
	var ran []string
	base := in.Run
	in.Run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if name == "runuser" {
			ran = append(ran, name+" "+strings.Join(args, " "))
			return []byte(`{"path": "/home/alice/.claude/skills/hearthctl/SKILL.md", "changed": true, "version": "vtest"}`), nil
		}
		return base(ctx, name, args...)
	}
	out, err := in.Install(context.Background(), installOpts{Admins: []string{"alice", "bob"}})
	if err != nil {
		t.Fatal(err)
	}
	a := actionFor(out, "agent-skill", "alice")
	if a == nil || !a.Changed || !strings.Contains(a.Detail, "installed") {
		t.Fatalf("alice: %+v", a)
	}
	if len(ran) != 1 || ran[0] != "runuser -u alice -- /usr/local/bin/hearthctl skill install --json --user alice" {
		t.Fatalf("ran: %v", ran)
	}
	if b := actionFor(out, "agent-skill", "bob"); b == nil || b.Changed || !strings.HasPrefix(b.Detail, "skipped: no ~/.claude") {
		t.Fatalf("bob: %+v", b)
	}
	if _, err := os.Stat(f.path("/home/alice/.claude/skills")); err == nil {
		t.Fatal("installer wrote into alice's home as root")
	}
	// su fallback, and neither available.
	delete(f.has, "runuser")
	f.has["su"] = true
	ran = nil
	in.Run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if name == "su" {
			ran = append(ran, name+" "+strings.Join(args, " "))
			return []byte(`{"path": "/x", "changed": false}`), nil
		}
		return base(ctx, name, args...)
	}
	out, _ = in.Install(context.Background(), installOpts{Admins: []string{"alice"}})
	if a := actionFor(out, "agent-skill", "alice"); a.Changed || !strings.HasPrefix(a.Detail, "up to date") ||
		len(ran) != 1 || !strings.HasPrefix(ran[0], "su -s /bin/sh alice -c '/usr/local/bin/hearthctl' 'skill'") {
		t.Fatalf("su: %+v %v", a, ran)
	}
	delete(f.has, "su")
	out, _ = in.Install(context.Background(), installOpts{Admins: []string{"alice"}})
	if a := actionFor(out, "agent-skill", "alice"); !strings.Contains(a.Detail, "neither runuser nor su") {
		t.Fatalf("none: %+v", a)
	}
}
