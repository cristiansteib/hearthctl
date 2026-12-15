package cli

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"sort"
	"strings"

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"

	"github.com/cristiansteib/hearthctl/internal/api"
	"github.com/cristiansteib/hearthctl/internal/config"
	"github.com/cristiansteib/hearthctl/internal/runtime"
)

// defaultConfigTemplate is written by `config init`.
const defaultConfigTemplate = `# hearthctl configuration. Edit by hand (the daemon reloads it automatically)
# or with the CLI: hearthctl enable|disable, create, patch, apply ...
apiVersion: hearthctl/v1

daemon:
  # debug | info | warn | error
  logLevel: info
  # Force every controller into dry-run (observe and report only).
  # dryRun: false

controllers:
  # ddns keeps Cloudflare DNS records pointed at this host's public IP.
  # Setup: hearthctl auth cloudflare
  #        hearthctl create rec home.example.com   # zone discovered
  #        hearthctl check ddns                    # dry run, changes nothing
  #        hearthctl enable ddns
  ddns:
    enabled: false
    spec:
      interval: 5m
      ipv4: true
      ipv6: false
      records: []

  # selfupdate checks GitHub once a day (one conditional request) for a newer
  # signed release. With auto: true it asks the root update helper
  # (hearthctl-update.path) to install it; set auto: false to only be notified.
  selfupdate:
    enabled: true
    spec:
      interval: 24h
      auto: true

  # node watches this host: memory, disk, temperature, under-voltage, a
  # read-only filesystem, a pending reboot, the clock. It runs inside the
  # daemon (no extra process) and emits a Warning event when a condition turns
  # True: hearthctl get node; hearthctl describe node <host>.
  node:
    enabled: true
    spec:
      interval: 1m
      # filesystems: [/, /var/lib/hearthctl]   # default: every real filesystem
      thresholds:
        memoryAvailablePercent: 10
        diskUsedPercent: 90
        temperatureCelsius: 80

  # notifier sends events (node warnings, failed backups, reboots) to the
  # receivers below. It wakes only when an event happens and holds no memory
  # in between. Setup: hearthctl auth telegram   # verifies, lists your chat id
  #                    hearthctl create receiver --help
  notifier:
    enabled: false
    spec:
      receivers: []
      # - name: me
      #   telegram: {chatID: "<chat id>"}   # token: secret telegram-bot-token
      #   match: {kinds: [Warning], reasons: [Rebooted]}

  # bot answers Telegram commands (/status, /node, /ip, /events, /reconcile
  # ddns, /check ddns) from the users listed, and ignores everyone else. A bot
  # has one reader of its messages, so give each node its own bot (and put
  # them in one group to talk to the whole fleet). Runs inside the daemon.
  bot:
    enabled: false
    spec:
      allowedUsers: []   # your Telegram user id (hearthctl auth telegram lists it)
      # botTokenSecretRef: telegram-bot-token
      # reconcile: true  # allow /reconcile

  # backup makes encrypted (age), compressed snapshots on a schedule and keeps
  # a restic-like retention. Destinations: a local path, S3-compatible storage
  # or Google Drive (hearthctl auth gdrive). Restore with:
  #   age -d -i key.txt <snapshot>.tar.gz.age | tar -xz
  backup:
    enabled: false
    spec:
      backups: []
      # - name: etc
      #   paths: [/etc/hearthctl]
      #   schedule: {at: "03:30"}
      #   destination: {local: {path: /var/backups/hearthctl}}
      #   encryption: {recipients: ["age1..."]}   # age-keygen -y key.txt
      #   retention: {keepDaily: 7, keepWeekly: 4, keepMonthly: 6}
`

// writeDefaultConfig atomically writes the commented default config to p
// (via config.WriteValidated: mode 0660, an existing file keeps its mode and group). It
// refuses to overwrite an existing file unless force is set.
func writeDefaultConfig(p string, force bool) error {
	if _, err := os.Stat(p); err == nil && !force {
		return newErr(api.CodeInvalidArgument, "pass --force to overwrite, or use `hearthctl config show`", "config already exists at %s", p)
	}
	if err := config.WriteValidated(p, []byte(defaultConfigTemplate)); err != nil {
		if errors.Is(err, fs.ErrPermission) {
			return err
		}
		return newErr(api.CodeInternal, "", "write default config: %v", err)
	}
	return nil
}

