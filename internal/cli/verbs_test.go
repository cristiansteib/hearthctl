package cli

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/cristiansteib/hearthctl/internal/config"
)

func TestMergePatch(t *testing.T) {
	target := map[string]any{"a": 1, "b": map[string]any{"c": 2, "d": 3}, "e": []any{1}}
	got := mergePatch(target, map[string]any{"a": nil, "b": map[string]any{"c": 9, "d": nil}, "e": []any{2}, "f": "x"})
	want := map[string]any{"b": map[string]any{"c": 9}, "e": []any{2}, "f": "x"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v", got)
	}
	if target["a"] != 1 {
		t.Error("target mutated")
	}
	if got := mergePatch("scalar", map[string]any{"k": 1}); !reflect.DeepEqual(got, map[string]any{"k": 1}) {
		t.Errorf("non-object target: %v", got)
	}
}

func TestCreatePatchEnableAndRefs(t *testing.T) {
	cfg := setupResources(t)

	r := exec(t, "", "create", "rec", "nas.example.com", "--zone", "example.com", "--ttl", "300", "--json")
	var out ResourceApplyOutput
	r.decode(t, &out)
	if r.code != 0 || out.Results[0].Action != "created" {
		t.Fatalf("create: %+v", r)
	}
	if r = exec(t, "", "create", "rec", "nas.example.com", "--zone", "example.com", "--json"); r.code != ExitConflict || !strings.Contains(r.errDoc(t).Hint, "patch rec") {
		t.Fatalf("create existing: %+v", r)
	}
	if r = exec(t, "", "create", "ctl", "x", "--json"); r.code != 2 {
		t.Fatalf("create controller: %+v", r)
	}

	// kind/name everywhere.
	for _, args := range [][]string{{"get", "rec/nas.example.com"}, {"describe", "rec/nas.example.com"}, {"get", "dnsrecord", "nas.example.com"}} {
		if r = exec(t, "", append(args, "--json")...); r.code != 0 {
			t.Fatalf("%v: %+v", args, r)
		}
	}
	if r = exec(t, "", "get", "rec/nas.example.com", "extra", "--json"); r.code != 2 {
		t.Fatalf("both forms: %+v", r)
	}

	// patch: object form, spec shorthand, YAML, null, dry run.
	if r = exec(t, "", "patch", "rec/nas.example.com", "-p", `{"spec":{"ttl":600,"create":true}}`); r.code != 0 || !strings.Contains(r.out, "configured") {
		t.Fatalf("patch: %+v", r)
	}
	if r = exec(t, "", "patch", "rec", "nas.example.com", "-p", "ttl: 900", "--dry-run"); r.code != 0 || !strings.Contains(r.out, "(dry run)") {
		t.Fatalf("patch dry: %+v", r)
	}
	b, _ := os.ReadFile(cfg)
	if !strings.Contains(string(b), "ttl: 600") || strings.Contains(string(b), "ttl: 900") || !strings.Contains(string(b), "# keep me") {
		t.Fatalf("config after patch: %s", b)
	}
	if r = exec(t, "", "patch", "rec/nas.example.com", "-p", `{"spec":{"ttl":null}}`); r.code != 0 {
		t.Fatalf("patch null: %+v", r)
	}
	if r = exec(t, "", "patch", "ctl/ddns", "-p", `{"spec":{"settings":{"interval":"10m"}}}`); r.code != 0 {
		t.Fatalf("patch settings: %+v", r)
	}
	c, _ := config.Load(cfg)
	if !strings.Contains(mustRead(t, cfg), "interval: 10m") || c.Controller("ddns").Enabled {
		t.Fatalf("settings patch: %s", mustRead(t, cfg))
	}
	if r = exec(t, "", "patch", "rec/nas.example.com", "-p", `{"spec":{"tll":1}}`, "--json"); r.code != 2 || !strings.Contains(r.errDoc(t).Message, "spec.tll") {
		t.Fatalf("patch unknown field: %+v", r)
	}
	if r = exec(t, "", "patch", "rec/nas.example.com", "-p", `{"metadata":{"resourceVersion":"0000000000000000"},"spec":{"ttl":60}}`, "--json"); r.code != ExitConflict {
		t.Fatalf("pinned stale resourceVersion: %+v", r)
	}
	if r = exec(t, "", "patch", "ev/x", "-p", "{}", "--json"); r.code != 2 {
		t.Fatalf("patch read-only: %+v", r)
	}

	// enable / disable.
	if r = exec(t, "", "enable", "ddns"); r.code != 0 || r.out != "ddns enabled\n" {
		t.Fatalf("enable: %+v", r)
	}
	if r = exec(t, "", "enable", "ctl/ddns"); r.code != 0 || !strings.Contains(r.out, "already enabled") {
		t.Fatalf("enable again: %+v", r)
	}
	if c, _ = config.Load(cfg); !c.Controller("ddns").Enabled {
		t.Fatal("not enabled")
	}
	if r = exec(t, "", "disable", "ddns", "--json"); r.code != 0 {
		t.Fatalf("disable: %+v", r)
	}
	if r = exec(t, "", "enable", "nope", "--json"); r.code != 3 {
		t.Fatalf("enable unknown: %+v", r)
	}

	// reconcile needs the daemon; an object reconciles its owner.
	if r = exec(t, "", "reconcile", "rec/nas.example.com", "--json"); r.code != ExitUnavailable {
		t.Fatalf("reconcile without daemon: %+v", r)
	}
	if r = exec(t, "", "reconcile", "rec/missing.example.com", "--json"); r.code != 3 {
		t.Fatalf("reconcile missing object: %+v", r)
	}
}

