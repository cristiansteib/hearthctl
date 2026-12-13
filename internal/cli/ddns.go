package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"

	"github.com/cristiansteib/hearthctl/internal/api"
	"github.com/cristiansteib/hearthctl/internal/config"
	"github.com/cristiansteib/hearthctl/internal/controllers/ddns"
	"github.com/cristiansteib/hearthctl/internal/runtime"
)

// DDNSRecord is one managed record as stored in the ddns spec.
type DDNSRecord struct {
	Zone    string `json:"zone" yaml:"zone"`
	Name    string `json:"name" yaml:"name"`
	Type    string `json:"type,omitempty" yaml:"type,omitempty"`
	Proxied bool   `json:"proxied" yaml:"proxied"`
	TTL     int    `json:"ttl,omitempty" yaml:"ttl,omitempty"`
	Create  bool   `json:"create" yaml:"create"`
}

// DDNSSpecOutput is the JSON shape of `ddns add-record|remove-record|set`.
type DDNSSpecOutput struct {
	Enabled        bool         `json:"enabled"` // controller enabled in config
	Interval       string       `json:"interval"`
	IPv4           bool         `json:"ipv4"`
	IPv6           bool         `json:"ipv6"`
	Quorum         int          `json:"quorum,omitempty"`
	Records        []DDNSRecord `json:"records"`
	Changed        bool         `json:"changed"`
	ConfigPath     string       `json:"configPath"`
	DaemonReloaded bool         `json:"daemonReloaded"`
}

// DDNSCheckOutput is the JSON shape of `ddns check`.
type DDNSCheckOutput struct {
	OK     bool                     `json:"ok"`
	DryRun bool                     `json:"dryRun"`
	Via    string                   `json:"via"` // daemon | in-process
	Error  string                   `json:"error,omitempty"`
	Status runtime.ControllerStatus `json:"status"`
}

// specView mirrors the parts of the ddns spec the CLI edits, using the key
// names of the documented config format.
type specView struct {
	Interval string `yaml:"interval"`
	IPv4     bool   `yaml:"ipv4"`
	IPv6     bool   `yaml:"ipv6"`
	Sources  struct {
		Quorum int `yaml:"quorum"`
	} `yaml:"sources"`
	Records []DDNSRecord `yaml:"records"`
}

// ---- yaml.Node helpers ----

func scalar(tag, v string) *yaml.Node { return &yaml.Node{Kind: yaml.ScalarNode, Tag: tag, Value: v} }

// ddnsSpecNode returns the mutable mapping node of the ddns spec in d,
// seeding it with DefaultSpec when the config has none.
func ddnsSpecNode(d *config.Doc) (*yaml.Node, error) {
	m, err := d.SeedSpec(ddns.Name, ddns.DefaultSpec())
	if err != nil {
		return nil, newErr(api.CodeInvalidArgument, "fix controllers.ddns.spec in the config file", "ddns spec is not a mapping: %v", err)
	}
	return m, nil
}

func recordsNode(m *yaml.Node) *yaml.Node {
	r := config.MapGet(m, "records")
	if r == nil || r.Kind != yaml.SequenceNode {
		r = &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
		config.MapSet(m, "records", r)
	}
	r.Style = 0
	return r
}

func normFQDN(s string) string { return strings.ToLower(strings.TrimSuffix(strings.TrimSpace(s), ".")) }

func normType(s string) (string, error) {
	t := strings.ToUpper(strings.TrimSpace(s))
	if t != "" && t != "A" && t != "AAAA" {
		return "", newErr(api.CodeInvalidArgument, "use --type A or --type AAAA", "unsupported record type %q", s)
	}
	return t, nil
}

