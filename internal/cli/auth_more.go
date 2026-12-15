package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/cristiansteib/hearthctl/internal/api"
	"github.com/cristiansteib/hearthctl/internal/controllers/backup"
	"github.com/cristiansteib/hearthctl/internal/controllers/notifier"
	"github.com/cristiansteib/hearthctl/internal/telegram"
)

// AuthTelegramOutput is `auth telegram --json`.
type AuthTelegramOutput struct {
	Provider string                `json:"provider"`
	Stored   bool                  `json:"stored"`
	Verified bool                  `json:"verified"`
	Bot      string                `json:"bot"`    // @username
	Secret   string                `json:"secret"` // secret name (not value)
	Via      string                `json:"via"`
	Chats    []telegram.RecentChat `json:"chats"` // recent chats with the bot: their ids go in Receiver spec.telegram.chatID
}

// AuthGDriveOutput is `auth gdrive --json`.
type AuthGDriveOutput struct {
	Provider string `json:"provider"`
	Stored   bool   `json:"stored"`
	Secret   string `json:"secret"`
	Scope    string `json:"scope"`
	Via      string `json:"via"`
}

// AuthSecretOutput is `auth secret --json`.
type AuthSecretOutput struct {
	Secret string `json:"secret"`
	Stored bool   `json:"stored"`
	Via    string `json:"via"`
}

// readSecretInput reads a one-line value from stdin (fromStdin, or a pipe)
// or a hidden prompt; it never echoes it.
func (e *cliEnv) readSecretInput(fromStdin bool, prompt, hint string) (string, error) {
	switch {
	case fromStdin || (!e.isTTY() && !e.interactive()):
		b, err := io.ReadAll(io.LimitReader(e.in, 16<<10))
		if err != nil {
			return "", err
		}
		return strings.TrimSpace(string(b)), nil
	case e.interactive():
		f, ok := e.in.(*os.File)
		if !ok {
			return "", newErr(api.CodeInvalidArgument, hint, "cannot prompt")
		}
		fmt.Fprint(e.err, prompt)
		b, err := term.ReadPassword(int(f.Fd()))
		fmt.Fprintln(e.err)
		return strings.TrimSpace(string(b)), err
	}
	return "", newErr(api.CodeInvalidArgument, hint, "no value provided and prompting is disabled (non-interactive, --json or --yes)")
}

func newAuthTelegramCmd(e *cliEnv) *cobra.Command {
	var fromStdin bool
	var secret string
	cmd := &cobra.Command{
		Use:   "telegram",
		Short: "Store a Telegram bot token for the notifier (verified first) and list the bot's recent chats",
		Long: `Create a bot with @BotFather in Telegram, send your new bot any message
(so it can see your chat), then store its token:

  hearthctl auth telegram                       # hidden prompt
  ... | hearthctl auth telegram --token-stdin   # automation

The chats listed afterwards are the ids for a Receiver's spec.telegram.chatID.
The token is stored encrypted; only the notifier process can get it, and only
while a Receiver names it in botTokenSecretRef.`,
		Args: cobra.NoArgs,
		RunE: e.runE(func(cmd *cobra.Command, args []string) error {
			ctx, cancel := context.WithTimeout(cmd.Context(), 60*time.Second)
			defer cancel()
			tok, err := e.readSecretInput(fromStdin, "Bot token from @BotFather (input hidden): ",
				"pipe the token: ... | hearthctl auth telegram --token-stdin")
			if err != nil {
				return err
			}
			if tok == "" || strings.ContainsAny(tok, " \t\r\n/") || !strings.Contains(tok, ":") {
				return newErr(api.CodeInvalidArgument, "the token looks like 123456789:AA...", "token is empty or malformed")
			}
			tc := telegram.Client{Token: tok}
			bot, err := tc.GetMe(ctx)
			if err != nil {
				return newErr(api.CodePermissionDenied, "check the token with @BotFather (/token)", "telegram rejected the token: %v", err)
			}
			creds, err := e.credentials(ctx)
			if err != nil {
				return err
			}
			if err := creds.put(secret, []byte(tok)); err != nil {
				return err
			}
			chats, err := tc.RecentChats(ctx)
			if err != nil {
				chats = nil
			}
			if chats == nil {
				chats = []telegram.RecentChat{}
			}
			out := AuthTelegramOutput{Provider: "telegram", Stored: true, Verified: true, Bot: "@" + bot.Username, Secret: secret, Via: creds.via, Chats: chats}
			return e.p().emit(out, func(w io.Writer) {
				fmt.Fprintf(w, "telegram bot @%s verified; token stored as secret %s\n", bot.Username, secret)
				if len(chats) == 0 {
					fmt.Fprintf(w, "no chats yet: send @%s a message, then run this again to see your chat id\n", bot.Username)
					return
				}
				rows := make([][]string, 0, len(chats))
				for _, c := range chats {
					rows = append(rows, []string{fmt.Sprint(c.ID), c.Type, dash(c.Name + c.Title)})
				}
				table(w, []string{"CHAT ID", "TYPE", "NAME"}, rows)
				fmt.Fprintf(w, "next: hearthctl apply -f - with a Receiver (spec.telegram.chatID: \"<chat id>\"); see `hearthctl create receiver --help`\n")
			})
		}),
	}
	cmd.Flags().BoolVar(&fromStdin, "token-stdin", false, "read the bot token from stdin")
	cmd.Flags().StringVar(&secret, "secret", notifier.DefaultTelegramSecret, "name of the secret to store it as (a Receiver's botTokenSecretRef)")
	return annotate(cmd, "optional", true, "AuthTelegramOutput")
}

