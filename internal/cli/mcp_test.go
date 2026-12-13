package cli

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/cristiansteib/hearthctl/internal/mcp"
	"github.com/cristiansteib/hearthctl/internal/runtime"
)

func testFeatures(t *testing.T, regs map[string]runtime.Registration, extra ...*cobra.Command) map[string]mcpFeature {
	t.Helper()
	root := newRoot(&cliEnv{version: "test"})
	root.AddCommand(extra...)
	if regs == nil {
		regs = runtime.Registered()
	}
	out := map[string]mcpFeature{}
	for _, f := range buildMCPFeatures(root, regs) {
		out[f.Name] = f
	}
	return out
}

func toolMap(f mcpFeature) map[string]mcp.Tool {
	m := map[string]mcp.Tool{}
	for _, t := range f.Tools {
		m[t.tool.Name] = t.tool
	}
	return m
}

func TestMCPCatalog(t *testing.T) {
	fs := testFeatures(t, nil)
	core, ddns, su := toolMap(fs["core"]), toolMap(fs["ddns"]), toolMap(fs["selfupdate"])
	if len(fs) != 3 {
		t.Fatalf("features: %v", fs)
	}
	for _, n := range []string{"status", "version", "controller_list", "controller_describe", "controller_enable",
		"controller_disable", "controller_reconcile", "events", "config_show", "config_validate", "auth_status", "features"} {
		if _, ok := core[n]; !ok {
			t.Errorf("core lacks %s", n)
		}
	}
	if len(core) != 12 {
		t.Errorf("core has %d tools", len(core))
	}
	for n := range core {
		if strings.HasPrefix(n, "ddns") || strings.HasPrefix(n, "selfupdate") {
			t.Errorf("core exposes feature tool %s", n)
		}
	}
	want := []string{"ddns_status", "ddns_reconcile", "ddns_enable", "ddns_disable", "ddns_add_record", "ddns_remove_record", "ddns_set", "ddns_check"}
	if len(ddns) != len(want) {
		t.Errorf("ddns tools: %v", ddns)
	}
	for _, n := range want {
		if _, ok := ddns[n]; !ok {
			t.Errorf("ddns lacks %s", n)
		}
	}
	if len(su) != 5 || su["selfupdate_check"].Name == "" {
		t.Errorf("selfupdate tools: %v", su)
	}
	if p := su["selfupdate_check"].InputSchema["properties"].(map[string]any); len(p) != 0 {
		t.Errorf("selfupdate_check must take no arguments: %v", p)
	}

	// Never-exposed commands are absent everywhere.
	for _, f := range fs {
		for _, d := range f.Tools {
			p := d.spec.path
			if p != "self-update" && p != "mcp list" && mcpExcluded(p, nil) {
				t.Errorf("%s exposes %s (%s)", f.Name, d.tool.Name, p)
			}
			if p == "self-update" && (len(d.spec.fixed) != 1 || d.spec.fixed[0] != "--check" || len(d.params) != 0) {
				t.Errorf("self-update exposed without --check: %+v", d.spec)
			}
			if p == "mcp list" && d.tool.Name != "features" {
				t.Errorf("mcp exposed: %s", d.tool.Name)
			}
			for _, bad := range []string{"daemon", "install", "uninstall", "schema", "auth_cloudflare", "auth_remove", "ui", "config_init"} {
				if strings.HasSuffix(d.tool.Name, bad) {
					t.Errorf("%s: forbidden tool %s", f.Name, d.tool.Name)
				}
			}
		}
	}

	// Schemas and annotations.
	add := ddns["ddns_add_record"]
	props := add.InputSchema["properties"].(map[string]any)
	req := add.InputSchema["required"].([]string)
	if props["fqdn"] == nil || props["zone"] == nil || props["ttl"].(map[string]any)["type"] != "integer" ||
		props["create"].(map[string]any)["type"] != "boolean" || req[0] != "fqdn" {
		t.Errorf("add-record schema: %v %v", props, req)
	}
	if add.Annotations.ReadOnlyHint || add.Annotations.DestructiveHint || !add.Annotations.IdempotentHint {
		t.Errorf("add-record annotations: %+v", add.Annotations)
	}
	en := ddns["ddns_enable"].InputSchema["properties"].(map[string]any)
	if en["name"] != nil || en["dry_run"] == nil {
		t.Errorf("ddns_enable must bind the controller name: %v", en)
	}
	rc := ddns["ddns_reconcile"].InputSchema["properties"].(map[string]any)["wait"].(map[string]any)
	if rc["type"] != "string" || rc["pattern"] == nil || rc["default"] != "30s" {
		t.Errorf("duration flag: %v", rc)
	}
	type ann struct{ ro, destr, open bool }
	for name, w := range map[string]ann{
		"ddns_check": {true, false, true}, "ddns_remove_record": {false, true, false}, "ddns_disable": {false, true, false},
		"ddns_reconcile": {false, false, true}, "ddns_status": {true, false, false}, "ddns_set": {false, false, false},
	} {
		a := ddns[name].Annotations
		if a.ReadOnlyHint != w.ro || a.DestructiveHint != w.destr || a.OpenWorldHint != w.open {
			t.Errorf("%s annotations: %+v", name, a)
		}
	}
	if a := su["selfupdate_check"].Annotations; !a.ReadOnlyHint || !a.OpenWorldHint {
		t.Errorf("selfupdate_check: %+v", a)
	}
	if !strings.Contains(fs["ddns"].Instructions, "hearthctl auth cloudflare") || !strings.Contains(fs["ddns"].Instructions, "ddns_status") {
		t.Errorf("instructions: %s", fs["ddns"].Instructions)
	}
}

