package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	osexec "os/exec"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"

	"github.com/cristiansteib/hearthctl/internal/api"
	"github.com/cristiansteib/hearthctl/internal/controllers/ddns"
	"github.com/cristiansteib/hearthctl/internal/resources"
	"github.com/cristiansteib/hearthctl/internal/runtime"
)

// splitRef accepts `<kind> <name>` and `<kind>/<name>` (the name may itself
// contain a slash, e.g. rec/home.example.com/AAAA). needName requires a name.
func splitRef(args []string, needName bool) (kind, name string, err error) {
	switch len(args) {
	case 1:
		kind, name, _ = strings.Cut(args[0], "/")
	case 2:
		if strings.Contains(args[0], "/") {
			return "", "", newErr(api.CodeInvalidArgument, "use `<kind> <name>` or `<kind>/<name>`, not both", "unexpected argument %q", args[1])
		}
		kind, name = args[0], args[1]
	}
	if needName && name == "" {
		return "", "", newErr(api.CodeInvalidArgument, "pass `<kind> <name>` or `<kind>/<name>`, e.g. rec/home.example.com", "a resource name is required")
	}
	return kind, name, nil
}

// resolveKind returns the kind or an unknown-kind error.
func resolveKind(st resources.Store, kind string) (resources.Kind, error) {
	k, ok := st.Kind(kind)
	if !ok {
		return k, resErr(fmt.Errorf("%w %q", resources.ErrUnknownKind, kind), "")
	}
	return k, nil
}

// ---- create ----

func newCreateCmd(e *cliEnv) *cobra.Command {
	var zone, typ string
	var proxied, create, dry bool
	var ttl int
	cmd := &cobra.Command{
		Use:   "create <kind> [name]",
		Short: "Create a resource from flags (DNS records: `create rec <fqdn>`; the zone is discovered)",
		Example: `  hearthctl create rec home.example.com
  hearthctl create rec vpn.example.com --type AAAA --create --ttl 300`,
		Args: cobra.RangeArgs(1, 2),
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
			if k.Name != resources.KindDNSRecord {
				return newErr(api.CodeInvalidArgument, "create other kinds with `hearthctl apply -f`", "create from flags supports DNS records only (kind %s)", k.Name)
			}
			if ttl < 0 {
				return newErr(api.CodeInvalidArgument, "use 0 to keep the existing TTL", "--ttl must be >= 0")
			}
			spec, err := resources.SpecNode(ddns.RecordResourceSpec{
				Zone: strings.ToLower(strings.TrimSpace(zone)), Type: strings.ToUpper(typ), Proxied: proxied, TTL: ttl, Create: create,
			})
			if err != nil {
				return err
			}
			obj := resources.Object{APIVersion: resources.APIVersion, Kind: k.Name, Metadata: resources.Metadata{Name: name}, Spec: spec}
			cr, ok := st.(resources.Creator)
			if !ok {
				return newErr(api.CodeInternal, "", "store cannot create")
			}
			res, err := cr.Create(cmd.Context(), []resources.Object{obj}, dry)
			if errors.Is(err, resources.ErrConflict) {
				return newErr(CodeConflict, "change it with `hearthctl patch rec "+name+` -p '{"spec":{...}}'`+"` or `hearthctl edit rec "+name+"`", "%v", err)
			}
			if err != nil {
				return resErr(err, k.Plural)
			}
			out := ResourceApplyOutput{DryRun: dry, Results: res}
			return e.p().emit(out, func(w io.Writer) { printResults(w, out) })
		}),
	}
	f := cmd.Flags()
	f.StringVar(&zone, "zone", "", "Cloudflare zone (default: the longest zone of your account that contains the name)")
	f.StringVar(&typ, "type", "", "record type A or AAAA (default: A when ipv4, AAAA when ipv6)")
	f.BoolVar(&proxied, "proxied", false, "proxy through Cloudflare (only applied when hearthctl creates the record)")
	f.IntVar(&ttl, "ttl", 0, "TTL in seconds (0 = keep existing / auto on create)")
	f.BoolVar(&create, "create", false, "create the record in Cloudflare when it is missing (default: never)")
	f.BoolVar(&dry, "dry-run", false, "validate and report; write nothing")
	return annotate(cmd, "optional", true, "ResourceApplyOutput")
}

// ---- patch ----

// mergePatch applies an RFC 7386 JSON merge patch to target.
func mergePatch(target, patch any) any {
	p, ok := patch.(map[string]any)
	if !ok {
		return patch
	}
	t, ok := target.(map[string]any)
	if !ok {
		t = map[string]any{}
	} else {
		c := make(map[string]any, len(t))
		for k, v := range t {
			c[k] = v
		}
		t = c
	}
	for k, v := range p {
		if v == nil {
			delete(t, k)
			continue
		}
		t[k] = mergePatch(t[k], v)
	}
	return t
}

