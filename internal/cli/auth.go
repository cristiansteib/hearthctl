package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/cristiansteib/hearthctl/internal/api"
	"github.com/cristiansteib/hearthctl/internal/controllers/backup"
	"github.com/cristiansteib/hearthctl/internal/controllers/notifier"
	"github.com/cristiansteib/hearthctl/internal/providers/cloudflare"
	"github.com/cristiansteib/hearthctl/internal/secrets"
)

const providerCloudflare = "cloudflare"

// AuthCloudflareOutput is the JSON shape of `auth cloudflare`. The token is never included.
type AuthCloudflareOutput struct {
	Provider string   `json:"provider"`
	Stored   bool     `json:"stored"`
	Verified bool     `json:"verified"`
	Method   string   `json:"method"` // stdin | prompt | cf-cli
	TokenID  string   `json:"tokenId,omitempty"`
	Zones    []string `json:"zones"`
	Secret   string   `json:"secret"` // secret name (not value)
	Via      string   `json:"via"`    // daemon | file
}

// AuthProviderStatus describes one provider's credential state.
type AuthProviderStatus struct {
	Provider    string   `json:"provider"`
	Stored      bool     `json:"stored"`
	Source      string   `json:"source,omitempty"` // file (an encrypted <name>.enc)
	Path        string   `json:"path,omitempty"`
	Verified    bool     `json:"verified"`
	VerifyError string   `json:"verifyError,omitempty"`
	Zones       []string `json:"zones"`
	Via         string   `json:"via,omitempty"` // daemon | file
}

// AuthStatusOutput is the JSON shape of `auth status`.
type AuthStatusOutput struct {
	Providers []AuthProviderStatus `json:"providers"`
}

// AuthRemoveOutput is the JSON shape of `auth remove`.
type AuthRemoveOutput struct {
	Provider string `json:"provider"`
	Removed  bool   `json:"removed"`
	Via      string `json:"via"` // daemon | file
}

func tokenName() string {
	h, err := os.Hostname()
	if err != nil || h == "" {
		h = "host"
	}
	return "hearthctl-" + h
}

func cfClient(token string) *cloudflare.Client {
	var opts []cloudflare.Option
	if cloudflareBaseURL != "" {
		opts = append(opts, cloudflare.WithBaseURL(cloudflareBaseURL))
	}
	return cloudflare.NewClient(token, opts...)
}

// cfError maps Cloudflare client errors to stable CLI errors.
func cfError(err error) error {
	var apiErr *cloudflare.APIError
	if errors.As(err, &apiErr) {
		switch {
		case apiErr.IsAuth():
			return newErr(api.CodeInvalidArgument,
				"create a token with Zone:Read + DNS:Edit: "+cloudflare.TokenTemplateURL(tokenName()),
				"Cloudflare rejected the token: %s", apiErr.Message)
		case apiErr.Retryable():
			return newErr(api.CodeUnavailable, "retry in a minute", "Cloudflare API error: %v", apiErr.Message)
		}
		return newErr(api.CodeInternal, "", "Cloudflare API error: %v", apiErr.Message)
	}
	var ne net.Error
	if errors.As(err, &ne) {
		return newErr(api.CodeUnavailable, "check network connectivity to api.cloudflare.com", "cannot reach Cloudflare: %v", err)
	}
	return err
}

// verifyCloudflare checks the token is active and returns the accessible zone names.
func verifyCloudflare(ctx context.Context, token string) (id string, zones []string, err error) {
	c := cfClient(token)
	ts, err := c.VerifyToken(ctx)
	if err != nil {
		return "", nil, cfError(err)
	}
	if ts.Status != "active" {
		return "", nil, newErr(api.CodeInvalidArgument, "create a new token: "+cloudflare.TokenTemplateURL(tokenName()), "token is not active (status %q)", ts.Status)
	}
	zs, err := c.ListZones(ctx)
	if err != nil {
		return "", nil, cfError(err)
	}
	zones = make([]string, 0, len(zs))
	for _, z := range zs {
		zones = append(zones, z.Name)
	}
	sort.Strings(zones)
	return ts.ID, zones, nil
}