func newAuthGDriveCmd(e *cliEnv) *cobra.Command {
	var clientID, secret string
	var fromStdin bool
	cmd := &cobra.Command{
		Use:   "gdrive",
		Short: "Authorise Google Drive for backups (device flow; access only to files hearthctl creates)",
		Long: `Backups to Google Drive need an OAuth client of type "TVs and Limited Input
devices" (Google Cloud console > APIs & Services > Credentials; enable the
Google Drive API). Pass its id; its secret is read hidden or from stdin:

  hearthctl auth gdrive --client-id 1234.apps.googleusercontent.com

You then open the address shown and enter the code, on any device. The
scope is drive.file: hearthctl sees only the files and folders it created.
The refresh token is stored encrypted as a secret (default "gdrive"), which
only the backup process can get, and only while a Backup names it.`,
		Args: cobra.NoArgs,
		RunE: e.runE(func(cmd *cobra.Command, args []string) error {
			if clientID == "" {
				return newErr(api.CodeInvalidArgument, "pass --client-id <id>.apps.googleusercontent.com", "--client-id is required")
			}
			cs, err := e.readSecretInput(fromStdin, "OAuth client secret (input hidden): ",
				"pipe the client secret: ... | hearthctl auth gdrive --client-id ID --client-secret-stdin")
			if err != nil {
				return err
			}
			if cs == "" {
				return newErr(api.CodeInvalidArgument, "", "empty client secret")
			}
			ctx, cancel := context.WithTimeout(cmd.Context(), 15*time.Minute)
			defer cancel()
			hc := &http.Client{Timeout: 30 * time.Second}
			dc, err := backup.StartDeviceFlow(ctx, hc, clientID)
			if err != nil {
				return newErr(api.CodeInvalidArgument, "check the client id and that its type is \"TVs and Limited Input devices\"", "google: %v", err)
			}
			fmt.Fprintf(e.err, "Open %s on any device and enter the code: %s\nWaiting for approval...\n", dc.VerificationURL, dc.UserCode)
			fctx, fcancel := context.WithTimeout(ctx, time.Duration(dc.ExpiresIn)*time.Second)
			defer fcancel()
			c, err := backup.FinishDeviceFlow(fctx, hc, clientID, cs, dc)
			if err != nil {
				return newErr(api.CodePermissionDenied, "run it again and approve the request", "%v", err)
			}
			b, _ := json.Marshal(c)
			creds, err := e.credentials(ctx)
			if err != nil {
				return err
			}
			if err := creds.put(secret, b); err != nil {
				return err
			}
			clear(b)
			out := AuthGDriveOutput{Provider: "gdrive", Stored: true, Secret: secret, Scope: backup.DriveScope, Via: creds.via}
			return e.p().emit(out, func(w io.Writer) {
				fmt.Fprintf(w, "google drive authorised; credentials stored as secret %s\n", secret)
			})
		}),
	}
	cmd.Flags().StringVar(&clientID, "client-id", "", "OAuth client id (type: TVs and Limited Input devices)")
	cmd.Flags().BoolVar(&fromStdin, "client-secret-stdin", false, "read the OAuth client secret from stdin")
	cmd.Flags().StringVar(&secret, "secret", backup.DefaultGDriveSecret, "name of the secret to store it as (a Backup's credentialsSecretRef)")
	return annotate(cmd, "optional", true, "AuthGDriveOutput")
}

func newAuthSecretCmd(e *cliEnv) *cobra.Command {
	var fromStdin bool
	cmd := &cobra.Command{
		Use:   "secret <name>",
		Short: "Store any secret a spec refers to (an S3 secret key, a webhook URL), read hidden or from stdin",
		Example: `  hearthctl auth secret s3-backup                 # hidden prompt
  printf %s "$KEY" | hearthctl auth secret s3-backup --from-stdin`,
		Args: cobra.ExactArgs(1),
		RunE: e.runE(func(cmd *cobra.Command, args []string) error {
			v, err := e.readSecretInput(fromStdin, "Value for "+args[0]+" (input hidden): ",
				"pipe the value: ... | hearthctl auth secret "+args[0]+" --from-stdin")
			if err != nil {
				return err
			}
			if v == "" {
				return newErr(api.CodeInvalidArgument, "", "empty value")
			}
			creds, err := e.credentials(cmd.Context())
			if err != nil {
				return err
			}
			if err := creds.put(args[0], []byte(v)); err != nil {
				return err
			}
			return e.p().emit(AuthSecretOutput{Secret: args[0], Stored: true, Via: creds.via}, func(w io.Writer) {
				fmt.Fprintf(w, "secret %s stored (encrypted)\n", args[0])
			})
		}),
	}
	cmd.Flags().BoolVar(&fromStdin, "from-stdin", false, "read the value from stdin")
	return annotate(cmd, "optional", true, "AuthSecretOutput")
}