func viewOf(m *yaml.Node, enabled bool) (DDNSSpecOutput, error) {
	var v specView
	if err := m.Decode(&v); err != nil {
		return DDNSSpecOutput{}, newErr(api.CodeInvalidArgument, "fix controllers.ddns.spec in the config file", "cannot read ddns spec: %v", err)
	}
	if v.Records == nil {
		v.Records = []DDNSRecord{}
	}
	return DDNSSpecOutput{
		Enabled: enabled, Interval: v.Interval, IPv4: v.IPv4, IPv6: v.IPv6,
		Quorum: v.Sources.Quorum, Records: v.Records,
	}, nil
}

// validateDDNS runs the controller's own validation. A spec without records is
// accepted here (records are added incrementally; enabling re-validates fully).
func validateDDNS(cc config.ControllerConfig, nrecords int) error {
	if nrecords == 0 {
		return nil
	}
	s := ddns.DefaultSpec()
	if err := config.DecodeSpec(cc, &s); err != nil {
		return newErr(api.CodeInvalidArgument, "", "invalid ddns spec: %v", err)
	}
	if err := s.Validate(); err != nil {
		return newErr(api.CodeInvalidArgument, "see `hearthctl ddns add-record --help`", "invalid ddns spec: %v", err)
	}
	return nil
}

// editDDNS edits the ddns spec mapping in place (comments in the config file
// are preserved), validates, saves and asks the daemon to reload.
// mutate reports whether it changed anything; a no-op writes nothing.
func (e *cliEnv) editDDNS(ctx context.Context, mutate func(m *yaml.Node) (changed bool, err error)) error {
	var out DDNSSpecOutput
	changed, err := e.updateConfig(func(d *config.Doc) error {
		m, err := ddnsSpecNode(d)
		if err != nil {
			return err
		}
		ch, err := mutate(m)
		if err != nil {
			return err
		}
		cfg, err := d.Config()
		if err != nil {
			return err
		}
		cc := cfg.Controller(ddns.Name)
		if out, err = viewOf(m, cc.Enabled); err != nil {
			return err
		}
		if err := validateDDNS(cc, len(out.Records)); err != nil {
			return err
		}
		if !ch {
			return errUnchanged
		}
		return nil
	})
	if err != nil {
		return err
	}
	if changed {
		out.DaemonReloaded = e.reloadDaemon(ctx)
	}
	out.Changed, out.ConfigPath = changed, e.paths().Config
	return e.p().emit(out, func(w io.Writer) {
		if changed {
			fmt.Fprintf(w, "saved %s\n", out.ConfigPath)
		} else {
			fmt.Fprintln(w, "no change")
		}
		kv(w, "Interval", out.Interval, "IPv4", yesNo(out.IPv4), "IPv6", yesNo(out.IPv6))
		rows := make([][]string, 0, len(out.Records))
		for _, r := range out.Records {
			rows = append(rows, []string{r.Name, dash(r.Type), r.Zone, yesNo(r.Proxied), yesNo(r.Create)})
		}
		fmt.Fprintln(w)
		table(w, []string{"NAME", "TYPE", "ZONE", "PROXIED", "CREATE"}, rows)
		if !out.Enabled {
			fmt.Fprintln(w, "\nddns is not enabled: run `hearthctl controller enable ddns`")
		}
	})
}

// zoneFor decides the zone of a record added without --zone: the zone of the
// already-managed record with the same name and type, else Cloudflare zone
// discovery.
func (e *cliEnv) zoneFor(ctx context.Context, name, typ string) (string, error) {
	if cfg, err := config.Load(e.paths().Config); err == nil {
		s := ddns.DefaultSpec()
		if config.DecodeSpec(cfg.Controller(ddns.Name), &s) == nil {
			for _, r := range s.Records {
				if normFQDN(r.Name) == name && strings.ToUpper(r.Type) == typ && strings.TrimSpace(r.Zone) != "" {
					return strings.ToLower(strings.TrimSpace(r.Zone)), nil
				}
			}
		}
	}
	return e.resolveZone(ctx, name)
}