func (e *cliEnv) loadConfig() (*config.Config, error) {
	cfg, err := config.Load(e.paths().Config)
	if err != nil {
		if errors.Is(err, fs.ErrPermission) {
			return nil, err
		}
		return nil, newErr(api.CodeInvalidArgument, "fix the file or recreate it with `hearthctl config init --force`", "cannot load config %s: %v", e.paths().Config, err)
	}
	return cfg, nil
}

// errUnchanged aborts an updateConfig edit that turned out to be a no-op, so
// nothing (not even defaults seeded into a missing section) is written.
var errUnchanged = errors.New("config unchanged")

// updateConfig edits the config file in place on its yaml node tree, so the
// comments `config init` wrote survive. fn mutates the document; afterwards
// the structure and every enabled controller spec are validated, and only then
// is the file written atomically (see config.Update). It reports whether the
// file was written.
func (e *cliEnv) updateConfig(fn func(d *config.Doc) error) (bool, error) {
	changed, err := config.UpdateChanged(e.paths().Config, func(d *config.Doc) error {
		if err := fn(d); err != nil {
			return err
		}
		cfg, err := d.Config()
		if err != nil {
			return newErr(api.CodeInvalidArgument, "run `hearthctl config show` and fix the file", "%v", err)
		}
		return e.validateConfig(cfg)
	})
	switch {
	case errors.Is(err, errUnchanged):
		return false, nil
	case err == nil:
		return changed, nil
	}
	var ae *api.Error
	if errors.As(err, &ae) || errors.Is(err, fs.ErrPermission) {
		return false, err
	}
	return false, newErr(api.CodeInvalidArgument, "fix the file or recreate it with `hearthctl config init --force`", "cannot update config %s: %v", e.paths().Config, err)
}

