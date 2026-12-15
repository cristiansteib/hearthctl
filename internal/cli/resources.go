package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/cristiansteib/hearthctl/internal/api"
	"github.com/cristiansteib/hearthctl/internal/columns"
	"github.com/cristiansteib/hearthctl/internal/resources"
	"github.com/cristiansteib/hearthctl/internal/runtime"
)

// APIResource is one row of `api-resources`.
type APIResource struct {
	Name        string   `json:"name"`
	Kind        string   `json:"kind"`
	ShortNames  []string `json:"shortNames"`
	ReadOnly    bool     `json:"readOnly"`
	Creatable   bool     `json:"creatable"`
	Deletable   bool     `json:"deletable"`
	Description string   `json:"description"`
	// PrinterColumns are the table columns, the config's
	// additionalPrinterColumns included.
	PrinterColumns []resources.Column `json:"printerColumns"`
}

// APIResourcesOutput is the JSON shape of `api-resources`.
type APIResourcesOutput struct {
	Resources []APIResource `json:"resources"`
}

// ResourceDescribeOutput is the JSON shape of `describe`.
type ResourceDescribeOutput struct {
	Object resources.Object   `json:"object"`
	Events []resources.Object `json:"events"`
}

// ResourceApplyOutput is the JSON shape of `apply`, `delete` and `edit`.
type ResourceApplyOutput struct {
	DryRun  bool                    `json:"dryRun"`
	Results []resources.ApplyResult `json:"results"`
}

func (e *cliEnv) resourceStore() resources.Store {
	return resources.NewStore(resources.StoreOptions{
		ConfigPath: e.paths().Config,
		Client:     e.client(),
		Secrets:    e.store(),
		ZoneNames:  e.cloudflareZoneNames,
	})
}

// resErr maps resource errors to api errors with hints.
func resErr(err error, kind string) error {
	if err == nil {
		return nil
	}
	var ae *api.Error
	if errors.As(err, &ae) {
		return ae
	}
	k := strings.ToLower(kind)
	if k == "" {
		k = "<kind>"
	}
	switch {
	case errors.Is(err, resources.ErrConflict):
		return newErr(CodeConflict, "re-read with `hearthctl get "+k+" <name> -o yaml`, re-apply your change", "%v", err)
	case errors.Is(err, resources.ErrUnknownKind):
		return newErr(api.CodeInvalidArgument, "list kinds with `hearthctl api-resources`", "%v", err)
	case errors.Is(err, resources.ErrNotFound):
		return newErr(api.CodeNotFound, "list them with `hearthctl get "+k+"`", "%v", err)
	case errors.Is(err, resources.ErrReadOnly):
		return newErr(api.CodeInvalidArgument, "Event and Secret objects are read-only; store credentials with `hearthctl auth cloudflare`", "%v", err)
	case errors.Is(err, resources.ErrInvalid):
		return newErr(api.CodeInvalidArgument, "compare with `hearthctl get "+k+" <name> -o yaml`; apply full objects", "%v", err)
	}
	return err
}

func resourceRef(kind, name string) string { return strings.ToLower(kind) + "/" + name }

func newAPIResourcesCmd(e *cliEnv) *cobra.Command {
	return annotate(&cobra.Command{
		Use: "api-resources", Short: "List the resource kinds and their short names (for get, describe, create, patch, apply, delete)", Args: cobra.NoArgs,
		RunE: e.runE(func(cmd *cobra.Command, args []string) error {
			out := APIResourcesOutput{Resources: []APIResource{}}
			for _, k := range e.resourceStore().Kinds() {
				sn := k.ShortNames
				if sn == nil {
					sn = []string{}
				}
				out.Resources = append(out.Resources, APIResource{
					Name: k.Plural, Kind: k.Name, ShortNames: sn, ReadOnly: k.ReadOnly,
					Creatable: k.Creatable, Deletable: k.Deletable, Description: k.Description, PrinterColumns: k.Columns,
				})
			}
			return e.p().emit(out, func(w io.Writer) {
				rows := [][]string{}
				for _, r := range out.Resources {
					rows = append(rows, []string{r.Name, dash(strings.Join(r.ShortNames, ",")), r.Kind, yesNo(r.ReadOnly), r.Description})
				}
				table(w, []string{"NAME", "SHORTNAMES", "KIND", "READONLY", "DESCRIPTION"}, rows)
			})
		}),
	}, "no", false, "APIResourcesOutput")
}