// A new controller with a CLI group of the same name gets its server with no catalog edit.
func TestMCPNewControllerGetsFeature(t *testing.T) {
	regs := runtime.Registered()
	regs["backups"] = runtime.Registration{Name: "backups", Description: "snapshot things"}
	g := group("backups", "Manage backups")
	run := annotate(&cobra.Command{Use: "run <target>", Short: "Run a backup now", RunE: func(*cobra.Command, []string) error { return nil }}, "yes", true, "")
	run.Flags().StringSlice("tag", nil, "tags")
	ls := annotate(&cobra.Command{Use: "list", Short: "List backups", RunE: func(*cobra.Command, []string) error { return nil }}, "yes", false, "")
	g.AddCommand(run, ls)
	fs := testFeatures(t, regs, g)
	b := toolMap(fs["backups"])
	for _, n := range []string{"backups_status", "backups_reconcile", "backups_enable", "backups_disable", "backups_run", "backups_list"} {
		if _, ok := b[n]; !ok {
			t.Errorf("backups lacks %s: %v", n, b)
		}
	}
	tag := b["backups_run"].InputSchema["properties"].(map[string]any)["tag"].(map[string]any)
	if tag["type"] != "array" || !b["backups_list"].Annotations.ReadOnlyHint || b["backups_run"].Annotations.IdempotentHint {
		t.Errorf("backups_run: %v %+v", tag, b["backups_run"].Annotations)
	}
	if _, ok := toolMap(fs["core"])["backups_list"]; ok {
		t.Error("core must stay generic")
	}
	def, _ := fs["backups"].tool("backups_run")
	argv, aerr := def.argv(map[string]any{"target": "--force", "tag": []any{"a", "b"}}, []string{"--json"})
	if aerr != nil || strings.Join(argv, " ") != "backups run --tag=a --tag=b --json -- --force" {
		t.Errorf("argv: %v %v", argv, aerr)
	}
	if _, aerr := def.argv(map[string]any{"bogus": 1}, nil); aerr == nil || aerr.Code != "invalid_argument" {
		t.Errorf("unknown argument: %v", aerr)
	}
	if _, aerr := def.argv(map[string]any{}, nil); aerr == nil {
		t.Error("missing required positional accepted")
	}
	if _, aerr := def.argv(map[string]any{"target": 3}, nil); aerr == nil {
		t.Error("wrong type accepted")
	}
}

type rpcClient struct {
	t   *testing.T
	in  *io.PipeWriter
	out *bufio.Reader
}

