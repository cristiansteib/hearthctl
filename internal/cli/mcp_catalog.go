package cli

import (
	"cmp"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/cristiansteib/hearthctl/internal/mcp"
	"github.com/cristiansteib/hearthctl/internal/resources"
	"github.com/cristiansteib/hearthctl/internal/runtime"
)

// MCP tool catalog. Tools are generated from the cobra tree; this file only
// holds what cannot be derived: the core tool set, never-exposed commands,
// aliases, extra tools, annotation and instruction overrides.
//
// Naming rule: a tool is named after its CLI path in snake_case. Core tools are
// unprefixed (`api-resources` → api_resources). Feature tools carry the
// feature (controller) name as prefix. Every feature gets <f>_status,
// <f>_reconcile, <f>_enable, <f>_disable, <f>_check and <f>_configure bound to
// its Controller object, plus get/describe/create/apply/patch/delete
// pre-scoped to the resource kinds it owns (resources.KindsOwnedBy). A
// visible CLI group named like the feature adds its leaves; aliases such as
// `self-update` are mapped in mcpFeatureCatalog.

const mcpCoreFeature = "core"

// mcpNever lists CLI paths (and their subtrees) that are never derived into
// tools: long-running, interactive, root-only, self-referential, or carrying
// secrets through the agent's context.
var mcpNever = []string{
	"daemon", "tui", "install", "uninstall", "mcp", "schema", "self-update",
	"auth cloudflare", "auth remove", "auth rotate-key", "config init", "edit", "skill", "logs",
}

// mcpCoreTools are the generic tools of the core server (CLI paths).
var mcpCoreTools = []string{
	"status", "version", "api-resources", "get", "describe", "create", "apply", "patch", "delete",
	"enable", "disable", "reconcile", "check", "config show", "config validate", "auth status",
}

// mcpToolOverrides adjust tools derived from a CLI path.
var mcpToolOverrides = map[string]mcpToolSpec{
	// --json always wins; -o is for humans.
	"get": {flags: []string{}},
	// The manifest travels as the tool's `manifest` argument, fed to stdin.
	"apply": {fixed: []string{"--filename=-"}, flags: []string{"dry-run"}, stdin: "manifest"},
	"patch": {flags: []string{"patch", "dry-run"}},
}

// mcpOpenWorld: commands that reach the internet.
var mcpOpenWorld = map[string]bool{
	"self-update": true, "auth status": true, "reconcile": true, "check": true, "create": true,
}

// mcpIdempotent: mutating commands that are safe to repeat with the same input.
var mcpIdempotent = map[string]bool{
	"apply": true, "patch": true, "enable": true, "disable": true, "reconcile": true,
}

