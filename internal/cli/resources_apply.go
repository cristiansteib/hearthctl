package cli

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	osexec "os/exec"
	"strings"

	"github.com/spf13/cobra"

	"github.com/cristiansteib/hearthctl/internal/api"
	"github.com/cristiansteib/hearthctl/internal/resources"
)

// maxManifest bounds what apply reads.
const maxManifest = 1 << 20

func printResults(w io.Writer, out ResourceApplyOutput) {
	for _, r := range out.Results {
		line := resourceRef(r.Kind, r.Name) + " " + r.Action
		if out.DryRun {
			line += " (dry run)"
		}
		fmt.Fprintln(w, line)
		if r.Message != "" {
			fmt.Fprintln(w, "note: "+r.Message)
		}
	}
}

func readManifest(in io.Reader, file string) ([]byte, error) {
	var r io.Reader = in
	if file != "-" {
		f, err := os.Open(file)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil, newErr(api.CodeNotFound, "pass an existing file, or - for stdin", "%v", err)
			}
			return nil, err
		}
		defer f.Close()
		r = f
	}
	b, err := io.ReadAll(io.LimitReader(r, maxManifest+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxManifest {
		return nil, newErr(api.CodeInvalidArgument, "split the manifest", "manifest larger than %d bytes", maxManifest)
	}
	return b, nil
}

func newApplyCmd(e *cliEnv) *cobra.Command {
	var file string
	var dry bool
	var onlyKinds []string
	cmd := &cobra.Command{
		Use:   "apply",
		Short: "Create or update resources from YAML/JSON (all objects in one atomic config write)",
		Long: `Apply one or more objects (YAML documents separated by ---, or a JSON List).
All objects are validated and written in one config update: either all land or
none. An object carrying metadata.resourceVersion is only applied if it is
still current (otherwise: conflict, exit 8); without it the last writer wins.`,
		Example: `  hearthctl get dnsrecord home.example.com -o yaml > rec.yaml
  $EDITOR rec.yaml && hearthctl apply -f rec.yaml
  hearthctl get controllers -o yaml | hearthctl apply -f - --dry-run`,
		Args: cobra.NoArgs,
		RunE: e.runE(func(cmd *cobra.Command, args []string) error {
			if file == "" {
				return newErr(api.CodeInvalidArgument, "pass -f <file> or -f - for stdin", "no manifest given")
			}
			b, err := readManifest(e.in, file)
			if err != nil {
				return err
			}
			objs, err := resources.DecodeObjects(bytes.NewReader(b))
			if err != nil {
				return resErr(err, "")
			}
			if len(objs) == 0 {
				return newErr(api.CodeInvalidArgument, "the manifest holds no objects", "nothing to apply")
			}
			st := e.resourceStore()
			if len(onlyKinds) > 0 {
				for _, o := range objs {
					k, ok := st.Kind(o.Kind)
					if !ok || !containsFold(onlyKinds, k.Name) {
						return newErr(api.CodeInvalidArgument, "this tool only applies "+strings.Join(onlyKinds, ", "), "kind %q not allowed here", o.Kind)
					}
				}
			}
			kind := ""
			if len(objs) == 1 {
				kind = objs[0].Kind
			}
			res, err := st.Apply(cmd.Context(), objs, dry)
			if err != nil {
				return resErr(err, kind)
			}
			out := ResourceApplyOutput{DryRun: dry, Results: res}
			return e.p().emit(out, func(w io.Writer) { printResults(w, out) })
		}),
	}
	cmd.Flags().StringVarP(&file, "filename", "f", "", "manifest file, or - for stdin (required)")
	cmd.Flags().BoolVar(&dry, "dry-run", false, "validate and report what would change; write nothing")
	cmd.Flags().StringSliceVar(&onlyKinds, "only-kind", nil, "refuse objects of other kinds (used by MCP feature servers)")
	_ = cmd.Flags().MarkHidden("only-kind")
	return annotate(cmd, "optional", true, "ResourceApplyOutput")
}

func containsFold(l []string, s string) bool {
	for _, x := range l {
		if strings.EqualFold(x, s) {
			return true
		}
	}
	return false
}

func newDeleteCmd(e *cliEnv) *cobra.Command {
	var dry bool
	var rv string
	cmd := &cobra.Command{
		Use:   "delete <kind> [name]",
		Short: "Delete a resource (a DNSRecord stops being managed; it stays in Cloudflare)",
		Args:  cobra.RangeArgs(1, 2),
		RunE: e.runE(func(cmd *cobra.Command, args []string) error {
			kind, name, err := splitRef(args, true)
			if err != nil {
				return err
			}
			st := e.resourceStore()
			k, err := resolveKind(st, kind)
			if err != nil {
				return err
			}
			var res resources.ApplyResult
			if vd, ok := st.(resources.VersionedDeleter); ok {
				res, err = vd.DeleteVersion(cmd.Context(), k.Name, name, rv, dry)
			} else {
				res, err = st.Delete(cmd.Context(), k.Name, name, dry)
			}
			if err != nil {
				return resErr(err, k.Plural)
			}
			out := ResourceApplyOutput{DryRun: dry, Results: []resources.ApplyResult{res}}
			return e.p().emit(out, func(w io.Writer) { printResults(w, out) })
		}),
	}
	cmd.Flags().BoolVar(&dry, "dry-run", false, "report what would be deleted; write nothing")
	cmd.Flags().StringVar(&rv, "resource-version", "", "only delete if the object is still at this metadata.resourceVersion")
	return annotate(cmd, "optional", true, "ResourceApplyOutput")
}

// ---- edit ----

// editIsTTY is a seam for tests (edit needs an interactive terminal).
var editIsTTY = func(e *cliEnv) bool { return e.isTTY() }

const editHeader = `# Edit the object below and save; close without saving to cancel.
# Lines starting with '#' are ignored. Status is read-only and not shown.
`

func editorCommand() []string {
	for _, v := range []string{"VISUAL", "EDITOR"} {
		if f := strings.Fields(os.Getenv(v)); len(f) > 0 {
			return f
		}
	}
	return []string{"vi"}
}

// stripErrorLines drops the leading "# error:"/"# your change" block a
// previous round prepended.
func stripPrepended(s string) string {
	lines := strings.SplitAfter(s, "\n")
	i := 0
	for i < len(lines) && strings.HasPrefix(lines[i], "# error:") || i < len(lines) && strings.HasPrefix(lines[i], "#   ") ||
		i < len(lines) && strings.HasPrefix(lines[i], "# your change (not applied):") || i < len(lines) && strings.HasPrefix(lines[i], "#| ") {
		i++
	}
	return strings.Join(lines[i:], "")
}

func commentBlock(prefix, s string) string {
	var b strings.Builder
	for _, l := range strings.Split(strings.TrimRight(s, "\n"), "\n") {
		b.WriteString(prefix + l + "\n")
	}
	return b.String()
}

func errorBlock(err error) string {
	msg := err.Error()
	var ae *api.Error
	if errors.As(err, &ae) {
		msg = ae.Message
		if ae.Hint != "" {
			msg += "\n" + ae.Hint
		}
	}
	lines := strings.Split(msg, "\n")
	out := "# error: " + lines[0] + "\n"
	for _, l := range lines[1:] {
		out += "#   " + l + "\n"
	}
	return out
}

func newEditCmd(e *cliEnv) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "edit <kind> [name]",
		Short: "Edit a resource in $VISUAL/$EDITOR and apply it on save (interactive)",
		Long: `Open the object as YAML in $VISUAL, $EDITOR or vi. On save it is validated and
applied; on an error the file is reopened with the error at the top. If the
object changed meanwhile, the editor reopens on the current version with your
attempted change shown as comments. Non-interactive (agents, scripts): use
hearthctl get <kind> <name> -o yaml | ... | hearthctl apply -f -`,
		Args: cobra.RangeArgs(1, 2),
		RunE: e.runE(func(cmd *cobra.Command, args []string) error {
			kind, name, err := splitRef(args, true)
			if err != nil {
				return err
			}
			if e.jsonOut || !editIsTTY(e) {
				return newErr(api.CodeInvalidArgument,
					"edit is interactive; use `hearthctl get "+kind+" "+name+" -o yaml > f.yaml`, change it, then `hearthctl apply -f f.yaml` (or `hearthctl patch`)",
					"edit needs an interactive terminal")
			}
			return e.edit(cmd, kind, name)
		}),
	}
	return annotate(cmd, "optional", true, "ResourceApplyOutput")
}