// terminalWidth is the width tables are fitted to (a seam for tests).
var terminalWidth = func(w io.Writer) int {
	if f, ok := w.(*os.File); ok {
		if c, _, err := term.GetSize(int(f.Fd())); err == nil && c > 0 {
			return c
		}
	}
	return 120
}

// resourceTable renders objs with the kind's columns. wide shows every
// column; otherwise columns above priority 1 are dropped, then higher
// priorities first until the table fits the terminal.
func resourceTable(w io.Writer, k resources.Kind, objs []resources.Object, wide bool) {
	cols := k.Columns
	cells := func(cs []resources.Column) ([]string, [][]string) {
		h := make([]string, len(cs))
		for i, c := range cs {
			h[i] = strings.ToUpper(c.Name)
		}
		rows := make([][]string, 0, len(objs))
		for _, o := range objs {
			r := make([]string, len(cs))
			for i, c := range resources.Cells(cs, o) {
				r[i] = dash(c.Text)
			}
			rows = append(rows, r)
		}
		return h, rows
	}
	if !wide {
		maxPrio := 1
		for {
			var keep []resources.Column
			for _, c := range cols {
				if c.Priority <= maxPrio {
					keep = append(keep, c)
				}
			}
			h, rows := cells(keep)
			if maxPrio == 0 || tableWidth(h, rows) <= terminalWidth(w) {
				cols = keep
				break
			}
			maxPrio--
		}
	}
	h, rows := cells(cols)
	table(w, h, rows)
}

// customColumns parses kubectl's custom-columns spec: NAME:.json.path,...
func customColumns(spec string) ([]resources.Column, error) {
	var cols []resources.Column
	for _, part := range strings.Split(spec, ",") {
		name, path, ok := strings.Cut(part, ":")
		if !ok || strings.TrimSpace(name) == "" {
			return nil, newErr(api.CodeInvalidArgument, "like -o custom-columns=NAME:.metadata.name,PHASE:.status.phase",
				"custom column %q: want NAME:<jsonPath>", part)
		}
		cols = append(cols, resources.Column{Name: strings.TrimSpace(name), JSONPath: strings.TrimSpace(path)})
	}
	if err := columns.ValidateAll(cols); err != nil {
		return nil, newErr(api.CodeInvalidArgument, "like -o custom-columns=NAME:.metadata.name,PHASE:.status.phase", "%v", err)
	}
	return cols, nil
}

func tableWidth(h []string, rows [][]string) int {
	widths := make([]int, len(h))
	for i, s := range h {
		widths[i] = len(s)
	}
	for _, r := range rows {
		for i, s := range r {
			widths[i] = max(widths[i], len(s))
		}
	}
	total := 0
	for _, n := range widths {
		total += n + 2
	}
	return total
}

func newGetCmd(e *cliEnv) *cobra.Command {
	var output string
	var watch bool
	cmd := &cobra.Command{
		Use:   "get <kind> [name]",
		Short: "List resources of a kind, or show one (-o yaml prints applyable YAML)",
		Example: `  hearthctl get dnsrecords
  hearthctl get dnsrecord home.example.com -o yaml
  hearthctl get rec/home.example.com -o json
  hearthctl get controllers -o wide
  hearthctl get ctl -o custom-columns=NAME:.metadata.name,PID:.status.process.pid
  hearthctl get ctl ddns -o jsonpath='{.status.process.memoryPeakBytes}'
  hearthctl get events --watch        # new events as they happen
  hearthctl get node -w -o json       # one JSON object per change`,
		Args: cobra.RangeArgs(1, 2),
		RunE: e.runE(func(cmd *cobra.Command, args []string) error {
			kind, name, err := splitRef(args, false)
			if err != nil {
				return err
			}
			st := e.resourceStore()
			k, err := resolveKind(st, kind)
			if err != nil {
				return err
			}
			var objs []resources.Object
			if name != "" {
				o, err := st.Get(cmd.Context(), k.Name, name)
				if err != nil {
					return resErr(err, k.Plural)
				}
				objs = []resources.Object{o}
			} else {
				var err error
				if objs, err = st.List(cmd.Context(), k.Name); err != nil {
					return resErr(err, k.Plural)
				}
			}
			format := output
			if e.jsonOut {
				format = "json"
			}
			if watch {
				return e.watchObjects(cmd.Context(), st, k, name, format, objs)
			}
			switch format {
			case "json":
				if name != "" {
					return writeJSON(e.out, objs[0])
				}
				return writeJSON(e.out, resources.NewList(objs))
			case "yaml":
				return resources.EncodeYAML(e.out, objs...)
			case "", "table", "wide":
				if len(objs) == 0 {
					fmt.Fprintf(e.out, "No %s found.\n", k.Plural)
					return nil
				}
				resourceTable(e.out, k, objs, format == "wide")
				return nil
			}
			if spec, ok := strings.CutPrefix(format, "custom-columns="); ok {
				cols, err := customColumns(spec)
				if err != nil {
					return err
				}
				k.Columns = cols
				resourceTable(e.out, k, objs, true)
				return nil
			}
			if path, ok := strings.CutPrefix(format, "jsonpath="); ok {
				var v any = resources.NewList(objs)
				if name != "" {
					v = objs[0]
				}
				d, err := columns.Document(v)
				if err != nil {
					return err
				}
				s, err := columns.JSONPath(path, d)
				if err != nil {
					return newErr(api.CodeInvalidArgument, "like -o jsonpath='{.items[*].metadata.name}'", "%v", err)
				}
				fmt.Fprintln(e.out, s)
				return nil
			}
			return newErr(api.CodeInvalidArgument, "use -o table, wide, yaml, json, custom-columns=<NAME>:<jsonPath>,... or jsonpath=<path>",
				"unknown output format %q", output)
		}),
	}
	cmd.Flags().StringVarP(&output, "output", "o", "table",
		"output format: table, wide, yaml, json, custom-columns=<NAME>:<jsonPath>,... or jsonpath=<path> (--json implies json)")
	cmd.Flags().BoolVarP(&watch, "watch", "w", false,
		"after listing, print objects again as they change (the daemon streams changes); -o json prints one object per line")
	return annotate(cmd, "optional", false, "resources.List|resources.Object")
}