func (c *rpcClient) call(id int, method string, params any) map[string]any {
	c.t.Helper()
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
	if _, err := c.in.Write(append(b, '\n')); err != nil {
		c.t.Fatal(err)
	}
	line, err := c.out.ReadBytes('\n')
	if err != nil {
		c.t.Fatalf("read: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(line, &m); err != nil {
		c.t.Fatalf("stdout is not protocol JSON: %q", line)
	}
	if m["error"] != nil {
		c.t.Fatalf("%s: %v", method, m["error"])
	}
	return m["result"].(map[string]any)
}

func serveSession(t *testing.T, feature string) (*rpcClient, func() (int, string)) {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	var errb bytes.Buffer
	done := make(chan int, 1)
	go func() {
		done <- run([]string{"mcp", "serve", feature}, inR, outW, &errb, "test")
		outW.Close()
	}()
	c := &rpcClient{t: t, in: inW, out: bufio.NewReader(outR)}
	return c, func() (int, string) { inW.Close(); code := <-done; return code, errb.String() }
}

func TestMCPStdioRoundTrip(t *testing.T) {
	setupEnv(t)
	c, stop := serveSession(t, "ddns")
	init := c.call(1, "initialize", map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{}, "clientInfo": map[string]any{"name": "test", "version": "0"}})
	if init["serverInfo"].(map[string]any)["name"] != "hearthctl-ddns" || init["instructions"] == "" {
		t.Fatalf("initialize: %v", init)
	}
	_, _ = c.in.Write([]byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}` + "\n"))
	tools := c.call(2, "tools/list", nil)["tools"].([]any)
	if len(tools) != 8 {
		t.Fatalf("tools: %d", len(tools))
	}
	res := c.call(3, "tools/call", map[string]any{"name": "ddns_add_record", "arguments": map[string]any{"fqdn": "home.example.com", "zone": "example.com", "create": true}})
	sc := res["structuredContent"].(map[string]any)
	if res["isError"] != false || sc["changed"] != true || len(sc["records"].([]any)) != 1 {
		t.Fatalf("add_record: %v", res)
	}
	// Errors keep the CLI's error document and set isError.
	res = c.call(4, "tools/call", map[string]any{"name": "ddns_add_record", "arguments": map[string]any{"fqdn": "home.example.com", "zone": "example.com", "type": "MX"}})
	if res["isError"] != true || res["structuredContent"].(map[string]any)["error"].(map[string]any)["code"] != "invalid_argument" {
		t.Fatalf("bad type: %v", res)
	}
	res = c.call(5, "tools/call", map[string]any{"name": "ddns_add_record", "arguments": map[string]any{"zone": "example.com"}})
	if res["isError"] != true || !strings.Contains(res["content"].([]any)[0].(map[string]any)["text"].(string), "fqdn") {
		t.Fatalf("missing fqdn: %v", res)
	}
	res = c.call(6, "tools/call", map[string]any{"name": "ddns_status", "arguments": map[string]any{}})
	if res["isError"] != true || res["structuredContent"].(map[string]any)["error"].(map[string]any)["code"] != "unavailable" {
		t.Fatalf("daemon down: %v", res)
	}
	if code, stderr := stop(); code != 0 {
		t.Fatalf("serve exit %d: %s", code, stderr)
	}

	r := exec(t, "", "config", "show", "--json")
	var cfg ConfigShowOutput
	r.decode(t, &cfg)
	spec, _ := cfg.Controllers["ddns"].Spec.(map[string]any)
	recs, _ := spec["records"].([]any)
	if r.code != 0 || len(recs) != 1 || recs[0].(map[string]any)["name"] != "home.example.com" || recs[0].(map[string]any)["create"] != true {
		t.Fatalf("config show: %+v %v", r, spec)
	}

	// core: features lists every server; config_show sees the change too.
	c, stop = serveSession(t, "core")
	c.call(1, "initialize", map[string]any{"protocolVersion": "2024-11-05"})
	res = c.call(2, "tools/call", map[string]any{"name": "features"})
	if fs := res["structuredContent"].(map[string]any)["features"].([]any); res["isError"] != false || len(fs) != 3 {
		t.Fatalf("features: %v", res)
	}
	res = c.call(3, "tools/call", map[string]any{"name": "config_show"})
	if !strings.Contains(res["content"].([]any)[0].(map[string]any)["text"].(string), "home.example.com") {
		t.Fatalf("config_show: %v", res)
	}
	stop()
}

func TestMCPCommands(t *testing.T) {
	setupEnv(t)
	r := exec(t, "", "mcp", "list", "--json")
	var l MCPListOutput
	r.decode(t, &l)
	if r.code != 0 || len(l.Features) != 3 || l.Features[0].Name != "core" || l.Features[1].Tools != 8 {
		t.Fatalf("list: %+v", l)
	}
	r = exec(t, "", "mcp", "config", "--feature", "ddns", "--ssh", "pi@host", "--json")
	var mc MCPConfigOutput
	r.decode(t, &mc)
	e := mc.MCPServers["hearthctl-ddns"]
	if r.code != 0 || len(mc.MCPServers) != 1 || e.Command != "ssh" || strings.Join(e.Args, " ") != "pi@host hearthctl mcp serve ddns" {
		t.Fatalf("config: %+v", mc)
	}
	r = exec(t, "", "mcp", "config")
	mc = MCPConfigOutput{}
	r.decode(t, &mc)
	if e := mc.MCPServers["hearthctl-core"]; e.Command != "hearthctl" || strings.Join(e.Args, " ") != "mcp serve core" || len(mc.MCPServers) != 3 {
		t.Fatalf("config all: %+v", mc)
	}
	if r = exec(t, "", "mcp", "config", "--feature", "nope", "--json"); r.code != 3 {
		t.Fatalf("unknown feature: %+v", r)
	}
	if r = exec(t, "", "mcp", "serve", "nope"); r.code != 3 || r.out != "" {
		t.Fatalf("serve unknown: %+v", r)
	}
	// schema still lists everything, including mcp.
	r = exec(t, "", "schema")
	var doc SchemaDoc
	r.decode(t, &doc)
	have := map[string]bool{}
	for _, c := range doc.Commands {
		have[c.Path] = true
	}
	for _, p := range []string{"mcp", "mcp serve", "mcp list", "mcp config", "self-update", "auth cloudflare", "daemon", "ddns add-record"} {
		if !have[p] {
			t.Errorf("schema lacks %q", p)
		}
	}
}
