package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math"
	"sort"
	"strings"

	"github.com/spf13/cobra"

	"github.com/cristiansteib/hearthctl/internal/api"
	"github.com/cristiansteib/hearthctl/internal/mcp"
	"github.com/cristiansteib/hearthctl/internal/runtime"
)

// MCPFeatureInfo is one row of `mcp list`.
type MCPFeatureInfo struct {
	Name        string   `json:"name"`
	Server      string   `json:"server"` // suggested mcpServers key
	Description string   `json:"description"`
	Tools       int      `json:"tools"`
	ToolNames   []string `json:"toolNames"`
	Command     string   `json:"command"`
	Args        []string `json:"args"`
}

// MCPListOutput is the JSON shape of `mcp list`.
type MCPListOutput struct {
	Features []MCPFeatureInfo `json:"features"`
}

// MCPServerEntry is one server of an .mcp.json file.
type MCPServerEntry struct {
	Command string   `json:"command"`
	Args    []string `json:"args"`
}

// MCPConfigOutput is the JSON shape of `mcp config`: a ready-to-paste .mcp.json.
type MCPConfigOutput struct {
	MCPServers map[string]MCPServerEntry `json:"mcpServers"`
}

func (e *cliEnv) mcpFeatures(root *cobra.Command) []mcpFeature {
	return buildMCPFeatures(root, runtime.Registered())
}

// mcpGlobalArgs are the global flags forwarded to served tools and attach commands.
func (e *cliEnv) mcpGlobalArgs() []string {
	var a []string
	if e.configFlag != "" {
		a = append(a, "--config", e.configFlag)
	}
	if e.socketFlag != "" {
		a = append(a, "--socket", e.socketFlag)
	}
	return a
}

func (e *cliEnv) mcpEntry(feature, ssh string) MCPServerEntry {
	args := append(append([]string{}, e.mcpGlobalArgs()...), "mcp", "serve", feature)
	if ssh != "" {
		return MCPServerEntry{Command: "ssh", Args: append([]string{ssh, "hearthctl"}, args...)}
	}
	return MCPServerEntry{Command: "hearthctl", Args: args}
}

func featureNames(fs []mcpFeature) []string {
	out := make([]string, len(fs))
	for i, f := range fs {
		out[i] = f.Name
	}
	return out
}

func pickFeature(fs []mcpFeature, name string) (mcpFeature, error) {
	for _, f := range fs {
		if f.Name == name {
			return f, nil
		}
	}
	return mcpFeature{}, newErr(api.CodeNotFound, "available features: "+strings.Join(featureNames(fs), ", "), "unknown MCP feature %q", name)
}

func newMCPCmd(e *cliEnv) *cobra.Command {
	g := group("mcp", "Model Context Protocol servers, one per feature (core + each controller)")

	serve := &cobra.Command{
		Use:   "serve <feature>",
		Short: "Serve one feature's tools over stdio (MCP, newline-delimited JSON-RPC)",
		Long: `Serve the MCP tools of one feature on stdin/stdout. Features: core (generic tools)
and one per controller (ddns, selfupdate, ...). Every tool runs the matching CLI
command in-process with --json. Logs go to stderr.`,
		Args: cobra.ExactArgs(1),
		RunE: e.runE(func(cmd *cobra.Command, args []string) error {
			f, err := pickFeature(e.mcpFeatures(cmd.Root()), args[0])
			if err != nil {
				return err
			}
			level, err := parseLogLevel(e.logLevel)
			if err != nil {
				return err
			}
			return e.serveMCP(cmd.Context(), f, slog.New(slog.NewTextHandler(e.err, &slog.HandlerOptions{Level: level})))
		}),
	}

	list := &cobra.Command{
		Use: "list", Short: "List the MCP feature servers and their tools", Args: cobra.NoArgs,
		RunE: e.runE(func(cmd *cobra.Command, args []string) error {
			out := MCPListOutput{Features: []MCPFeatureInfo{}}
			for _, f := range e.mcpFeatures(cmd.Root()) {
				names := make([]string, len(f.Tools))
				for i, t := range f.Tools {
					names[i] = t.tool.Name
				}
				en := e.mcpEntry(f.Name, "")
				out.Features = append(out.Features, MCPFeatureInfo{
					Name: f.Name, Server: "hearthctl-" + f.Name, Description: f.Description,
					Tools: len(names), ToolNames: names, Command: en.Command, Args: en.Args,
				})
			}
			return e.p().emit(out, func(w io.Writer) {
				rows := make([][]string, 0, len(out.Features))
				for _, f := range out.Features {
					rows = append(rows, []string{f.Name, fmt.Sprint(f.Tools), "hearthctl mcp serve " + f.Name, f.Description})
				}
				table(w, []string{"FEATURE", "TOOLS", "COMMAND", "DESCRIPTION"}, rows)
			})
		}),
	}

	var feats []string
	var ssh string
	cfg := &cobra.Command{
		Use: "config", Short: "Print a ready-to-paste .mcp.json (all features unless --feature is given)", Args: cobra.NoArgs,
		RunE: e.runE(func(cmd *cobra.Command, args []string) error {
			all := e.mcpFeatures(cmd.Root())
			if len(feats) == 0 {
				feats = featureNames(all)
			}
			out := MCPConfigOutput{MCPServers: map[string]MCPServerEntry{}}
			for _, n := range feats {
				if _, err := pickFeature(all, n); err != nil {
					return err
				}
				out.MCPServers["hearthctl-"+n] = e.mcpEntry(n, ssh)
			}
			// The document is meant to be pasted, so it is JSON in both modes.
			return writeJSON(e.out, out)
		}),
	}
	cfg.Flags().StringSliceVar(&feats, "feature", nil, "feature to include (repeatable; default: all)")
	cfg.Flags().StringVar(&ssh, "ssh", "", "run the servers on a remote host over ssh, e.g. pi@raspberrypi")

	g.AddCommand(
		annotate(serve, "optional", false, ""),
		annotate(list, "no", false, "MCPListOutput"),
		annotate(cfg, "no", false, "MCPConfigOutput"),
	)
	return g
}