func newDDNSCmd(e *cliEnv) *cobra.Command {
	g := group("ddns", "Manage the ddns controller (Cloudflare DNS records pointed at this host)")

	var zone, typ string
	var create, proxied bool
	var ttl int
	add := &cobra.Command{
		Use: "add-record <fqdn>", Short: "Manage a DNS record (add it, or update its settings if already managed)", Args: cobra.ExactArgs(1),
		RunE: e.runE(func(cmd *cobra.Command, args []string) error {
			name := normFQDN(args[0])
			if name == "" || !strings.Contains(name, ".") {
				return newErr(api.CodeInvalidArgument, "pass a fully qualified name, e.g. home.example.com", "invalid record name %q", args[0])
			}
			t, err := normType(typ)
			if err != nil {
				return err
			}
			if ttl < 0 {
				return newErr(api.CodeInvalidArgument, "use 0 to keep the existing TTL", "--ttl must be >= 0")
			}
			zoneName := strings.ToLower(strings.TrimSpace(zone))
			if zoneName == "" {
				var err error
				if zoneName, err = e.zoneFor(cmd.Context(), name, t); err != nil {
					return err
				}
			}
			return e.editDDNS(cmd.Context(), func(m *yaml.Node) (bool, error) {
				seq := recordsNode(m)
				rec := DDNSRecord{Zone: zoneName, Name: name, Type: t}
				idx := -1
				for i, n := range seq.Content {
					var ex DDNSRecord
					if err := n.Decode(&ex); err != nil {
						return false, newErr(api.CodeInvalidArgument, "fix controllers.ddns.spec.records", "cannot read existing record: %v", err)
					}
					if normFQDN(ex.Name) == name && strings.ToUpper(ex.Type) == t {
						idx, rec = i, ex
						rec.Zone = zoneName
						break
					}
				}
				if cmd.Flags().Changed("create") {
					rec.Create = create
				}
				if cmd.Flags().Changed("proxied") {
					rec.Proxied = proxied
				}
				if cmd.Flags().Changed("ttl") {
					rec.TTL = ttl
				}
				var nn yaml.Node
				if err := nn.Encode(rec); err != nil {
					return false, err
				}
				if idx >= 0 {
					var old DDNSRecord
					_ = seq.Content[idx].Decode(&old)
					if old == rec {
						return false, nil
					}
					on := seq.Content[idx]
					nn.HeadComment, nn.LineComment, nn.FootComment = on.HeadComment, on.LineComment, on.FootComment
					seq.Content[idx] = &nn
					return true, nil
				}
				seq.Content = append(seq.Content, &nn)
				return true, nil
			})
		}),
	}
	add.Flags().StringVar(&zone, "zone", "", "Cloudflare zone name, e.g. example.com (default: the longest zone from your Cloudflare account that contains the name)")
	add.Flags().StringVar(&typ, "type", "", "record type A or AAAA (default: A when ipv4, AAAA when ipv6)")
	add.Flags().BoolVar(&create, "create", false, "create the record in Cloudflare when it is missing (default: never)")
	add.Flags().BoolVar(&proxied, "proxied", false, "proxy through Cloudflare (only applied when creating)")
	add.Flags().IntVar(&ttl, "ttl", 0, "TTL in seconds (0 = keep existing / auto on create)")

	var rtype string
	remove := &cobra.Command{
		Use: "remove-record <fqdn>", Short: "Stop managing a record (never deletes it in Cloudflare)", Args: cobra.ExactArgs(1),
		RunE: e.runE(func(cmd *cobra.Command, args []string) error {
			name := normFQDN(args[0])
			t, err := normType(rtype)
			if err != nil {
				return err
			}
			return e.editDDNS(cmd.Context(), func(m *yaml.Node) (bool, error) {
				seq := recordsNode(m)
				kept := seq.Content[:0:0]
				removed := 0
				for _, n := range seq.Content {
					var ex DDNSRecord
					if err := n.Decode(&ex); err != nil {
						return false, newErr(api.CodeInvalidArgument, "fix controllers.ddns.spec.records", "cannot read existing record: %v", err)
					}
					if normFQDN(ex.Name) == name && (t == "" || strings.ToUpper(ex.Type) == t) {
						removed++
						continue
					}
					kept = append(kept, n)
				}
				if removed == 0 {
					return false, newErr(api.CodeNotFound, "list managed records with `hearthctl ddns set --help` or `hearthctl config show`", "record %q is not managed", name)
				}
				seq.Content = kept
				return true, nil
			})
		}),
	}
	remove.Flags().StringVar(&rtype, "type", "", "only remove this type (A or AAAA); default removes all types for the name")

	var interval time.Duration
	var ipv4, ipv6 bool
	var quorum int
	set := &cobra.Command{
		Use: "set", Short: "Change ddns settings (only the flags you pass are changed)", Args: cobra.NoArgs,
		RunE: e.runE(func(cmd *cobra.Command, args []string) error {
			f := cmd.Flags()
			if !f.Changed("interval") && !f.Changed("ipv4") && !f.Changed("ipv6") && !f.Changed("quorum") {
				return newErr(api.CodeInvalidArgument, "pass at least one of --interval, --ipv4, --ipv6, --quorum", "nothing to change")
			}
			if f.Changed("interval") && interval < time.Minute {
				return newErr(api.CodeInvalidArgument, "use e.g. --interval 5m (minimum 1m)", "--interval must be >= 1m")
			}
			if f.Changed("quorum") && quorum < 1 {
				return newErr(api.CodeInvalidArgument, "use e.g. --quorum 2", "--quorum must be >= 1")
			}
			return e.editDDNS(cmd.Context(), func(m *yaml.Node) (bool, error) {
				before, _ := viewOf(m, false)
				if f.Changed("interval") {
					config.MapSet(m, "interval", scalar("!!str", shortDuration(interval)))
				}
				if f.Changed("ipv4") {
					config.MapSet(m, "ipv4", scalar("!!bool", fmt.Sprint(ipv4)))
				}
				if f.Changed("ipv6") {
					config.MapSet(m, "ipv6", scalar("!!bool", fmt.Sprint(ipv6)))
				}
				if f.Changed("quorum") {
					src := config.MapGet(m, "sources")
					if src == nil || src.Kind != yaml.MappingNode {
						src = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
						config.MapSet(m, "sources", src)
					}
					config.MapSet(src, "quorum", scalar("!!int", fmt.Sprint(quorum)))
				}
				after, _ := viewOf(m, false)
				return fmt.Sprint(before) != fmt.Sprint(after) || f.Changed("interval"), nil
			})
		}),
	}
	set.Flags().DurationVar(&interval, "interval", 5*time.Minute, "periodic resync interval (min 1m)")
	set.Flags().BoolVar(&ipv4, "ipv4", true, "manage IPv4 (A) records")
	set.Flags().BoolVar(&ipv6, "ipv6", false, "manage IPv6 (AAAA) records")
	set.Flags().IntVar(&quorum, "quorum", 2, "minimum number of IP sources that must agree")

	check := &cobra.Command{
		Use: "check", Short: "One-shot dry-run reconcile (in the daemon when reachable, else in-process; never mutates Cloudflare)", Args: cobra.NoArgs,
		RunE: e.runE(func(cmd *cobra.Command, args []string) error {
			return e.ddnsCheck(cmd.Context())
		}),
	}

	g.AddCommand(
		annotate(add, "optional", true, "DDNSSpecOutput"),
		annotate(remove, "optional", true, "DDNSSpecOutput"),
		annotate(set, "optional", true, "DDNSSpecOutput"),
		annotate(check, "optional", false, "DDNSCheckOutput"),
	)
	return g
}

