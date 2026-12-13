package cli

import (
	"context"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/cristiansteib/hearthctl/internal/api"
	"github.com/cristiansteib/hearthctl/internal/config"
	"github.com/cristiansteib/hearthctl/internal/runtime"
)

// ControllerSummary is one row of `controller list`.
type ControllerSummary struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Enabled     bool   `json:"enabled"`
	DryRun      bool   `json:"dryRun"`
	// Phase is live from the daemon, or "Unknown" (enabled) / "Disabled" when the daemon is down.
	Phase     string `json:"phase"`
	Compiled  bool   `json:"compiled"` // false: present in config but not built into this binary
	LastError string `json:"lastError,omitempty"`
}

// ControllerListOutput is the JSON shape of `controller list`.
type ControllerListOutput struct {
	DaemonReachable bool                `json:"daemonReachable"`
	Controllers     []ControllerSummary `json:"controllers"`
}

// ControllerChangeOutput is the JSON shape of `controller enable|disable`.
type ControllerChangeOutput struct {
	Name           string `json:"name"`
	Enabled        bool   `json:"enabled"`
	DryRun         bool   `json:"dryRun"`
	Changed        bool   `json:"changed"`
	ConfigPath     string `json:"configPath"`
	DaemonReloaded bool   `json:"daemonReloaded"`
}

// ControllerDescribeOutput is the JSON shape of `controller describe`.
type ControllerDescribeOutput struct {
	Controller runtime.ControllerStatus `json:"controller"`
	Events     []runtime.Event          `json:"events"`
}

// ControllerReconcileOutput is the JSON shape of `controller reconcile`.
type ControllerReconcileOutput struct {
	Waited     bool                     `json:"waited"`
	Controller runtime.ControllerStatus `json:"controller"`
}