func newAuthCmd(e *cliEnv) *cobra.Command {
	g := group("auth", "Manage provider credentials (stored in the secrets directory)")

	var tokenStdin, viaCF bool
	var zones []string
	cf := &cobra.Command{
		Use: "cloudflare", Short: "Store a Cloudflare API token (verified before it is saved)", Args: cobra.NoArgs,
		RunE: e.runE(func(cmd *cobra.Command, args []string) error {
			ctx, cancel := context.WithTimeout(cmd.Context(), 60*time.Second)
			defer cancel()
			if tokenStdin && viaCF {
				return newErr(api.CodeInvalidArgument, "choose one of --token-stdin or --via-cf-cli", "--token-stdin and --via-cf-cli are mutually exclusive")
			}
			if len(zones) > 0 && !viaCF {
				return newErr(api.CodeInvalidArgument, "add --via-cf-cli, or drop --zone", "--zone is only used with --via-cf-cli")
			}

			var token, method string
			switch {
			case viaCF:
				method = "cf-cli"
				if len(zones) == 0 {
					return newErr(api.CodeInvalidArgument, "pass --zone example.com (repeatable)", "--via-cf-cli needs at least one --zone")
				}
				loggedIn, err := cloudflare.CFCLIAvailable(ctx)
				if err != nil {
					return newErr(api.CodeNotFound,
						fmt.Sprintf("on a machine with cf: `cf user tokens create --name %s ...`, then pipe the token: `... | hearthctl auth cloudflare --token-stdin`", tokenName()),
						"the cf CLI is not available: %v", err)
				}
				if !loggedIn {
					return newErr(api.CodeInvalidArgument, "run `cf auth login`, then retry", "the cf CLI is not logged in")
				}
				t, err := cloudflare.CreateTokenViaCFCLI(ctx, tokenName(), zones)
				if err != nil {
					return newErr(api.CodeInternal, "check `cf auth whoami` and that your cf login may create API tokens", "creating a token via cf failed: %v", err)
				}
				token = t
			case tokenStdin:
				method = "stdin"
				b, err := io.ReadAll(io.LimitReader(e.in, 4096))
				if err != nil {
					return err
				}
				token = string(b)
			case e.interactive():
				method = "prompt"
				f := e.in.(*os.File)
				fmt.Fprintf(e.err, "Create a scoped token (Zone:Read + DNS:Edit) here:\n  %s\n\nPaste the token (input hidden): ", cloudflare.TokenTemplateURL(tokenName()))
				b, err := term.ReadPassword(int(f.Fd()))
				fmt.Fprintln(e.err)
				if err != nil {
					return err
				}
				token = string(b)
			default:
				return newErr(api.CodeInvalidArgument,
					"pipe the token with --token-stdin, or use --via-cf-cli --zone <zone>; template: "+cloudflare.TokenTemplateURL(tokenName()),
					"no token provided and prompting is disabled (non-interactive, --json or --yes)")
			}

			token = strings.TrimSpace(token)
			if token == "" || strings.ContainsAny(token, " \t\r\n") {
				return newErr(api.CodeInvalidArgument, "provide a single-line API token", "token is empty or malformed")
			}
			id, zs, err := verifyCloudflare(ctx, token)
			if err != nil {
				return err
			}
			if len(zs) == 0 {
				return newErr(api.CodeInvalidArgument, "the token needs Zone:Read on at least one zone: "+cloudflare.TokenTemplateURL(tokenName()), "token is valid but can access no zones")
			}
			creds, err := e.credentials(ctx)
			if err != nil {
				return err
			}
			if err := creds.put(secrets.CloudflareToken, []byte(token)); err != nil {
				return err
			}
			out := AuthCloudflareOutput{Provider: providerCloudflare, Stored: true, Verified: true, Method: method, TokenID: id, Zones: zs, Secret: secrets.CloudflareToken, Via: creds.via}
			return e.p().emit(out, func(w io.Writer) {
				fmt.Fprintf(w, "cloudflare token verified and stored (%s)\naccessible zones: %s\n", secrets.CloudflareToken, strings.Join(zs, ", "))
			})
		}),
	}
	cf.Flags().BoolVar(&tokenStdin, "token-stdin", false, "read the API token from stdin (automation/agent path)")
	cf.Flags().BoolVar(&viaCF, "via-cf-cli", false, "create a scoped token with the cf CLI (needs --zone)")
	cf.Flags().StringArrayVar(&zones, "zone", nil, "zone to scope the token to with --via-cf-cli (repeatable)")

	var offline bool
	status := &cobra.Command{
		Use: "status", Short: "Show stored credentials and whether they verify (never prints tokens)", Args: cobra.NoArgs,
		RunE: e.runE(func(cmd *cobra.Command, args []string) error {
			st := AuthProviderStatus{Provider: providerCloudflare, Zones: []string{}}
			creds, err := e.statusBackend(cmd.Context())
			if err != nil {
				return err
			}
			st.Via = creds.via
			info, err := creds.stat(secrets.CloudflareToken)
			switch {
			case errors.Is(err, secrets.ErrNotFound):
			case err != nil:
				return err
			default:
				st.Stored, st.Source, st.Path = true, info.Source, info.Path
				if !offline {
					// The daemon never returns token values, so verification
					// needs a token this user can read (root, or dev mode).
					tok, err := e.store().Get(secrets.CloudflareToken)
					switch {
					case errors.Is(err, fs.ErrPermission):
						st.VerifyError = "not verified: the token is readable only by the daemon (use `hearthctl check ddns` to test it end to end)"
					case err != nil:
						return err
					default:
						ctx, cancel := context.WithTimeout(cmd.Context(), 20*time.Second)
						defer cancel()
						if _, zs, err := verifyCloudflare(ctx, strings.TrimSpace(string(tok))); err != nil {
							var ae *api.Error
							if errors.As(err, &ae) {
								st.VerifyError = ae.Message
							} else {
								st.VerifyError = err.Error()
							}
						} else {
							st.Verified, st.Zones = true, zs
						}
					}
				}
			}
			out := AuthStatusOutput{Providers: []AuthProviderStatus{st}}
			return e.p().emit(out, func(w io.Writer) {
				rows := [][]string{{st.Provider, yesNo(st.Stored), dash(st.Source), yesNo(st.Verified), dash(strings.Join(st.Zones, ","))}}
				table(w, []string{"PROVIDER", "STORED", "SOURCE", "VERIFIED", "ZONES"}, rows)
				if st.VerifyError != "" {
					fmt.Fprintf(w, "verify error: %s\n", st.VerifyError)
				}
				if !st.Stored {
					fmt.Fprintln(w, "hint: run `hearthctl auth cloudflare`")
				}
			})
		}),
	}
	status.Flags().BoolVar(&offline, "offline", false, "do not call the Cloudflare API (report stored state only)")

	remove := &cobra.Command{
		Use: "remove <provider|secret/name>", Short: "Delete a stored credential (cloudflare, telegram, gdrive, or secret/<name>)", Args: cobra.ExactArgs(1),
		RunE: e.runE(func(cmd *cobra.Command, args []string) error {
			name, ok := credentialName(args[0])
			if !ok {
				return newErr(api.CodeNotFound, "use cloudflare, telegram, gdrive or secret/<name> (see `hearthctl get secrets`)", "unknown provider %q", args[0])
			}
			creds, err := e.credentials(cmd.Context())
			if err != nil {
				return err
			}
			removed := true
			if err := creds.del(name); err != nil {
				if !errors.Is(err, secrets.ErrNotFound) {
					return err
				}
				removed = false
			}
			return e.p().emit(AuthRemoveOutput{Provider: args[0], Removed: removed, Via: creds.via}, func(w io.Writer) {
				switch {
				case !removed:
					fmt.Fprintf(w, "no %s secret was stored\n", name)
				case args[0] == providerCloudflare:
					fmt.Fprintln(w, "cloudflare token removed (revoke it in the Cloudflare dashboard too)")
				default:
					fmt.Fprintf(w, "secret %s removed (revoke it at the provider too)\n", name)
				}
			})
		}),
	}

	export := &cobra.Command{
		Use:   "export <provider|secret/name>",
		Short: "Write a stored credential to stdout, to pipe it to another node (root; never to a terminal)",
		Long: "Copies a credential from this node to another without showing it, e.g. the fleet's shared bot:\n\n" +
			"  ssh node-a sudo hearthctl auth export telegram | ssh node-b hearthctl telegram join --token-stdin <code>",
		Args: cobra.ExactArgs(1),
		RunE: e.runE(func(cmd *cobra.Command, args []string) error {
			name, ok := credentialName(args[0])
			if !ok {
				return newErr(api.CodeNotFound, "use cloudflare, telegram, gdrive or secret/<name> (see `hearthctl get secrets`)", "unknown provider %q", args[0])
			}
			if geteuid() != 0 {
				return newErr(api.CodePermissionDenied, "sudo hearthctl auth export "+args[0], "exporting a credential needs root (it reads the data key)")
			}
			if f, ok := e.out.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
				return newErr(api.CodeInvalidArgument, "pipe it: sudo hearthctl auth export "+args[0]+" | ssh <node> hearthctl ... --token-stdin",
					"refusing to print a credential to a terminal")
			}
			v, err := e.encryptedStore().Get(name)
			if errors.Is(err, secrets.ErrNotFound) {
				return newErr(api.CodeNotFound, "", "no %s secret is stored", name)
			}
			if err != nil {
				return err
			}
			defer clear(v)
			_, err = e.out.Write(v)
			return err
		}),
	}

	g.AddCommand(
		annotate(export, "no", false, ""),
		annotate(cf, "optional", true, "AuthCloudflareOutput"),
		annotate(status, "optional", false, "AuthStatusOutput"),
		annotate(remove, "optional", true, "AuthRemoveOutput"),
		newAuthTelegramCmd(e),
		newAuthGDriveCmd(e),
		newAuthSecretCmd(e),
		newRotateKeyCmd(e),
	)
	return g
}

// credentialName maps a provider (cloudflare, telegram, gdrive) or
// secret/<name> to the stored secret's name.
func credentialName(arg string) (string, bool) {
	if s, ok := strings.CutPrefix(arg, "secret/"); ok && s != "" {
		return s, true
	}
	name, ok := map[string]string{
		providerCloudflare: secrets.CloudflareToken,
		"telegram":         notifier.DefaultTelegramSecret,
		"gdrive":           backup.DefaultGDriveSecret,
	}[arg]
	return name, ok
}