func (e *cliEnv) ddnsCheck(ctx context.Context) error {
	var (
		st   runtime.ControllerStatus
		rerr error
		via  string
	)
	cl, err := e.reachableDaemon(ctx)
	if err != nil {
		return err
	}
	if cl != nil {
		// Runs inside the daemon (which can read the credentials) on a
		// throwaway instance; the live controller is untouched.
		via = viaDaemon
		cctx, cancel := context.WithTimeout(ctx, 90*time.Second)
		defer cancel()
		if st, err = cl.CheckController(cctx, ddns.Name); err != nil {
			return err
		}
		if st.LastError != "" {
			rerr = errors.New(st.LastError)
		}
	} else {
		via = viaInProcess
		if st, rerr, err = e.ddnsCheckInProcess(ctx); err != nil {
			return err
		}
	}

	out := DDNSCheckOutput{OK: rerr == nil, DryRun: true, Via: via, Status: st}
	code := ExitNotReady
	if rerr != nil {
		out.Error = rerr.Error()
		if errors.Is(rerr, context.DeadlineExceeded) {
			code = ExitTimeout
		}
	} else if st.Phase == runtime.PhaseFailed || st.Phase == runtime.PhaseDegraded {
		out.OK = false
	}
	if err := e.p().emit(out, func(w io.Writer) {
		fmt.Fprintf(w, "ddns dry-run check: %s\n", map[bool]string{true: "OK", false: "FAILED"}[out.OK])
		if out.Error != "" {
			fmt.Fprintf(w, "error: %s\n", out.Error)
		}
		fmt.Fprintln(w)
		kv(w, "Phase", string(st.Phase), "Last error", dash(st.LastError))
		rows := [][]string{}
		for _, c := range st.Conditions {
			rows = append(rows, []string{c.Type, string(c.Status), dash(c.Reason), dash(c.Message)})
		}
		fmt.Fprintln(w)
		table(w, []string{"CONDITION", "STATUS", "REASON", "MESSAGE"}, rows)
		if len(st.Details) > 0 {
			fmt.Fprintf(w, "\nDetails:\n%s\n", string(st.Details))
		}
	}); err != nil {
		return err
	}
	if !out.OK {
		return &exitError{code: code}
	}
	return nil
}