// patchObject merge-patches o's spec. The patch is an object patch
// ({"spec": {...}}, optionally metadata.resourceVersion as a precondition)
// or, when it has neither key, a patch of the spec itself.
func patchObject(o resources.Object, raw string) (resources.Object, error) {
	var p any
	if err := yaml.Unmarshal([]byte(raw), &p); err != nil {
		return o, fmt.Errorf("%w: patch is not JSON or YAML: %v", resources.ErrInvalid, err)
	}
	pm, ok := p.(map[string]any)
	if !ok {
		return o, fmt.Errorf("%w: patch must be an object, e.g. '{\"spec\":{\"ttl\":300}}'", resources.ErrInvalid)
	}
	specPatch := any(pm)
	_, hasSpec := pm["spec"]
	_, hasMeta := pm["metadata"]
	if hasSpec || hasMeta {
		for k := range pm {
			if k != "spec" && k != "metadata" {
				return o, fmt.Errorf("%w: patch.%s: only spec (and metadata.resourceVersion) can be patched", resources.ErrInvalid, k)
			}
		}
		specPatch = pm["spec"]
		if md, ok := pm["metadata"].(map[string]any); ok {
			for k, v := range md {
				if k != "resourceVersion" {
					return o, fmt.Errorf("%w: patch.metadata.%s: only resourceVersion is allowed (as a precondition)", resources.ErrInvalid, k)
				}
				o.Metadata.ResourceVersion = fmt.Sprint(v)
			}
		}
	}
	var cur any
	if o.Spec != nil {
		if err := o.Spec.Decode(&cur); err != nil {
			return o, err
		}
	}
	if specPatch != nil {
		cur = mergePatch(cur, specPatch)
	}
	n, err := resources.SpecNode(cur)
	if err != nil {
		return o, err
	}
	o.Spec, o.Status = n, nil
	return o, nil
}

// patch applies a merge patch through Store.Apply, retrying when a
// concurrent writer changed the object between read and write (unless the
// patch itself pins a resourceVersion).
func (e *cliEnv) patch(ctx context.Context, kind, name, raw string, dry bool) (ResourceApplyOutput, error) {
	st := e.resourceStore()
	k, err := resolveKind(st, kind)
	if err != nil {
		return ResourceApplyOutput{}, err
	}
	if k.ReadOnly {
		return ResourceApplyOutput{}, resErr(fmt.Errorf("%w: %s", resources.ErrReadOnly, k.Name), k.Plural)
	}
	for attempt := 0; ; attempt++ {
		o, err := st.Get(ctx, k.Name, name)
		if err != nil {
			return ResourceApplyOutput{}, resErr(err, k.Plural)
		}
		rv := o.Metadata.ResourceVersion
		po, err := patchObject(o, raw)
		if err != nil {
			return ResourceApplyOutput{}, resErr(err, k.Plural)
		}
		pinned := po.Metadata.ResourceVersion != rv
		res, err := st.Apply(ctx, []resources.Object{po}, dry)
		if errors.Is(err, resources.ErrConflict) && !pinned && attempt < 3 {
			continue
		}
		if err != nil {
			return ResourceApplyOutput{}, resErr(err, k.Plural)
		}
		return ResourceApplyOutput{DryRun: dry, Results: res}, nil
	}
}

func newPatchCmd(e *cliEnv) *cobra.Command {
	var raw, typ string
	var dry bool
	cmd := &cobra.Command{
		Use:   "patch <kind> [name]",
		Short: "Change fields of a resource with a JSON merge patch (validated and applied atomically)",
		Long: `Apply an RFC 7386 JSON merge patch (JSON or YAML) to a resource's spec: keys
you give replace, null removes, everything else stays. Pass an object patch
({"spec":{...}}) or just the spec fields. metadata.resourceVersion in the
patch is a precondition (conflict, exit 8, when stale).`,
		Example: `  hearthctl patch rec home.example.com -p '{"spec":{"ttl":300}}'
  hearthctl patch ctl/ddns -p '{"spec":{"settings":{"interval":"10m"}}}'
  hearthctl patch controller ddns -p 'dryRun: true' --dry-run`,
		Args: cobra.RangeArgs(1, 2),
		RunE: e.runE(func(cmd *cobra.Command, args []string) error {
			kind, name, err := splitRef(args, true)
			if err != nil {
				return err
			}
			if typ != "merge" {
				return newErr(api.CodeInvalidArgument, "use --type merge", "unsupported patch type %q", typ)
			}
			if strings.TrimSpace(raw) == "" {
				return newErr(api.CodeInvalidArgument, `pass -p '{"spec":{...}}'`, "no patch given")
			}
			out, err := e.patch(cmd.Context(), kind, name, raw, dry)
			if err != nil {
				return err
			}
			return e.p().emit(out, func(w io.Writer) { printResults(w, out) })
		}),
	}
	cmd.Flags().StringVarP(&raw, "patch", "p", "", "the merge patch, JSON or YAML (required)")
	cmd.Flags().StringVar(&typ, "type", "merge", "patch type (only merge)")
	cmd.Flags().BoolVar(&dry, "dry-run", false, "validate and report; write nothing")
	return annotate(cmd, "optional", true, "ResourceApplyOutput")
}

