package cli

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/cristiansteib/hearthctl/internal/mcp"
	"github.com/cristiansteib/hearthctl/internal/runtime"
)

// MCP tool catalog. Tools are generated from the cobra tree; this file only
// holds what cannot be derived: the core tool set, never-exposed commands,
// aliases, extra tools, annotation and instruction overrides.
//
// Naming rule: a tool is named after its CLI path in snake_case. Core tools are
// unprefixed (`controller list` → controller_list). Feature tools carry the
// feature (controller) name as prefix: the feature's CLI group is replaced by
// the feature name (`ddns add-record` → ddns_add_record, `self-update --check`
// → selfupdate_check), and every feature gets <f>_status, <f>_reconcile,
// <f>_enable and <f>_disable bound to its controller.

const mcpCoreFeature = "core"

// mcpNever lists CLI paths (and their subtrees) that are never derived into
// tools: long-running, interactive, root-only, self-referential, or carrying
// secrets through the agent's context.
var mcpNever = []string{
	"daemon", "ui", "install", "uninstall", "mcp", "schema", "self-update",
	"auth cloudflare", "auth remove", "config init",
}

// mcpCoreTools are the generic tools of the core server (CLI paths).
var mcpCoreTools = []string{
	"status", "version",
	"controller list", "controller describe", "controller enable", "controller disable", "controller reconcile",
	"events", "config show", "config validate", "auth status",
}

// mcpOpenWorld: commands that reach the internet.
var mcpOpenWorld = map[string]bool{
	"controller reconcile": true, "ddns check": true, "self-update": true, "auth status": true,
}

// mcpIdempotent: mutating commands that are safe to repeat with the same input.
var mcpIdempotent = map[string]bool{
	"controller enable": true, "controller disable": true, "controller reconcile": true,
	"ddns add-record": true, "ddns remove-record": true, "ddns set": true,
}

// mcpToolSpec describes one tool on top of a cobra command.
type mcpToolSpec struct {
	name  string
	path  string   // cobra path below the root, e.g. "controller enable"
	bound []string // leading positional args fixed by the catalog
	fixed []string // flags always passed, e.g. --check
	flags []string // non-nil: only these flags are exposed
	descr string   // overrides cmd.Short
	ann   *mcp.Annotations
}

type mcpFeatureOverride struct {
	group        string // CLI command group (default: the feature name)
	description  string
	instructions []string
	extra        []mcpToolSpec
	exclude      []string // CLI paths below the group not to expose
}

var mcpFeatureCatalog = map[string]mcpFeatureOverride{
	"ddns": {
		instructions: []string{
			"Add records with ddns_add_record, then run ddns_check (a dry-run that changes nothing; exit 7 means not in sync) before ddns_enable.",
			"ddns_remove_record only stops managing a record; it never deletes anything in Cloudflare.",
			"Cloudflare token: never ask for it or pass it through a tool. Ask the human to run `hearthctl auth cloudflare` on the host; core's auth_status shows whether one is stored.",
		},
	},
	"selfupdate": {
		group: "self-update",
		instructions: []string{
			"selfupdate_check reports the running and latest release (read-only, one GitHub request).",
			"Installing an update needs root: ask the human to run `sudo hearthctl self-update`, or keep the controller enabled with spec.auto: true.",
		},
		extra: []mcpToolSpec{{
			name: "selfupdate_check", path: "self-update", fixed: []string{"--check"}, flags: []string{},
			descr: "Report the running and the latest signed hearthctl release (read-only; never installs)",
			ann:   &mcp.Annotations{ReadOnlyHint: true, IdempotentHint: true, OpenWorldHint: true},
		}},
	},
}

// mcpParam maps one input property to a positional arg or a flag.
type mcpParam struct {
	prop     string
	flag     string // "" for positional
	kind     string // boolean|integer|number|string|array
	variadic bool
	required bool
}

type mcpToolDef struct {
	tool   mcp.Tool
	spec   mcpToolSpec
	params []mcpParam
}

type mcpFeature struct {
	Name         string
	Description  string
	Instructions string
	Tools        []mcpToolDef
}

func (f mcpFeature) tool(name string) (mcpToolDef, bool) {
	for _, t := range f.Tools {
		if t.tool.Name == name {
			return t, true
		}
	}
	return mcpToolDef{}, false
}

func snake(s string) string {
	return strings.NewReplacer(" ", "_", "-", "_").Replace(s)
}

func cliPath(c *cobra.Command) string {
	return strings.TrimPrefix(c.CommandPath(), c.Root().Name()+" ")
}

func findCmd(root *cobra.Command, path string) *cobra.Command {
	c, rest, err := root.Find(strings.Fields(path))
	if err != nil || len(rest) > 0 || c == root || cliPath(c) != path {
		return nil
	}
	return c
}