// ddnsCheckInProcess builds the ddns controller in this process (dry-run) and
// runs one reconcile. It needs read access to the credentials, so it is the
// fallback for root / dev mode when no daemon is reachable.
func (e *cliEnv) ddnsCheckInProcess(ctx context.Context) (runtime.ControllerStatus, error, error) {
	cfg, err := e.loadConfig()
	if err != nil {
		return runtime.ControllerStatus{}, nil, err
	}
	cc := cfg.Controller(ddns.Name)
	reg, ok := runtime.Registered()[ddns.Name]
	if !ok {
		return runtime.ControllerStatus{}, nil, newErr(api.CodeInternal, "", "ddns controller is not compiled into this binary")
	}
	level, err := parseLogLevel(e.logLevel)
	if err != nil {
		return runtime.ControllerStatus{}, nil, err
	}
	log := slog.New(slog.NewTextHandler(e.err, &slog.HandlerOptions{Level: level}))
	stateDir, err := os.MkdirTemp("", "hearthctl-check-*")
	if err != nil {
		return runtime.ControllerStatus{}, nil, err
	}
	defer os.RemoveAll(stateDir)

	status := runtime.NewMemoryStatus(ddns.Name, reg.Description)
	ctl := ddns.New(runtime.Deps{Log: log.With("controller", ddns.Name), Status: status, Secrets: e.store(), StateDir: stateDir, DryRun: true})
	if err := ctl.Configure(func(v any) error { return config.DecodeSpec(cc, v) }); err != nil {
		return runtime.ControllerStatus{}, nil, newErr(api.CodeInvalidArgument, "add records with `hearthctl ddns add-record <fqdn> --zone <zone>`", "invalid ddns spec: %v", err)
	}
	rctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	_, rerr := ctl.Reconcile(rctx, runtime.Request{Key: runtime.DefaultKey, Reason: "check"})

	st := status.Snapshot()
	st.DryRun, st.Enabled = true, cc.Enabled
	return st, rerr, nil
}

// shortDuration renders 10m0s as "10m" and 1h0m0s as "1h" for tidier config files.
func shortDuration(d time.Duration) string {
	s := d.String()
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return s
}
