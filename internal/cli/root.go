// Package cli implements the hearthctl command line: a cobra tree with strict
// --json output, stable error codes/exit codes and a machine-readable schema.
package cli

import (
	"context"
	"errors"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/cristiansteib/hearthctl/internal/api"
	"github.com/cristiansteib/hearthctl/internal/config"
	"github.com/cristiansteib/hearthctl/internal/secrets"
)

// Annotation keys consumed by `schema`.
const (
	annDaemon  = "hearthctl/daemon"  // "yes" | "no" | "optional"
	annMutates = "hearthctl/mutates" // "true"
	annOutput  = "hearthctl/output"  // JSON output type name
)

// cloudflareBaseURL overrides the Cloudflare API base URL (tests only).
var cloudflareBaseURL string

// cliEnv holds per-invocation state (streams and global flags).
type cliEnv struct {
	// sandboxHide: directories controller processes are isolated from (set
	// by the daemon when the host supports it).
	sandboxHide []string
	in          io.Reader
	out         io.Writer
	err         io.Writer
	version     string

	jsonOut    bool
	configFlag string
	socketFlag string
	yes        bool
	logLevel   string
}

// Execute runs the CLI with os.Args and returns the process exit code.
func Execute(version string) int {
	return run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr, version)
}

func run(args []string, in io.Reader, out, errw io.Writer, version string) int {
	e := &cliEnv{in: in, out: out, err: errw, version: version}
	root := newRoot(e)
	root.SetArgs(args)
	root.SetOut(out)
	root.SetErr(errw)
	root.SetIn(in)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	err := root.ExecuteContext(ctx)
	if err == nil {
		return ExitOK
	}
	var ae *api.Error
	var ee *exitError
	if !errors.As(err, &ae) && !errors.As(err, &ee) {
		// Not produced by one of our commands: cobra usage error (unknown
		// command/flag, wrong arg count).
		err = usageErr(err)
	}
	p := &printer{json: e.jsonOut || argsWantJSON(args), out: out, err: errw}
	return p.fail(err)
}

func argsWantJSON(args []string) bool {
	for _, a := range args {
		if a == "--" {
			return false
		}
		if a == "--json" || a == "--json=true" {
			return true
		}
	}
	return false
}

func (e *cliEnv) p() *printer { return &printer{json: e.jsonOut, out: e.out, err: e.err} }

func (e *cliEnv) paths() config.Paths {
	p := config.ResolvePaths(e.configFlag)
	if e.socketFlag != "" {
		p.Socket = e.socketFlag
	}
	return p
}

func (e *cliEnv) client() api.Client { return api.NewClient(e.paths().Socket) }

// store is the encrypted secrets store at the configured path, with the data
// key found by keyLoader.
func (e *cliEnv) store() secrets.Store { return e.encryptedStore() }

func (e *cliEnv) encryptedStore() *secrets.EncryptedStore {
	return secrets.NewEncryptedStore(e.paths().Secrets, e.keyLoader())
}

// devPaths reports a development setup (HEARTHCTL_CONFIG or --config point
// away from /etc/hearthctl): the data key then lives next to the config and
// is created on first use.
func (e *cliEnv) devPaths() bool { return e.paths().Config != config.DefaultConfigPath }

// keyLoader finds the data key: $CREDENTIALS_DIRECTORY (the daemon under
// systemd), else the sealed credential (root only: systemd-creds decrypt),
// else the fallback key file, all below the config directory. Outside
// development, root accepts key files owned by root or the service user only.
func (e *cliEnv) keyLoader() *secrets.KeyLoader {
	dev := e.devPaths()
	l := &secrets.KeyLoader{
		Files:          secrets.KeyFilesIn(filepath.Dir(e.paths().Config)),
		CredentialsDir: os.Getenv("CREDENTIALS_DIRECTORY"),
		CreatePlain:    dev,
	}
	if geteuid() == 0 {
		l.Unseal = func(sealed []byte) ([]byte, error) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			return unsealDataKey(ctx, pipeCommand, sealed)
		}
		if !dev {
			l.TrustedUIDs = []int{0}
			if uid, _, ok := serviceIDs(); ok {
				l.TrustedUIDs = append(l.TrustedUIDs, uid)
			}
		}
	}
	return l
}

