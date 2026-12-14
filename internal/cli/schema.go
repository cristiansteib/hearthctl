package cli

import (
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// SchemaDoc is the JSON shape of `hearthctl schema`.
type SchemaDoc struct {
	Name        string          `json:"name"`
	Version     string          `json:"version"`
	Description string          `json:"description"`
	GlobalFlags []SchemaFlag    `json:"globalFlags"`
	ExitCodes   []SchemaExit    `json:"exitCodes"`
	ErrorCodes  []string        `json:"errorCodes"`
	Conventions []string        `json:"conventions"`
	Commands    []SchemaCommand `json:"commands"`
}

type SchemaExit struct {
	Code        int    `json:"code"`
	ErrorCode   string `json:"errorCode,omitempty"`
	Description string `json:"description"`
}

type SchemaFlag struct {
	Name        string `json:"name"`
	Shorthand   string `json:"shorthand,omitempty"`
	Type        string `json:"type"`
	Default     string `json:"default"`
	Description string `json:"description"`
	Repeatable  bool   `json:"repeatable,omitempty"`
}

type SchemaArg struct {
	Name     string `json:"name"`
	Required bool   `json:"required"`
	Variadic bool   `json:"variadic,omitempty"`
}

type SchemaCommand struct {
	Path        string       `json:"path"` // e.g. "config show"
	Use         string       `json:"use"`
	Description string       `json:"description"`
	Group       bool         `json:"group,omitempty"` // only holds subcommands
	Args        []SchemaArg  `json:"args"`
	Flags       []SchemaFlag `json:"flags"`
	// NeedsDaemon: "yes" (fails with unavailable if down), "no", or "optional".
	NeedsDaemon string `json:"needsDaemon"`
	Mutates     bool   `json:"mutates"`
	// Output is the Go type name of the --json success document ("none" if no document).
	Output string `json:"output"`
}

func newSchemaCmd(e *cliEnv, root *cobra.Command) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "schema",
		Short: "Print the machine-readable command tree (always JSON)",
		Args:  cobra.NoArgs,
		RunE: e.runE(func(cmd *cobra.Command, args []string) error {
			return writeJSON(e.out, buildSchema(root, e.version))
		}),
	}
	return annotate(cmd, "no", false, "SchemaDoc")
}

func buildSchema(root *cobra.Command, version string) SchemaDoc {
	doc := SchemaDoc{
		Name:        root.Name(),
		Version:     version,
		Description: root.Short,
		GlobalFlags: flagSpecs(root.PersistentFlags()),
		ErrorCodes:  ErrorCodes(),
		ExitCodes: []SchemaExit{
			{Code: ExitOK, Description: "success"},
			{Code: ExitInternal, ErrorCode: "internal", Description: "internal error"},
			{Code: ExitUsage, ErrorCode: "invalid_argument", Description: "invalid argument or usage"},
			{Code: ExitNotFound, ErrorCode: "not_found", Description: "resource not found"},
			{Code: ExitUnavailable, ErrorCode: "unavailable", Description: "daemon not running or dependency unreachable"},
			{Code: ExitPermission, ErrorCode: "permission_denied", Description: "permission denied (try sudo)"},
			{Code: ExitTimeout, ErrorCode: "timeout", Description: "operation timed out"},
			{Code: ExitNotReady, ErrorCode: CodeNotReady, Description: "controller(s) not Ready (status --check / --wait-ready, check)"},
			{Code: ExitConflict, ErrorCode: CodeConflict, Description: "resource changed since it was read (stale metadata.resourceVersion in apply/patch/edit/delete), or create of an existing object"},
		},
		Conventions: []string{
			"With --json stdout holds exactly one JSON document: the command's output type, or {\"error\":{\"code\",\"message\",\"hint\"}}.",
			"Logs and human diagnostics go to stderr only.",
			"Commands never prompt when --json, --yes or stdin is not a TTY; missing input is an invalid_argument error whose hint names the flag to pass.",
			"Config-editing commands work without the daemon and ask a running daemon to reload afterwards.",
			"Writing /etc needs root; set HEARTHCTL_CONFIG / HEARTHCTL_SECRETS_DIR for unprivileged use.",
		},
	}
	var walk func(c *cobra.Command)
	walk = func(c *cobra.Command) {
		for _, sub := range c.Commands() {
			if sub.Hidden || sub.Name() == "help" || sub.Name() == "completion" {
				continue
			}
			doc.Commands = append(doc.Commands, commandSpec(sub))
			walk(sub)
		}
	}
	walk(root)
	return doc
}

func commandSpec(c *cobra.Command) SchemaCommand {
	out := c.Annotations[annOutput]
	if out == "" {
		out = "none"
	}
	nd := c.Annotations[annDaemon]
	if nd == "" {
		nd = "no"
	}
	return SchemaCommand{
		Path:        strings.TrimPrefix(c.CommandPath(), c.Root().Name()+" "),
		Use:         c.Use,
		Description: c.Short,
		Group:       c.HasSubCommands(),
		Args:        argSpecs(c.Use),
		Flags:       flagSpecs(c.LocalNonPersistentFlags()),
		NeedsDaemon: nd,
		Mutates:     c.Annotations[annMutates] == "true",
		Output:      out,
	}
}

func argSpecs(use string) []SchemaArg {
	args := []SchemaArg{}
	fields := strings.Fields(use)
	if len(fields) < 2 {
		return args
	}
	for _, f := range fields[1:] {
		if !strings.HasPrefix(f, "<") && !strings.HasPrefix(f, "[") {
			continue
		}
		a := SchemaArg{Required: strings.HasPrefix(f, "<"), Variadic: strings.Contains(f, "...")}
		a.Name = strings.Trim(strings.ReplaceAll(f, "...", ""), "<>[]")
		args = append(args, a)
	}
	return args
}

func flagSpecs(fs *pflag.FlagSet) []SchemaFlag {
	out := []SchemaFlag{}
	fs.VisitAll(func(f *pflag.Flag) {
		typ := f.Value.Type()
		out = append(out, SchemaFlag{
			Name:        f.Name,
			Shorthand:   f.Shorthand,
			Type:        typ,
			Default:     f.DefValue,
			Description: f.Usage,
			Repeatable:  strings.HasSuffix(typ, "Array") || strings.HasSuffix(typ, "Slice"),
		})
	})
	return out
}