func mustRead(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestCheckVerbThroughDaemon(t *testing.T) {
	_, secretsDir := setupEnv(t)
	d := startFakeDaemon(t, secretsDir)
	r := exec(t, "", "check", "ddns", "--json")
	var one CheckOutput
	r.decode(t, &one)
	if r.code != 0 || !one.OK || one.Via != "daemon" {
		t.Fatalf("check ddns: %+v", r)
	}
	r = exec(t, "", "check", "--json")
	var all CheckAllOutput
	r.decode(t, &all)
	if r.code != 0 || !all.OK || len(all.Controllers) != 1 || !all.Controllers["ddns"].OK {
		t.Fatalf("check: %+v", r)
	}
	d.checkErr = "NoCredentials: no cloudflare token"
	r = exec(t, "", "check", "--json")
	all = CheckAllOutput{}
	r.decode(t, &all)
	if r.code != ExitNotReady || all.OK {
		t.Fatalf("check failing: %+v", r)
	}
}

func TestLogs(t *testing.T) {
	setupEnv(t)
	dir := t.TempDir()
	fake := filepath.Join(dir, "journalctl")
	os.WriteFile(fake, []byte("#!/bin/sh\necho \"args: $*\"\n"), 0o755)
	old := journalctl
	journalctl = fake
	defer func() { journalctl = old }()
	r := exec(t, "", "logs", "-n", "5", "--since", "1h ago")
	if r.code != 0 || r.out != "args: -u hearthctl -o cat --no-pager -n 5 --since 1h ago\n" {
		t.Fatalf("logs: %+v", r)
	}
	os.WriteFile(fake, []byte("#!/bin/sh\necho 'Hint: You are currently not seeing messages from other users and the system.' >&2\n"), 0o755)
	if r = exec(t, "", "logs"); r.code != ExitPermission || !strings.Contains(r.err, "systemd-journal") {
		t.Fatalf("logs permission: %+v", r)
	}
	if r = exec(t, "", "logs", "--json"); r.code != 2 {
		t.Fatalf("logs --json: %+v", r)
	}
	journalctl = filepath.Join(dir, "missing")
	if r = exec(t, "", "logs"); r.code != ExitUnavailable {
		t.Fatalf("no journalctl: %+v", r)
	}
}