// ---- enable / disable ----

func newToggleCmd(e *cliEnv, enable bool) *cobra.Command {
	verb := map[bool]string{true: "enable", false: "disable"}[enable]
	cmd := &cobra.Command{
		Use:   verb + " <controller>",
		Short: strings.ToUpper(verb[:1]) + verb[1:] + " a controller (the daemon picks it up)",
		Args:  cobra.ExactArgs(1),
		RunE: e.runE(func(cmd *cobra.Command, args []string) error {
			name := strings.TrimPrefix(strings.TrimPrefix(args[0], "controller/"), "ctl/")
			if _, ok := runtime.Registered()[name]; !ok {
				return newErr(api.CodeNotFound, "available controllers: "+strings.Join(registeredNames(), ", "), "unknown controller %q", name)
			}
			out, err := e.patch(cmd.Context(), resources.KindController, name, fmt.Sprintf(`{"spec":{"enabled":%t}}`, enable), false)
			if err != nil {
				return err
			}
			return e.p().emit(out, func(w io.Writer) {
				if out.Results[0].Action == resources.ActionUnchanged {
					fmt.Fprintf(w, "%s already %sd (no change)\n", name, verb)
					return
				}
				fmt.Fprintf(w, "%s %sd\n", name, verb)
			})
		}),
	}
	return annotate(cmd, "optional", true, "ResourceApplyOutput")
}

// ---- reconcile ----

func newReconcileCmd(e *cliEnv) *cobra.Command {
	var wait time.Duration
	cmd := &cobra.Command{
		Use:   "reconcile <kind> [name]",
		Short: "Reconcile now: a controller, or the controller that owns an object (needs the daemon)",
		Example: `  hearthctl reconcile ctl/ddns
  hearthctl reconcile rec/home.example.com --wait 1m`,
		Args: cobra.RangeArgs(1, 2),
		RunE: e.runE(func(cmd *cobra.Command, args []string) error {
			kind, name, err := splitRef(args, true)
			if err != nil {
				return err
			}
			ctl, err := e.ownerController(cmd.Context(), kind, name)
			if err != nil {
				return err
			}
			return e.reconcile(cmd.Context(), ctl, wait)
		}),
	}
	cmd.Flags().DurationVar(&wait, "wait", 30*time.Second, "wait this long for the reconcile to finish (0 = fire and forget)")
	return annotate(cmd, "yes", true, "ControllerReconcileOutput")
}

func (e *cliEnv) ownerController(ctx context.Context, kind, name string) (string, error) {
	st := e.resourceStore()
	k, err := resolveKind(st, kind)
	if err != nil {
		return "", err
	}
	if k.Name == resources.KindController {
		return name, nil
	}
	o, err := st.Get(ctx, k.Name, name)
	if err != nil {
		return "", resErr(err, k.Plural)
	}
	if o.Metadata.Owner == "" {
		return "", newErr(api.CodeInvalidArgument, "reconcile a controller: `hearthctl reconcile ctl/<name>`", "%s %q has no owning controller", k.Name, name)
	}
	return o.Metadata.Owner, nil
}

func (e *cliEnv) reconcile(ctx context.Context, name string, wait time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, wait+10*time.Second)
	defer cancel()
	st, err := e.client().Reconcile(ctx, name, api.ReconcileRequest{Wait: wait})
	if err != nil {
		return err
	}
	out := ControllerReconcileOutput{Waited: wait > 0, Controller: st}
	return e.p().emit(out, func(w io.Writer) { controllerTable(w, []runtime.ControllerStatus{st}) })
}

// ---- check ----

// CheckAllOutput is the JSON shape of `check` without a controller name.
// `check <controller>` prints a single CheckOutput.
type CheckAllOutput struct {
	OK          bool                   `json:"ok"`
	Controllers map[string]CheckOutput `json:"controllers"`
}

// ControllerReconcileOutput is the JSON shape of `reconcile`.
type ControllerReconcileOutput struct {
	Waited     bool                     `json:"waited"`
	Controller runtime.ControllerStatus `json:"controller"`
}