func (e *cliEnv) isTTY() bool {
	f, ok := e.in.(*os.File)
	return ok && term.IsTerminal(int(f.Fd()))
}

// interactive: prompts are only allowed on a TTY without --json/--yes.
func (e *cliEnv) interactive() bool { return !e.jsonOut && !e.yes && e.isTTY() }

// reloadDaemon asks a running daemon to re-read config; unavailable is ignored.
func (e *cliEnv) reloadDaemon(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	_, err := e.client().Reload(ctx)
	return err == nil
}

// run wraps a RunE body so every returned error is normalized.
func (e *cliEnv) runE(f func(cmd *cobra.Command, args []string) error) func(*cobra.Command, []string) error {
	return func(cmd *cobra.Command, args []string) error { return normalize(f(cmd, args)) }
}

func annotate(cmd *cobra.Command, daemon string, mutates bool, output string) *cobra.Command {
	if cmd.Annotations == nil {
		cmd.Annotations = map[string]string{}
	}
	cmd.Annotations[annDaemon] = daemon
	if mutates {
		cmd.Annotations[annMutates] = "true"
	}
	if output != "" {
		cmd.Annotations[annOutput] = output
	}
	return cmd
}

// group builds a command that only holds subcommands.
func group(use, short string) *cobra.Command {
	cmd := &cobra.Command{Use: use, Short: short}
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		if len(args) > 0 {
			return usageErr(errors.New("unknown command " + `"` + strings.Join(args, " ") + `" for "` + cmd.CommandPath() + `"`))
		}
		return cmd.Help()
	}
	return annotate(cmd, "no", false, "")
}

func newRoot(e *cliEnv) *cobra.Command {
	root := &cobra.Command{
		Use:           "hearthctl",
		Short:         "Keep a bare-metal host in its desired state (controller-manager style daemon + CLI)",
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.CompletionOptions.DisableDefaultCmd = true
	root.SetFlagErrorFunc(func(_ *cobra.Command, err error) error { return usageErr(err) })

	pf := root.PersistentFlags()
	pf.BoolVar(&e.jsonOut, "json", false, "emit exactly one JSON document on stdout (errors as {\"error\":{code,message,hint}})")
	pf.StringVar(&e.configFlag, "config", "", "config file path (default $HEARTHCTL_CONFIG or "+config.DefaultConfigPath+")")
	pf.StringVar(&e.socketFlag, "socket", "", "daemon control socket (default $HEARTHCTL_SOCKET or "+config.DefaultSocketPath+")")
	pf.BoolVar(&e.yes, "yes", false, "assume yes / never prompt")
	pf.StringVar(&e.logLevel, "log-level", "", "log level: debug|info|warn|error (default from config)")

	daemon := newDaemonCmd(e)
	daemon.Hidden = true // run by systemd
	root.AddCommand(newControllerHostCmd(e))
	root.AddCommand(
		// kubectl-style resource verbs
		newGetCmd(e), newDescribeCmd(e), newCreateCmd(e), newApplyCmd(e), newPatchCmd(e), newEditCmd(e),
		newDeleteCmd(e), newAPIResourcesCmd(e),
		newToggleCmd(e, true), newToggleCmd(e, false), newReconcileCmd(e), newCheckCmd(e), newLogsCmd(e), newNotifyCmd(e),
		// host and tooling
		newStatusCmd(e), newAuthCmd(e), newTelegramCmd(e), newConfigCmd(e), newTUICmd(e),
		newInstallCmd(e), newUninstallCmd(e), newSelfUpdateCmd(e), newRebootRequestCmd(e),
		newMCPCmd(e), newSkillCmd(e), newSchemaCmd(e, root), newVersionCmd(e), daemon,
	)
	return root
}