func mcpExcluded(path string, extra []string) bool {
	for _, p := range append(append([]string{}, mcpNever...), extra...) {
		if path == p || strings.HasPrefix(path, p+" ") {
			return true
		}
	}
	return false
}

// buildMCPFeatures returns core plus one feature per registered controller, sorted by name after core.
func buildMCPFeatures(root *cobra.Command, regs map[string]runtime.Registration) []mcpFeature {
	core := mcpFeature{Name: mcpCoreFeature, Description: "generic hearthctl tools: health, controllers, events, config, auth status, feature discovery"}
	for _, p := range mcpCoreTools {
		core.add(root, mcpToolSpec{name: snake(p), path: p})
	}
	core.add(root, mcpToolSpec{
		name: "features", path: "mcp list", flags: []string{},
		descr: "List the per-controller MCP feature servers (name, tool count, how to attach: `hearthctl mcp serve <feature>`)",
		ann:   &mcp.Annotations{ReadOnlyHint: true, IdempotentHint: true},
	})
	core.Instructions = strings.Join([]string{
		"hearthctl keeps this host in its desired state with controllers run by a daemon. This core server has the generic tools; each controller has its own MCP server.",
		"Call `status` first. Call `features` to list the per-controller servers (e.g. `hearthctl mcp serve ddns`) and attach only the one you need.",
		mcpResultLine,
		"Credentials: never ask for or pass a token. Ask the human to run `hearthctl auth cloudflare` on the host; `auth_status` shows whether one is stored.",
		mcpSudoLine,
	}, "\n")

	names := make([]string, 0, len(regs))
	for n := range regs {
		names = append(names, n)
	}
	sort.Strings(names)
	out := []mcpFeature{core}
	for _, n := range names {
		out = append(out, buildMCPFeature(root, n, regs[n]))
	}
	return out
}

const (
	mcpResultLine = "Each tool returns the CLI's --json document. On failure isError is true and the document is {\"error\":{code,message,hint}}: follow the hint."
	mcpSudoLine   = "No tool here needs sudo. Root-only commands (install, uninstall, self-update) are not available; ask the human to run them."
)

func buildMCPFeature(root *cobra.Command, name string, reg runtime.Registration) mcpFeature {
	ov := mcpFeatureCatalog[name]
	f := mcpFeature{Name: name, Description: reg.Description}
	if ov.description != "" {
		f.Description = ov.description
	}
	bound := []string{name}
	f.add(root, mcpToolSpec{name: name + "_status", path: "controller describe", bound: bound,
		descr: "Show the " + name + " controller's phase, conditions, details and recent events (needs the daemon)"})
	f.add(root, mcpToolSpec{name: name + "_reconcile", path: "controller reconcile", bound: bound,
		descr: "Reconcile the " + name + " controller now and wait for the result (needs the daemon)"})
	f.add(root, mcpToolSpec{name: name + "_enable", path: "controller enable", bound: bound,
		descr: "Enable the " + name + " controller in the config file (the daemon reloads it)"})
	f.add(root, mcpToolSpec{name: name + "_disable", path: "controller disable", bound: bound,
		descr: "Disable the " + name + " controller in the config file"})

	group := ov.group
	if group == "" {
		group = name
	}
	if g := findCmd(root, group); g != nil {
		var walk func(c *cobra.Command)
		walk = func(c *cobra.Command) {
			p := cliPath(c)
			if c.Hidden || c.Name() == "help" || mcpExcluded(p, ov.exclude) {
				return
			}
			if !c.HasSubCommands() {
				f.add(root, mcpToolSpec{name: snake(name + strings.TrimPrefix(p, group)), path: p})
				return
			}
			for _, s := range c.Commands() {
				walk(s)
			}
		}
		walk(g)
	}
	for _, x := range ov.extra {
		f.add(root, x)
	}

	lines := []string{
		fmt.Sprintf("This server manages the hearthctl %q controller: %s.", name, f.Description),
		fmt.Sprintf("Call `%s_status` first. Config-editing tools work without the daemon; %s_status and %s_reconcile need it (exit 4 unavailable: ask the human to run `sudo systemctl start hearthctl`).", name, name, name),
	}
	lines = append(lines, ov.instructions...)
	lines = append(lines, mcpResultLine, mcpSudoLine)
	f.Instructions = strings.Join(lines, "\n")
	return f
}