func newCheckCmd(e *cliEnv) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "check [controller]",
		Short: "Dry-run reconcile (changes nothing; exit 7 when not in sync). Default: every enabled controller and ddns",
		Long: `Run one dry-run reconcile per controller, in the daemon when it is reachable
(else in-process, which needs root to read credentials). Nothing is changed.
With a controller name the output is one CheckOutput; without, a
CheckAllOutput keyed by controller (every enabled controller, plus ddns).`,
		Args: cobra.MaximumNArgs(1),
		RunE: e.runE(func(cmd *cobra.Command, args []string) error {
			if len(args) == 1 {
				name := strings.TrimPrefix(strings.TrimPrefix(args[0], "controller/"), "ctl/")
				out, code, err := e.checkController(cmd.Context(), name)
				if err != nil {
					return err
				}
				if err := e.p().emit(out, func(w io.Writer) { renderCheck(w, out) }); err != nil {
					return err
				}
				if !out.OK {
					return &exitError{code: code}
				}
				return nil
			}
			cfg, err := e.loadConfig()
			if err != nil {
				return err
			}
			names := map[string]bool{ddns.Name: true}
			for n, cc := range cfg.Controllers {
				if _, ok := runtime.Registered()[n]; ok && cc.Enabled {
					names[n] = true
				}
			}
			sorted := make([]string, 0, len(names))
			for n := range names {
				sorted = append(sorted, n)
			}
			sort.Strings(sorted)
			all := CheckAllOutput{OK: true, Controllers: map[string]CheckOutput{}}
			code := ExitOK
			for _, n := range sorted {
				out, c, err := e.checkController(cmd.Context(), n)
				if err != nil {
					return err
				}
				all.Controllers[n] = out
				if !out.OK {
					all.OK = false
					if code == ExitOK || c == ExitTimeout {
						code = c
					}
				}
			}
			if err := e.p().emit(all, func(w io.Writer) {
				for i, n := range sorted {
					if i > 0 {
						fmt.Fprintln(w)
					}
					renderCheck(w, all.Controllers[n])
				}
			}); err != nil {
				return err
			}
			if !all.OK {
				return &exitError{code: code}
			}
			return nil
		}),
	}
	return annotate(cmd, "optional", false, "CheckOutput|CheckAllOutput")
}

// ---- logs ----

// journalctl is a seam for tests.
var journalctl = "journalctl"

func newLogsCmd(e *cliEnv) *cobra.Command {
	var follow bool
	var since string
	var lines int
	cmd := &cobra.Command{
		Use:   "logs",
		Short: "Show the daemon's logs (journalctl -u hearthctl)",
		Example: `  hearthctl logs -n 50
  hearthctl logs -f --since "10 min ago"`,
		Args: cobra.NoArgs,
		RunE: e.runE(func(cmd *cobra.Command, args []string) error {
			if e.jsonOut {
				return newErr(api.CodeInvalidArgument, "read logs as text, or run `journalctl -u hearthctl -o json`", "logs has no --json output")
			}
			path, err := osexec.LookPath(journalctl)
			if err != nil {
				return newErr(api.CodeUnavailable, "the daemon logs to the systemd journal; on hosts without journald look at the service manager's logs", "journalctl not found")
			}
			argv := []string{"-u", "hearthctl", "-o", "cat", "--no-pager"}
			if lines > 0 {
				argv = append(argv, "-n", strconv.Itoa(lines))
			}
			if since != "" {
				argv = append(argv, "--since", since)
			}
			if follow {
				argv = append(argv, "-f")
			}
			var errb bytes.Buffer
			c := osexec.CommandContext(cmd.Context(), path, argv...)
			c.Stdout, c.Stderr = e.out, io.MultiWriter(e.err, &errb)
			runErr := c.Run()
			msg := strings.ToLower(errb.String())
			if strings.Contains(msg, "insufficient permissions") || strings.Contains(msg, "not seeing messages") || strings.Contains(msg, "permission denied") {
				return newErr(api.CodePermissionDenied, "add your user to the systemd-journal group (sudo usermod -aG systemd-journal $USER, then log in again) or use sudo",
					"not allowed to read the hearthctl journal")
			}
			if runErr != nil && cmd.Context().Err() == nil {
				return newErr(api.CodeInternal, "", "journalctl: %v", runErr)
			}
			return nil
		}),
	}
	cmd.Flags().BoolVarP(&follow, "follow", "f", false, "keep printing new lines")
	cmd.Flags().StringVar(&since, "since", "", `only lines since this time, e.g. "1h ago" or "2026-01-02 10:00"`)
	cmd.Flags().IntVarP(&lines, "lines", "n", 100, "number of recent lines (0 = all)")
	return annotate(cmd, "no", false, "none")
}
