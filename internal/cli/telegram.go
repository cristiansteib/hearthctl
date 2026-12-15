package cli

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/cristiansteib/hearthctl/internal/api"
	"github.com/cristiansteib/hearthctl/internal/controllers/bot"
	"github.com/cristiansteib/hearthctl/internal/controllers/notifier"
	"github.com/cristiansteib/hearthctl/internal/resources"
	"github.com/cristiansteib/hearthctl/internal/telegram"
)

// TelegramSetupOutput is `telegram setup --json`.
type TelegramSetupOutput struct {
	Bot       string `json:"bot"`
	Owner     int64  `json:"owner"` // the Telegram user who paired: the allowed user
	ChatID    int64  `json:"chatID"`
	ChatType  string `json:"chatType"`
	ChatTitle string `json:"chatTitle,omitempty"`
	TopicID   int64  `json:"topicID,omitempty"`
	Receiver  string `json:"receiver"` // the notifier Receiver now posting there
}

// SetupReceiver is the Receiver `telegram setup` manages.
const SetupReceiver = "telegram"

var tokenRe = regexp.MustCompile(`\b\d{3,}:[A-Za-z0-9_-]{8,}`)

func newTelegramCmd(e *cliEnv) *cobra.Command {
	g := group("telegram", "Talk to this node over Telegram (its own bot, paired with you)")
	g.AddCommand(newTelegramSetupCmd(e))
	return g
}

func newTelegramSetupCmd(e *cliEnv) *cobra.Command {
	var fromStdin bool
	var wait time.Duration
	cmd := &cobra.Command{
		Use:   "setup",
		Short: "Connect this node to Telegram: store its bot token, then pair with /pair <code>",
		Long: `One command to connect this node to Telegram.

1. Create a bot for this node with @BotFather (/newbot).
2. Run this, and paste the token (or pipe BotFather's whole message):
     hearthctl telegram setup
     hearthctl telegram setup --token-stdin < botfather.txt
   Without a token it keeps the one already stored.
3. Send the /pair <code> it prints to the bot, where this node should live:
   - in a private chat with the bot, or
   - in a group topic (add the bot to the group as an admin first, with
     no permissions): one topic per node, and General for the whole fleet.

Whoever sends the code becomes the only user the bot answers, and the chat
becomes the bot's place: it posts this node's alerts there (Receiver
"telegram") and answers /status, /node, /ip there. The bot leaves any other
group it is added to. The code works once, for --wait; after 5 wrong codes it
stops working.`,
		Args: cobra.NoArgs,
		RunE: e.runE(func(cmd *cobra.Command, args []string) error {
			if wait < time.Minute || wait > time.Hour {
				return newErr(api.CodeInvalidArgument, "use --wait between 1m and 1h", "--wait %s out of range", wait)
			}
			ctx, cancel := context.WithTimeout(cmd.Context(), wait+2*time.Minute)
			defer cancel()
			return e.telegramSetup(ctx, fromStdin, wait)
		}),
	}
	cmd.Flags().BoolVar(&fromStdin, "token-stdin", false, "read the token (or BotFather's whole message) from stdin")
	cmd.Flags().DurationVar(&wait, "wait", 10*time.Minute, "how long the pairing code works")
	return annotate(cmd, "yes", true, "TelegramSetupOutput")
}