// validateConfig checks structure and runs Configure on every enabled controller.
func (e *cliEnv) validateConfig(cfg *config.Config) error {
	if err := cfg.Validate(); err != nil {
		return newErr(api.CodeInvalidArgument, "run `hearthctl config show` and fix the file", "%v", err)
	}
	regs := runtime.Registered()
	names := make([]string, 0, len(cfg.Controllers))
	for n := range cfg.Controllers {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, name := range names {
		reg, ok := regs[name]
		if !ok {
			return newErr(api.CodeInvalidArgument, "available controllers: "+strings.Join(registeredNames(), ", "), "unknown controller %q in config", name)
		}
		cc := cfg.Controller(name)
		if !cc.Enabled {
			continue
		}
		ctl := reg.Factory(runtime.Deps{
			Log:     slog.New(slog.NewTextHandler(io.Discard, nil)),
			Status:  runtime.NewMemoryStatus(name, reg.Description),
			Secrets: e.store(),
		})
		if err := ctl.Configure(func(v any) error { return config.DecodeSpec(cc, v) }); err != nil {
			return newErr(api.CodeInvalidArgument, "fix the spec (`hearthctl config show`); see `hearthctl get controller <name> -o yaml`", "controller %s: invalid spec: %v", name, err)
		}
	}
	return nil
}

func registeredNames() []string {
	var out []string
	for n := range runtime.Registered() {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// ---- JSON shapes ----

type ConfigPathOutput struct {
	Config  string `json:"config"`
	Exists  bool   `json:"exists"`
	Secrets string `json:"secrets"`
	State   string `json:"state"`
	Socket  string `json:"socket"`
}

type ConfigControllerView struct {
	Enabled bool `json:"enabled"`
	DryRun  bool `json:"dryRun"`
	Spec    any  `json:"spec,omitempty"`
}

type ConfigShowOutput struct {
	Path        string                          `json:"path"`
	Exists      bool                            `json:"exists"`
	APIVersion  string                          `json:"apiVersion"`
	LogLevel    string                          `json:"logLevel,omitempty"`
	DryRun      bool                            `json:"dryRun"`
	Controllers map[string]ConfigControllerView `json:"controllers"`
}

type ConfigValidateOutput struct {
	Path        string   `json:"path"`
	Exists      bool     `json:"exists"`
	Valid       bool     `json:"valid"`
	Controllers []string `json:"enabledControllers"`
}

type ConfigInitOutput struct {
	Path    string `json:"path"`
	Created bool   `json:"created"`
}

func newConfigCmd(e *cliEnv) *cobra.Command {
	g := group("config", "Inspect and initialise the config file")

	exists := func() bool { _, err := os.Stat(e.paths().Config); return err == nil }

	path := &cobra.Command{
		Use: "path", Short: "Print the resolved config, secrets, state and socket paths", Args: cobra.NoArgs,
		RunE: e.runE(func(cmd *cobra.Command, args []string) error {
			p := e.paths()
			out := ConfigPathOutput{Config: p.Config, Exists: exists(), Secrets: p.Secrets, State: p.State, Socket: p.Socket}
			return e.p().emit(out, func(w io.Writer) { fmt.Fprintln(w, p.Config) })
		}),
	}

	show := &cobra.Command{
		Use: "show", Short: "Show the effective configuration", Args: cobra.NoArgs,
		RunE: e.runE(func(cmd *cobra.Command, args []string) error {
			cfg, err := e.loadConfig()
			if err != nil {
				return err
			}
			out := ConfigShowOutput{
				Path: e.paths().Config, Exists: exists(), APIVersion: cfg.APIVersion,
				LogLevel: cfg.Daemon.LogLevel, DryRun: cfg.Daemon.DryRun,
				Controllers: map[string]ConfigControllerView{},
			}
			for name, cc := range cfg.Controllers {
				v := ConfigControllerView{Enabled: cc.Enabled, DryRun: cc.DryRun}
				if cc.Spec.Kind != 0 {
					var spec any
					if err := cc.Spec.Decode(&spec); err == nil {
						v.Spec = spec
					}
				}
				out.Controllers[name] = v
			}
			return e.p().emit(out, func(w io.Writer) {
				if raw, err := os.ReadFile(out.Path); err == nil {
					fmt.Fprintf(w, "# %s\n%s", out.Path, raw)
					return
				}
				b, _ := yaml.Marshal(cfg)
				fmt.Fprintf(w, "# %s does not exist; showing defaults (create it with `hearthctl config init`)\n%s", out.Path, b)
			})
		}),
	}

	validate := &cobra.Command{
		Use: "validate", Short: "Validate the config file and every enabled controller spec", Args: cobra.NoArgs,
		RunE: e.runE(func(cmd *cobra.Command, args []string) error {
			cfg, err := e.loadConfig()
			if err != nil {
				return err
			}
			if err := e.validateConfig(cfg); err != nil {
				return err
			}
			out := ConfigValidateOutput{Path: e.paths().Config, Exists: exists(), Valid: true, Controllers: []string{}}
			for name, cc := range cfg.Controllers {
				if cc.Enabled {
					out.Controllers = append(out.Controllers, name)
				}
			}
			sort.Strings(out.Controllers)
			return e.p().emit(out, func(w io.Writer) { fmt.Fprintf(w, "%s: valid\n", out.Path) })
		}),
	}

	var force bool
	initCmd := &cobra.Command{
		Use: "init", Short: "Write a commented default config file", Args: cobra.NoArgs,
		RunE: e.runE(func(cmd *cobra.Command, args []string) error {
			p := e.paths().Config
			if err := writeDefaultConfig(p, force); err != nil {
				return err
			}
			return e.p().emit(ConfigInitOutput{Path: p, Created: true}, func(w io.Writer) { fmt.Fprintf(w, "wrote %s\n", p) })
		}),
	}
	initCmd.Flags().BoolVar(&force, "force", false, "overwrite an existing config file")

	g.AddCommand(
		annotate(path, "no", false, "ConfigPathOutput"),
		annotate(show, "no", false, "ConfigShowOutput"),
		annotate(validate, "no", false, "ConfigValidateOutput"),
		annotate(initCmd, "no", true, "ConfigInitOutput"),
	)
	return g
}