func (e *cliEnv) serveMCP(ctx context.Context, f mcpFeature, log *slog.Logger) error {
	tools := make([]mcp.Tool, len(f.Tools))
	for i, t := range f.Tools {
		tools[i] = t.tool
	}
	s := &mcp.Server{
		Name: "hearthctl-" + f.Name, Version: e.version, Instructions: f.Instructions,
		Tools: tools, Log: log,
		Call: func(ctx context.Context, name string, args map[string]any) (*mcp.CallResult, error) {
			def, _ := f.tool(name) // the server only calls listed tools
			return e.callMCPTool(def, args, log), nil
		},
	}
	log.Info("mcp server starting", "feature", f.Name, "tools", len(tools))
	return s.Serve(ctx, e.in, e.out)
}

// callMCPTool runs the tool's CLI command in-process with --json, so MCP
// behaviour is exactly CLI behaviour. Stdin is empty: nothing ever prompts.
func (e *cliEnv) callMCPTool(def mcpToolDef, args map[string]any, log *slog.Logger) *mcp.CallResult {
	argv, aerr := def.argv(args, append([]string{"--json"}, e.mcpGlobalArgs()...))
	if aerr != nil {
		return mcp.TextResult(api.ErrorResponse{Error: *aerr}, true)
	}
	var out, errb bytes.Buffer
	code := run(argv, strings.NewReader(def.stdinValue(args)), &out, &errb, e.version)
	if errb.Len() > 0 {
		log.Debug("tool stderr", "tool", def.tool.Name, "stderr", strings.TrimSpace(errb.String()))
	}
	log.Info("mcp tool done", "tool", def.tool.Name, "exit", code)

	var doc any
	if err := json.Unmarshal(out.Bytes(), &doc); err != nil || doc == nil {
		doc = map[string]any{"exitCode": code, "output": strings.TrimSpace(out.String())}
	}
	if _, ok := doc.(map[string]any); !ok {
		doc = map[string]any{"result": doc}
	}
	return mcp.TextResult(doc, code != ExitOK)
}

// argv converts tool arguments to CLI args: path, fixed flags, --flag=value,
// extra, then "--" and the positionals (so values starting with "-" are never flags).
func (d mcpToolDef) argv(args map[string]any, extra []string) ([]string, *api.Error) {
	known := map[string]mcpParam{}
	names := make([]string, 0, len(d.params))
	for _, p := range d.params {
		known[p.prop] = p
		names = append(names, p.prop)
	}
	hint := "valid arguments: " + strings.Join(names, ", ")
	if len(names) == 0 {
		hint = "this tool takes no arguments"
	}
	keys := make([]string, 0, len(args))
	for k := range args {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if _, ok := known[k]; !ok {
			return nil, newErr(api.CodeInvalidArgument, hint, "unknown argument %q", k)
		}
	}

	argv := append(strings.Fields(d.spec.path), d.spec.fixed...)
	var pos []string
	for _, p := range d.params {
		v, ok := args[p.prop]
		if !ok || v == nil {
			if p.required {
				return nil, newErr(api.CodeInvalidArgument, hint, "missing required argument %q", p.prop)
			}
			continue
		}
		if p.kind == "stdin" {
			if _, ok := v.(string); !ok {
				return nil, newErr(api.CodeInvalidArgument, hint, "argument %q: want a string", p.prop)
			}
			continue
		}
		vals, err := mcpValues(p, v)
		if err != nil {
			return nil, newErr(api.CodeInvalidArgument, hint, "argument %q: %v", p.prop, err)
		}
		if p.flag == "" {
			pos = append(pos, vals...)
			continue
		}
		for _, s := range vals {
			argv = append(argv, "--"+p.flag+"="+s)
		}
	}
	argv = append(append(argv, extra...), "--")
	argv = append(argv, d.spec.bound...)
	return append(argv, pos...), nil
}

// stdinValue is the tool's stdin argument ("" when it has none).
func (d mcpToolDef) stdinValue(args map[string]any) string {
	if d.spec.stdin == "" {
		return ""
	}
	s, _ := args[d.spec.stdin].(string)
	return s
}

func mcpValues(p mcpParam, v any) ([]string, error) {
	switch p.kind {
	case "boolean":
		if b, ok := v.(bool); ok {
			return []string{fmt.Sprint(b)}, nil
		}
		return nil, fmt.Errorf("want a boolean")
	case "integer":
		if n, ok := v.(float64); ok && n == math.Trunc(n) {
			return []string{fmt.Sprintf("%d", int64(n))}, nil
		}
		return nil, fmt.Errorf("want an integer")
	case "number":
		if n, ok := v.(float64); ok {
			return []string{fmt.Sprint(n)}, nil
		}
		return nil, fmt.Errorf("want a number")
	case "array":
		arr, ok := v.([]any)
		if !ok {
			return nil, fmt.Errorf("want an array of strings")
		}
		out := make([]string, 0, len(arr))
		for _, x := range arr {
			s, ok := x.(string)
			if !ok {
				return nil, fmt.Errorf("want an array of strings")
			}
			out = append(out, s)
		}
		return out, nil
	}
	s, ok := v.(string)
	if !ok {
		return nil, fmt.Errorf("want a string")
	}
	return []string{s}, nil
}