func (e *cliEnv) telegramSetup(ctx context.Context, fromStdin bool, wait time.Duration) error {
	// 1. The token: from stdin or a prompt; nothing keeps the stored one.
	var raw string
	if fromStdin || !e.isTTY() || e.interactive() {
		var err error
		raw, err = e.readSecretInput(fromStdin, "Bot token from @BotFather (input hidden; Enter keeps the stored one): ",
			"pipe the token: ... | hearthctl telegram setup --token-stdin")
		if err != nil {
			return err
		}
	}
	tok := tokenRe.FindString(raw)
	if raw != "" && tok == "" {
		return newErr(api.CodeInvalidArgument, "the token looks like 123456789:AA...", "no bot token found in the input")
	}
	if tok != "" {
		b, err := (telegram.Client{Token: tok}).GetMe(ctx)
		if err != nil {
			return newErr(api.CodePermissionDenied, "check the token with @BotFather (/token)", "telegram rejected the token: %v", err)
		}
		creds, err := e.credentials(ctx)
		if err != nil {
			return err
		}
		if err := creds.put(bot.DefaultTokenSecret, []byte(tok)); err != nil {
			return err
		}
		fmt.Fprintf(e.err, "token for @%s verified and stored (encrypted)\n", b.Username)
		host, _ := os.Hostname()
		desc := fmt.Sprintf("I am hearthctl on %s. I answer /status, /node, /ip, /events, /reconcile and /check, only for my owner, and post this node's alerts.", host)
		if err := (telegram.Client{Token: tok}).SetProfile(ctx, desc, "hearthctl on "+host+": /status, /node, /ip", bot.Menu(), telegram.Icon); err != nil {
			fmt.Fprintf(e.err, "note: the bot's profile was not set (%v); it works without it\n", err)
		}
	}

	// 2. A one-time code; only its hash goes in the config.
	n, err := rand.Int(rand.Reader, big.NewInt(1_000_000))
	if err != nil {
		return err
	}
	code := fmt.Sprintf("%06d", n.Int64())
	sum := sha256.Sum256([]byte(code))
	hash := hex.EncodeToString(sum[:])
	pairing, _ := json.Marshal(map[string]any{"spec": map[string]any{"enabled": true, "settings": map[string]any{
		"botTokenSecretRef": nil,
		"pairing":           bot.Pairing{CodeHash: hash, Expires: time.Now().Add(wait).UTC().Truncate(time.Second)},
	}}})
	if _, err := e.patch(ctx, "controller", bot.Name, string(pairing), false); err != nil {
		return err
	}

	// 3. Wait for the bot to listen, show the code, wait for /pair.
	cl, err := e.reachableDaemon(ctx)
	if err != nil {
		return err
	}
	var d bot.Details
	fetch := func() error {
		s, err := cl.GetController(ctx, bot.Name)
		if err != nil {
			return err
		}
		d = bot.Details{}
		if len(s.Details) > 0 {
			_ = json.Unmarshal(s.Details, &d)
		}
		return nil
	}
	sleep := func() error {
		select {
		case <-ctx.Done():
			return newErr(api.CodeTimeout, "run hearthctl telegram setup again", "timed out")
		case <-time.After(2 * time.Second):
			return nil
		}
	}
	for start := time.Now(); ; {
		if err := fetch(); err != nil {
			return err
		}
		if d.State == bot.StateListening && d.Bot != "" {
			break
		}
		if d.State == bot.StateNoToken || d.State == bot.StateBadToken || time.Since(start) > 90*time.Second {
			return newErr(api.CodeNotReady, "store a working token: hearthctl telegram setup (and paste it)",
				"the bot is not listening (%s)", dash(d.State))
		}
		if err := sleep(); err != nil {
			return err
		}
	}
	name := strings.TrimPrefix(d.Bot, "@")
	fmt.Fprintf(e.err, `
Pair this node with you in Telegram (the code works once, for %s):

  In a group with topics (one per node; General talks to the whole fleet):
    https://t.me/%s?startgroup=%s&admin=manage_topics+change_info
    pick the group and confirm: the bot joins as an admin that may only manage
    topics and the group photo, creates the topic %q, and posts there.

  In a private chat:
    https://t.me/%s?start=%s

  Or send  /pair %s  to %s in the chat or topic where it should live.

Waiting...
`, wait, name, code, hostname(), name, code, code, d.Bot)
	for d.Paired == nil || d.Paired.CodeHash != hash {
		if err := sleep(); err != nil {
			return newErr(api.CodeTimeout, "run hearthctl telegram setup again", "no /pair with the code within %s", wait)
		}
		if err := fetch(); err != nil {
			return err
		}
	}
	p := *d.Paired

	// 4. Write it down, in one config update: the owner, the group or topic,
	//    the Receiver for alerts; the pairing is closed.
	if err := e.applyPairing(ctx, p); err != nil {
		return err
	}
	out := TelegramSetupOutput{Bot: d.Bot, Owner: p.User, ChatID: p.ChatID, ChatType: p.ChatType,
		ChatTitle: p.ChatTitle, TopicID: p.TopicID, Receiver: SetupReceiver}
	return e.p().emit(out, func(w io.Writer) {
		where := "your private chat"
		if p.ChatType != "private" {
			where = fmt.Sprintf("%q", dash(p.ChatTitle))
			if p.TopicID != 0 {
				where += fmt.Sprintf(" (topic %d)", p.TopicID)
			}
		}
		fmt.Fprintf(w, "paired: %s answers only you (user %d) and posts this node's alerts in %s\n", d.Bot, p.User, where)
	})
}

// applyPairing writes the pairing result in one atomic config update.
func (e *cliEnv) applyPairing(ctx context.Context, p bot.Paired) error {
	st := e.resourceStore()
	ctl, err := st.Get(ctx, "Controller", bot.Name)
	if err != nil {
		return resErr(err, "controllers")
	}
	var cur struct {
		Settings bot.Spec `yaml:"settings"`
	}
	if ctl.Spec != nil {
		_ = ctl.Spec.Decode(&cur)
	}
	users := cur.Settings.AllowedUsers
	if !slices.Contains(users, p.User) {
		users = append(users, p.User)
	}
	settings := map[string]any{"allowedUsers": users, "pairing": nil}
	if p.ChatType != "private" {
		settings["group"] = bot.Group{ChatID: p.ChatID, TopicID: p.TopicID}
	}
	patch, _ := json.Marshal(map[string]any{"spec": map[string]any{"settings": settings}})
	botObj, err := patchObject(ctl, string(patch))
	if err != nil {
		return err
	}
	nt, err := st.Get(ctx, "Controller", notifier.Name)
	if err != nil {
		return resErr(err, "controllers")
	}
	if nt, err = patchObject(nt, `{"spec":{"enabled":true}}`); err != nil {
		return err
	}
	tg := map[string]any{"chatID": fmt.Sprint(p.ChatID)}
	if p.TopicID != 0 {
		tg["topicID"] = p.TopicID
	}
	rec, _ := json.Marshal(map[string]any{"apiVersion": "hearthctl/v1", "kind": "Receiver",
		"metadata": map[string]any{"name": SetupReceiver}, "spec": map[string]any{"telegram": tg}})
	objs, err := resources.DecodeObjects(strings.NewReader(string(rec)))
	if err != nil {
		return err
	}
	if _, err := st.Apply(ctx, append([]resources.Object{botObj, nt}, objs...), false); err != nil {
		return resErr(err, "")
	}
	return nil
}

func hostname() string {
	h, _ := os.Hostname()
	return h
}