// watchObjects prints objs, then follows the daemon's change stream and
// prints every object whose printed form changed (table rows without the
// header; with json, one object per line) until interrupted.
func (e *cliEnv) watchObjects(ctx context.Context, st resources.Store, k resources.Kind, name, format string, objs []resources.Object) error {
	w, ok := e.client().(api.Watcher)
	if !ok {
		return newErr(api.CodeUnavailable, "", "this client cannot watch")
	}
	wide := format == "wide"
	switch format {
	case "json", "table", "", "wide":
	default:
		return newErr(api.CodeInvalidArgument, "use --watch with -o table, wide or json", "--watch does not support -o %s", format)
	}
	print := func(objs []resources.Object, header bool) {
		if format == "json" {
			for _, o := range objs {
				b, _ := json.Marshal(o)
				fmt.Fprintln(e.out, string(b))
			}
			return
		}
		var buf bytes.Buffer
		resourceTable(&buf, k, objs, wide)
		out := buf.String()
		if !header {
			_, out, _ = strings.Cut(out, "\n")
		}
		fmt.Fprint(e.out, out)
	}
	fingerprint := func(o resources.Object) string {
		if format == "json" {
			b, _ := json.Marshal(o)
			return string(b)
		}
		var b strings.Builder
		for _, c := range resources.Cells(k.Columns, o) {
			b.WriteString(c.Text + "\x00")
		}
		return b.String()
	}
	seen := map[string]string{}
	for _, o := range objs {
		seen[o.Metadata.Name] = fingerprint(o)
	}
	print(objs, true)
	headerDone := len(objs) > 0 && format != "json"

	changed := make(chan struct{}, 1)
	errc := make(chan error, 1)
	go func() {
		errc <- w.Watch(ctx, func(runtime.Change) error {
			select {
			case changed <- struct{}{}:
			default:
			}
			return nil
		})
	}()
	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-errc:
			if ctx.Err() != nil {
				return nil
			}
			return err
		case <-changed:
		}
		// Changes come in bursts (a reconcile sets several fields): list once.
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(200 * time.Millisecond):
		}
		var now []resources.Object
		if name != "" {
			o, err := st.Get(ctx, k.Name, name)
			if err != nil {
				continue
			}
			now = []resources.Object{o}
		} else {
			var err error
			if now, err = st.List(ctx, k.Name); err != nil {
				continue
			}
		}
		var diff []resources.Object
		for _, o := range now {
			if f := fingerprint(o); seen[o.Metadata.Name] != f {
				seen[o.Metadata.Name] = f
				diff = append(diff, o)
			}
		}
		if len(diff) > 0 {
			print(diff, !headerDone)
			headerDone = format != "json"
		}
	}
}