func newControllerCmd(e *cliEnv) *cobra.Command {
	g := group("controller", "List, enable, disable, describe and trigger controllers")

	list := &cobra.Command{
		Use: "list", Short: "List controllers (live phase when the daemon is running)", Args: cobra.NoArgs,
		RunE: e.runE(func(cmd *cobra.Command, args []string) error {
			cfg, err := e.loadConfig()
			if err != nil {
				return err
			}
			byName := map[string]*ControllerSummary{}
			for name, reg := range runtime.Registered() {
				byName[name] = &ControllerSummary{Name: name, Description: reg.Description, Compiled: true}
			}
			for name, cc := range cfg.Controllers {
				s := byName[name]
				if s == nil {
					s = &ControllerSummary{Name: name}
					byName[name] = s
				}
				s.Enabled, s.DryRun = cc.Enabled, cc.DryRun
			}
			for _, s := range byName {
				s.Phase = "Disabled"
				if s.Enabled {
					s.Phase = "Unknown"
				}
			}
			ctx, cancel := context.WithTimeout(cmd.Context(), 5*time.Second)
			defer cancel()
			live, lerr := e.client().ListControllers(ctx)
			out := ControllerListOutput{DaemonReachable: lerr == nil, Controllers: []ControllerSummary{}}
			for _, c := range live {
				s := byName[c.Name]
				if s == nil {
					s = &ControllerSummary{Name: c.Name, Compiled: true}
					byName[c.Name] = s
				}
				s.Description, s.Enabled, s.DryRun = c.Description, c.Enabled, c.DryRun
				s.Phase, s.LastError = string(c.Phase), c.LastError
			}
			for _, s := range byName {
				out.Controllers = append(out.Controllers, *s)
			}
			sort.Slice(out.Controllers, func(i, j int) bool { return out.Controllers[i].Name < out.Controllers[j].Name })
			return e.p().emit(out, func(w io.Writer) {
				rows := make([][]string, 0, len(out.Controllers))
				for _, s := range out.Controllers {
					rows = append(rows, []string{s.Name, yesNo(s.Enabled), s.Phase, yesNo(s.DryRun), s.Description})
				}
				table(w, []string{"NAME", "ENABLED", "PHASE", "DRY-RUN", "DESCRIPTION"}, rows)
				if !out.DaemonReachable {
					fmt.Fprintln(w, "\n(daemon not reachable: phases are not live; start it with `sudo systemctl start hearthctl`)")
				}
			})
		}),
	}

	var dry bool
	enable := &cobra.Command{
		Use: "enable <name>", Short: "Enable a controller in the config file (daemon reloads automatically)", Args: cobra.ExactArgs(1),
		RunE: e.runE(func(cmd *cobra.Command, args []string) error {
			name := args[0]
			if _, ok := runtime.Registered()[name]; !ok {
				return newErr(api.CodeNotFound, "available controllers: "+strings.Join(registeredNames(), ", "), "unknown controller %q", name)
			}
			var cc config.ControllerConfig
			changed, err := e.updateConfig(func(d *config.Doc) error {
				if err := d.SetControllerEnabled(name, true); err != nil {
					return err
				}
				if cmd.Flags().Changed("dry-run") {
					if err := d.SetControllerDryRun(name, dry); err != nil {
						return err
					}
				}
				cfg, err := d.Config()
				cc = cfg.Controller(name)
				return err
			})
			if err != nil {
				return err
			}
			return e.finishChange(cmd.Context(), name, cc.Enabled, cc.DryRun, changed)
		}),
	}
	enable.Flags().BoolVar(&dry, "dry-run", false, "run this controller in dry-run (observe and report only)")

	disable := &cobra.Command{
		Use: "disable <name>", Short: "Disable a controller in the config file", Args: cobra.ExactArgs(1),
		RunE: e.runE(func(cmd *cobra.Command, args []string) error {
			name := args[0]
			var cc config.ControllerConfig
			changed, err := e.updateConfig(func(d *config.Doc) error {
				cfg, err := d.Config()
				if err != nil {
					return err
				}
				_, inCfg := cfg.Controllers[name]
				if _, ok := runtime.Registered()[name]; !ok && !inCfg {
					return newErr(api.CodeNotFound, "available controllers: "+strings.Join(registeredNames(), ", "), "unknown controller %q", name)
				}
				cc = cfg.Controller(name)
				if !cc.Enabled {
					return errUnchanged
				}
				cc.Enabled = false
				return d.SetControllerEnabled(name, false)
			})
			if err != nil {
				return err
			}
			return e.finishChange(cmd.Context(), name, false, cc.DryRun, changed)
		}),
	}

	describe := &cobra.Command{
		Use: "describe <name>", Short: "Show a controller's status, conditions, details and recent events", Args: cobra.ExactArgs(1),
		RunE: e.runE(func(cmd *cobra.Command, args []string) error {
			cl := e.client()
			st, err := cl.GetController(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			evs, err := cl.Events(cmd.Context(), args[0], 20)
			if err != nil {
				return err
			}
			if evs == nil {
				evs = []runtime.Event{}
			}
			out := ControllerDescribeOutput{Controller: st, Events: evs}
			return e.p().emit(out, func(w io.Writer) { renderDescribe(w, out) })
		}),
	}

	var wait time.Duration
	reconcile := &cobra.Command{
		Use: "reconcile <name>", Short: "Trigger an immediate reconcile (waits for the result)", Args: cobra.ExactArgs(1),
		RunE: e.runE(func(cmd *cobra.Command, args []string) error {
			ctx, cancel := context.WithTimeout(cmd.Context(), wait+10*time.Second)
			defer cancel()
			st, err := e.client().Reconcile(ctx, args[0], api.ReconcileRequest{Wait: wait})
			if err != nil {
				return err
			}
			out := ControllerReconcileOutput{Waited: wait > 0, Controller: st}
			return e.p().emit(out, func(w io.Writer) {
				controllerTable(w, []runtime.ControllerStatus{st})
			})
		}),
	}
	reconcile.Flags().DurationVar(&wait, "wait", 30*time.Second, "wait this long for the reconcile to finish (0 = fire and forget)")

	g.AddCommand(
		annotate(list, "optional", false, "ControllerListOutput"),
		annotate(enable, "optional", true, "ControllerChangeOutput"),
		annotate(disable, "optional", true, "ControllerChangeOutput"),
		annotate(describe, "yes", false, "ControllerDescribeOutput"),
		annotate(reconcile, "yes", true, "ControllerReconcileOutput"),
	)
	return g
}

func (e *cliEnv) finishChange(ctx context.Context, name string, enabled, dry, changed bool) error {
	out := ControllerChangeOutput{
		Name: name, Enabled: enabled, DryRun: dry, Changed: changed,
		ConfigPath: e.paths().Config, DaemonReloaded: e.reloadDaemon(ctx),
	}
	return e.p().emit(out, func(w io.Writer) {
		state := "disabled"
		if enabled {
			state = "enabled"
		}
		if !changed {
			fmt.Fprintf(w, "%s already %s (no change)\n", name, state)
			return
		}
		fmt.Fprintf(w, "%s %s in %s\n", name, state, out.ConfigPath)
		if !out.DaemonReloaded {
			fmt.Fprintln(w, "daemon not reachable; it will pick the change up when it starts")
		}
	})
}

func renderDescribe(w io.Writer, o ControllerDescribeOutput) {
	c := o.Controller
	kv(w,
		"Name", c.Name,
		"Description", c.Description,
		"Enabled", yesNo(c.Enabled),
		"Phase", string(c.Phase),
		"Dry-run", yesNo(c.DryRun),
		"Last reconcile", ago(c.LastReconcileTime),
		"Last success", ago(c.LastSuccessTime),
		"Next reconcile", ago(c.NextReconcileTime),
		"Failures", fmt.Sprint(c.ConsecutiveFailures),
		"Last error", dash(c.LastError),
	)
	fmt.Fprintln(w, "\nConditions:")
	rows := [][]string{}
	for _, cd := range c.Conditions {
		rows = append(rows, []string{cd.Type, string(cd.Status), dash(cd.Reason), agoTime(cd.LastTransitionTime), dash(cd.Message)})
	}
	table(w, []string{"TYPE", "STATUS", "REASON", "SINCE", "MESSAGE"}, rows)
	if len(c.Details) > 0 {
		fmt.Fprintf(w, "\nDetails:\n%s\n", string(c.Details))
	}
	fmt.Fprintln(w, "\nRecent events:")
	eventTable(w, o.Events)
}