// add resolves spec against the cobra tree and appends the tool. Unknown
// paths and duplicate names (first wins) are skipped.
func (f *mcpFeature) add(root *cobra.Command, spec mcpToolSpec) {
	if _, dup := f.tool(spec.name); dup {
		return
	}
	c := findCmd(root, spec.path)
	if c == nil {
		return
	}
	def := mcpToolDef{spec: spec}
	props := map[string]any{}
	required := []string{}

	args := argSpecs(c.Use)
	if len(spec.bound) <= len(args) {
		args = args[len(spec.bound):]
	} else {
		args = nil
	}
	for _, a := range args {
		p := mcpParam{prop: snake(a.Name), kind: "string", variadic: a.Variadic, required: a.Required}
		s := map[string]any{"type": "string", "description": "positional argument <" + a.Name + ">"}
		if a.Variadic {
			p.kind = "array"
			s = map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": s["description"]}
		}
		props[p.prop] = s
		if p.required {
			required = append(required, p.prop)
		}
		def.params = append(def.params, p)
	}

	allowed := map[string]bool{}
	for _, n := range spec.flags {
		allowed[n] = true
	}
	c.LocalNonPersistentFlags().VisitAll(func(fl *pflag.Flag) {
		if fl.Hidden || (spec.flags != nil && !allowed[fl.Name]) {
			return
		}
		p, s := flagParam(fl)
		if _, clash := props[p.prop]; clash {
			return
		}
		props[p.prop] = s
		if p.required {
			required = append(required, p.prop)
		}
		def.params = append(def.params, p)
	})

	schema := map[string]any{"type": "object", "properties": props, "additionalProperties": false}
	if len(required) > 0 {
		schema["required"] = required
	}

	descr := spec.descr
	if descr == "" {
		descr = c.Short
	}
	cli := append(append(append([]string{"hearthctl"}, strings.Fields(spec.path)...), spec.bound...), spec.fixed...)
	descr += ". CLI: `" + strings.Join(cli, " ") + " --json`"
	if o := c.Annotations[annOutput]; o != "" && !strings.HasPrefix(spec.path, "mcp ") {
		descr += "; returns " + o
	}
	descr += "."

	ann := mcpAnnotations(c, spec.path)
	if spec.ann != nil {
		a := *spec.ann
		ann = &a
	}
	ann.Title = strings.ReplaceAll(spec.name, "_", " ")
	def.tool = mcp.Tool{Name: spec.name, Title: ann.Title, Description: descr, InputSchema: schema, Annotations: ann}
	f.Tools = append(f.Tools, def)
}

func mcpAnnotations(c *cobra.Command, path string) *mcp.Annotations {
	ro := c.Annotations[annMutates] != "true"
	n := c.Name()
	destructive := !ro && (strings.HasPrefix(n, "remove") || strings.HasPrefix(n, "delete") ||
		strings.HasPrefix(n, "disable") || strings.HasPrefix(n, "purge"))
	return &mcp.Annotations{
		ReadOnlyHint:    ro,
		DestructiveHint: destructive,
		IdempotentHint:  ro || mcpIdempotent[path],
		OpenWorldHint:   mcpOpenWorld[path],
	}
}

// durationPattern matches Go durations (time.ParseDuration).
const durationPattern = `^(0|([0-9]+(\.[0-9]+)?(ns|us|µs|ms|s|m|h))+)$`

func flagParam(fl *pflag.Flag) (mcpParam, map[string]any) {
	p := mcpParam{prop: snake(fl.Name), flag: fl.Name, kind: "string"}
	// Flags are "required" when cobra marks them, or by this repo's usage convention "(required)".
	if _, ok := fl.Annotations[cobra.BashCompOneRequiredFlag]; ok || strings.Contains(fl.Usage, "(required)") {
		p.required = true
	}
	s := map[string]any{"description": fl.Usage}
	typ := fl.Value.Type()
	switch {
	case typ == "bool":
		p.kind = "boolean"
		if b, err := strconv.ParseBool(fl.DefValue); err == nil {
			s["default"] = b
		}
	case typ == "count" || strings.HasPrefix(typ, "int") || strings.HasPrefix(typ, "uint"):
		p.kind = "integer"
		if n, err := strconv.ParseInt(fl.DefValue, 10, 64); err == nil {
			s["default"] = n
		}
	case strings.HasPrefix(typ, "float"):
		p.kind = "number"
		if n, err := strconv.ParseFloat(fl.DefValue, 64); err == nil {
			s["default"] = n
		}
	case strings.HasSuffix(typ, "Slice") || strings.HasSuffix(typ, "Array"):
		p.kind = "array"
		s["items"] = map[string]any{"type": "string"}
	case typ == "duration":
		s["pattern"] = durationPattern
		s["description"] = fl.Usage + " (Go duration, e.g. 30s, 5m, 1h)"
		s["default"] = fl.DefValue
	default:
		if fl.DefValue != "" {
			s["default"] = fl.DefValue
		}
	}
	s["type"] = p.kind
	return p, s
}