func (e *cliEnv) edit(cmd *cobra.Command, kindArg, name string) error {
	ctx := cmd.Context()
	st := e.resourceStore()
	k, ok := st.Kind(kindArg)
	if !ok {
		return resErr(fmt.Errorf("%w %q", resources.ErrUnknownKind, kindArg), "")
	}
	if k.ReadOnly {
		return resErr(fmt.Errorf("%w: %s", resources.ErrReadOnly, k.Name), k.Plural)
	}
	render := func() (string, error) {
		o, err := st.Get(ctx, k.Name, name)
		if err != nil {
			return "", resErr(err, k.Plural)
		}
		o.Status = nil
		b, err := resources.ObjectYAML(o)
		return editHeader + string(b), err
	}
	body, err := render()
	if err != nil {
		return err
	}
	f, err := os.CreateTemp("", "hearthctl-edit-*.yaml")
	if err != nil {
		return err
	}
	path := f.Name()
	f.Close()
	keep := false
	defer func() {
		if !keep {
			os.Remove(path)
		}
	}()

	content := body // what the user is shown (without prepended blocks)
	shown := body   // full file content written
	var lastErr error
	for {
		if err := os.WriteFile(path, []byte(shown), 0o600); err != nil {
			return err
		}
		ed := editorCommand()
		c := osexec.CommandContext(ctx, ed[0], append(ed[1:], path)...)
		c.Stdin, c.Stdout, c.Stderr = e.in, e.out, e.err
		if err := c.Run(); err != nil {
			return newErr(api.CodeInternal, "set $EDITOR to a working editor", "editor %s failed: %v", ed[0], err)
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		edited := stripPrepended(string(b))
		if edited == content {
			if lastErr != nil {
				keep = true
				fmt.Fprintf(e.err, "Edit cancelled, no valid changes were saved. Your last edit is in %s\n", path)
				return lastErr
			}
			fmt.Fprintln(e.out, "Edit cancelled, no changes made.")
			return nil
		}
		objs, err := resources.DecodeObjects(strings.NewReader(edited))
		if err == nil {
			switch {
			case len(objs) != 1:
				err = fmt.Errorf("%w: the file must hold exactly one object", resources.ErrInvalid)
			case !strings.EqualFold(objs[0].Kind, k.Name) || resources.NormalizeName(objs[0].Metadata.Name) != resources.NormalizeName(name):
				err = fmt.Errorf("%w: kind and metadata.name cannot be changed in edit (create others with apply)", resources.ErrInvalid)
			}
		}
		var res []resources.ApplyResult
		if err == nil {
			res, err = st.Apply(ctx, objs, false)
		}
		if err == nil {
			if res[0].Action == resources.ActionUnchanged {
				fmt.Fprintln(e.out, "Edit cancelled, no changes made.")
				return nil
			}
			out := ResourceApplyOutput{Results: res}
			return e.p().emit(out, func(w io.Writer) { printResults(w, out) })
		}
		lastErr = resErr(err, k.Plural)
		if errors.Is(err, resources.ErrConflict) {
			cur, rerr := render()
			if rerr != nil {
				return rerr
			}
			content = cur
			shown = errorBlock(lastErr) + "# your change (not applied):\n" + commentBlock("#| ", edited) + cur
			continue
		}
		content = edited
		shown = errorBlock(lastErr) + edited
	}
}