func newDescribeCmd(e *cliEnv) *cobra.Command {
	return annotate(&cobra.Command{
		Use: "describe <kind> [name]", Short: "Show one resource (<kind> <name> or <kind>/<name>): spec, status, conditions, recent events", Args: cobra.RangeArgs(1, 2),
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
			o, err := st.Get(cmd.Context(), k.Name, name)
			if err != nil {
				return resErr(err, k.Plural)
			}
			out := ResourceDescribeOutput{Object: o, Events: relatedEvents(cmd.Context(), st, k, o)}
			return e.p().emit(out, func(w io.Writer) { renderResource(w, k, out) })
		}),
	}, "optional", false, "ResourceDescribeOutput")
}

// relatedEvents returns up to 10 events of the object's owner (or the
// controller itself); for a DNSRecord only those mentioning its name.
func relatedEvents(ctx context.Context, st resources.Store, k resources.Kind, o resources.Object) []resources.Object {
	out := []resources.Object{}
	owner := o.Metadata.Owner
	if k.Name == resources.KindController {
		owner = o.Metadata.Name
	}
	if owner == "" || k.Name == resources.KindEvent {
		return out
	}
	evs, err := st.List(ctx, resources.KindEvent)
	if err != nil {
		return out
	}
	fqdn, _, _ := strings.Cut(o.Metadata.Name, "/")
	for _, ev := range evs {
		if ev.Metadata.Owner != owner {
			continue
		}
		if k.Name == resources.KindDNSRecord {
			if es, ok := ev.Status.(*resources.EventStatus); !ok || !strings.Contains(strings.ToLower(es.Message), fqdn) {
				continue
			}
		}
		out = append(out, ev)
		if len(out) == 10 {
			break
		}
	}
	return out
}

func indent(s, pre string) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	for i, l := range lines {
		lines[i] = pre + l
	}
	return strings.Join(lines, "\n")
}

func renderResource(w io.Writer, k resources.Kind, d ResourceDescribeOutput) {
	o := d.Object
	pairs := []string{"Name", o.Metadata.Name, "Kind", k.Name}
	if o.Metadata.Owner != "" {
		pairs = append(pairs, "Owner", o.Metadata.Owner)
	}
	if o.Metadata.Created != nil {
		pairs = append(pairs, "Created", agoTime(*o.Metadata.Created))
	}
	kv(w, pairs...)
	if o.Spec != nil {
		if b, err := resources.ObjectYAML(resources.Object{Spec: o.Spec}); err == nil {
			// Render only the spec subtree.
			s := string(b)
			if i := strings.Index(s, "spec:\n"); i >= 0 {
				fmt.Fprintf(w, "\nSpec:\n%s\n", indent(strings.TrimPrefix(s[i:], "spec:\n"), ""))
			}
		}
	}
	switch st := o.Status.(type) {
	case nil:
		if k.Name == resources.KindController || k.Name == resources.KindDNSRecord {
			fmt.Fprintln(w, "\nStatus: unknown (daemon not reachable; start it with `sudo systemctl start hearthctl`)")
		}
	case *resources.ControllerStatus:
		fmt.Fprintln(w, "\nStatus:")
		kv(w, "  Phase", st.Phase, "  Last success", ago(st.LastSuccessTime), "  Next reconcile", ago(st.NextReconcileTime),
			"  Failures", fmt.Sprint(st.ConsecutiveFailures), "  Last error", dash(st.LastError))
		fmt.Fprintln(w, "\nConditions:")
		rows := [][]string{}
		for _, c := range st.Conditions {
			rows = append(rows, []string{c.Type, c.Status, dash(c.Reason), agoTime(c.LastTransitionTime), dash(c.Message)})
		}
		table(w, []string{"TYPE", "STATUS", "REASON", "SINCE", "MESSAGE"}, rows)
	default:
		if b, err := resources.ObjectYAML(resources.Object{Status: st}); err == nil {
			s := string(b)
			if i := strings.Index(s, "status:\n"); i >= 0 {
				fmt.Fprintf(w, "\nStatus:\n%s\n", strings.TrimPrefix(s[i:], "status:\n"))
			}
		}
	}
	if k.Name == resources.KindSecret {
		fmt.Fprintln(w, "\nValues are never shown. Set or rotate with `hearthctl auth cloudflare`.")
	}
	if k.Name != resources.KindEvent && k.Name != resources.KindSecret {
		fmt.Fprintln(w, "\nEvents:")
		if len(d.Events) == 0 {
			fmt.Fprintln(w, "  <none>")
			return
		}
		ek, _ := resources.NewStore(resources.StoreOptions{}).Kind(resources.KindEvent)
		resourceTable(w, ek, d.Events, false)
	}
}