// mcpToolSpec describes one tool on top of a cobra command.
type mcpToolSpec struct {
	name       string
	path       string   // cobra path below the root, e.g. "config show"
	bound      []string // leading positional args fixed by the catalog
	fixed      []string // flags always passed, e.g. --check
	flags      []string // non-nil: only these flags are exposed
	stdin      string   // input property passed to the command on stdin (never through a shell)
	stdinDescr string   // its description (default: a manifest)
	descr      string   // overrides cmd.Short
	ann        *mcp.Annotations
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
			"Add records with ddns_create (zone discovered) or ddns_apply, change them with ddns_patch, then run ddns_check (a dry-run that changes nothing; not ok means not in sync) before ddns_enable.",
			"ddns_delete only stops managing a record; it never deletes anything in Cloudflare.",
			"Cloudflare token: never ask for it or pass it through a tool. Ask the human to run `hearthctl auth cloudflare` on the host; core's auth_status shows whether one is stored.",
		},
	},
	"node": {
		instructions: []string{
			"node_get lists this host's conditions (MemoryPressure, DiskPressure, ThermalPressure, UnderVoltage, ReadOnlyFilesystem, RebootRequired, ClockUnsynchronized); node_describe shows the details. Read-only.",
			"Thresholds live in the controller spec: change them with node_configure.",
		},
	},
	"notifier": {
		instructions: []string{
			"Receivers are added with notifier_apply (kind Receiver); run notifier_reconcile to send pending events.",
			"notifier_send sends a message to every receiver now (the daemon holds the tokens): use it to tell the human something.",
			"Telegram bot tokens and webhook URLs are secrets: never ask for them or pass them through a tool. Ask the human to run `hearthctl auth telegram` (it prints the chat ids) or `hearthctl auth secret <name>` on the host.",
		},
		extra: []mcpToolSpec{{
			name: "notifier_send", path: "notify", fixed: []string{"-"}, flags: []string{"warning"},
			stdin: "message", stdinDescr: "the message, plain text (at most 3500 bytes)",
			descr: "Send a message to every notifier receiver (Telegram, webhook) now and wait for the delivery",
			ann:   &mcp.Annotations{OpenWorldHint: true},
		}},
	},
	"bot": {
		instructions: []string{
			"The bot answers Telegram commands (/status, /node, /ip, /events, /reconcile, /check) from spec.allowedUsers only. It needs its own bot per node: a bot has a single reader of its messages.",
			"To connect a node, ask the human to create a bot with @BotFather and run `hearthctl telegram setup` on the host, then tap the link it prints. Never ask for a bot token or pass it through a tool.",
		},
	},
	"backup": {
		instructions: []string{
			"Backups are added with backup_apply (kind Backup); encryption.recipients must be age public keys (age1...). Never ask for or handle the private identity.",
			"S3 secret keys and Google Drive credentials are secrets: never pass them through a tool. Ask the human to run `hearthctl auth secret <name>` or `hearthctl auth gdrive` on the host.",
			"backup_reconcile runs every backup now; backup_check is a dry run that writes nothing.",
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

func mcpCoreToolSpec(path string) mcpToolSpec {
	spec := mcpToolOverrides[path]
	spec.name, spec.path = snake(path), path
	return spec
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
	core := mcpFeature{Name: mcpCoreFeature, Description: "generic hearthctl tools: health, resources (get/describe/create/apply/patch/delete), controllers (enable/disable/reconcile/check), config, auth status, feature discovery"}
	for _, p := range mcpCoreTools {
		spec := mcpCoreToolSpec(p)
		core.add(root, spec)
	}
	core.add(root, mcpToolSpec{
		name: "features", path: "mcp list", flags: []string{},
		descr: "List the per-controller MCP feature servers (name, tool count, how to attach: `hearthctl mcp serve <feature>`)",
		ann:   &mcp.Annotations{ReadOnlyHint: true, IdempotentHint: true},
	})
	core.Instructions = strings.Join([]string{
		"hearthctl keeps this host in its desired state with controllers run by a daemon. This core server has the generic tools; each controller has its own MCP server.",
		"Call `status` first. Resources: `api_resources` lists kinds; `get` and `describe` read (events: get kind=events); `create`, `patch` (JSON merge patch), `apply` (full objects as `manifest`), `delete` write; `enable`/`disable`/`reconcile`/`check` act on controllers. Use dry_run first. A stale metadata.resourceVersion fails with code conflict: re-read and retry.",
		"Call `features` to list the per-controller servers (e.g. `hearthctl mcp serve ddns`) and attach only the one you need.",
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
	// Extras first: they win over a generic tool of the same name.
	for _, x := range ov.extra {
		f.add(root, x)
	}
	ctl := []string{"controller", name}
	f.add(root, mcpToolSpec{name: name + "_status", path: "describe", bound: ctl,
		descr: "Show the " + name + " controller: spec, phase, conditions, details and recent events"})
	f.add(root, mcpToolSpec{name: name + "_reconcile", path: "reconcile", bound: ctl,
		descr: "Reconcile the " + name + " controller now and wait for the result (needs the daemon)"})
	f.add(root, mcpToolSpec{name: name + "_enable", path: "enable", bound: []string{name},
		descr: "Enable the " + name + " controller in the config file (the daemon reloads it)"})
	f.add(root, mcpToolSpec{name: name + "_disable", path: "disable", bound: []string{name},
		descr: "Disable the " + name + " controller in the config file"})
	f.add(root, mcpToolSpec{name: name + "_check", path: "check", bound: []string{name},
		descr: "Dry-run reconcile of " + name + " (changes nothing; not ok = not in sync)"})
	f.add(root, mcpToolSpec{name: name + "_configure", path: "patch", bound: ctl, flags: []string{"patch", "dry-run"},
		descr: "Change the " + name + " Controller with a JSON merge patch, e.g. {\"spec\":{\"settings\":{\"interval\":\"10m\"}}} or {\"spec\":{\"dryRun\":true}}"})

	// Resource verbs pre-scoped to the kinds this controller owns.
	owned := resources.KindsOwnedBy(name)
	for _, k := range owned {
		sfx, plural := "", strings.ToLower(k.Plural)
		if len(owned) > 1 {
			sfx = "_" + plural
		}
		b := []string{plural}
		f.add(root, mcpToolSpec{name: name + "_get" + sfx, path: "get", bound: b, flags: []string{},
			descr: "List " + k.Plural + " (or get one by name) as hearthctl/v1 " + k.Name + " objects"})
		f.add(root, mcpToolSpec{name: name + "_describe" + sfx, path: "describe", bound: b,
			descr: "Show one " + k.Name + " with its status and recent events"})
		if k.Creatable && k.Name == resources.KindDNSRecord {
			f.add(root, mcpToolSpec{name: name + "_create" + sfx, path: "create", bound: b,
				descr: "Create a " + k.Name + " (fails with conflict if it exists; then use " + name + "_patch" + sfx + ")"})
		}
		f.add(root, mcpToolSpec{name: name + "_apply" + sfx, path: "apply", stdin: "manifest",
			fixed: []string{"--filename=-", "--only-kind=" + k.Name}, flags: []string{"dry-run"},
			descr: "Create or update " + k.Name + " objects from a YAML/JSON manifest (only kind " + k.Name + "; all or nothing)"})
		f.add(root, mcpToolSpec{name: name + "_patch" + sfx, path: "patch", bound: b, flags: []string{"patch", "dry-run"},
			descr: "Change one " + k.Name + " with a JSON merge patch, e.g. {\"spec\":{\"ttl\":300}}"})
		if k.Deletable {
			descr := "Delete a " + k.Name
			if k.DeleteNote != "" {
				descr += ". " + strings.TrimSuffix(k.DeleteNote, ".")
			}
			f.add(root, mcpToolSpec{name: name + "_delete" + sfx, path: "delete", bound: b, descr: descr})
		}
	}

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

	lines := []string{
		fmt.Sprintf("This server manages the hearthctl %q controller: %s.", name, f.Description),
		fmt.Sprintf("Call `%s_status` first. Config-editing tools work without the daemon; %s_reconcile needs it (exit 4 unavailable: ask the human to run `sudo systemctl start hearthctl`). Status fields are empty while the daemon is down.", name, name),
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

	if spec.stdin != "" {
		descr := cmp.Or(spec.stdinDescr, "YAML or JSON manifest: one or more hearthctl/v1 objects (documents separated by ---), as printed by get")
		props[spec.stdin] = map[string]any{"type": "string", "description": descr}
		required = append(required, spec.stdin)
		def.params = append(def.params, mcpParam{prop: spec.stdin, kind: "stdin", required: true})
	}
	schema := map[string]any{"type": "object", "properties": props, "additionalProperties": false}
	if len(required) > 0 {
		schema["required"] = required
	}

	descr := spec.descr
	if descr == "" {
		descr = c.Short
	}
	cli := append(append(append([]string{"hearthctl"}, strings.Fields(spec.path)...), spec.bound...), spec.fixed...)
	if spec.stdin != "" {
		cli = append(cli, "<", spec.stdin)
	}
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
