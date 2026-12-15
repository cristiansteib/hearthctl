package cli

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html"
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
	g := group("telegram", "Talk to the fleet over Telegram: one bot, one leader node, the others members")
	g.AddCommand(newTelegramSetupCmd(e), newTelegramJoinCmd(e), newTelegramJoinCodeCmd(e))
	return g
}

func newTelegramSetupCmd(e *cliEnv) *cobra.Command {
	var fromStdin bool
	var wait time.Duration
	var node string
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
			return e.telegramSetup(ctx, fromStdin, wait, node)
		}),
	}
	cmd.Flags().StringVar(&node, "node", "", "this node's name in the fleet: status@<node> and its topic (default: the host name)")
	cmd.Flags().BoolVar(&fromStdin, "token-stdin", false, "read the token (or BotFather's whole message) from stdin")
	cmd.Flags().DurationVar(&wait, "wait", 10*time.Minute, "how long the pairing code works")
	return annotate(cmd, "yes", true, "TelegramSetupOutput")
}

func (e *cliEnv) telegramSetup(ctx context.Context, fromStdin bool, wait time.Duration, node string) error {
	if node == "" {
		node = strings.ToLower(hostname())
	}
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
		desc := "I am hearthctl, for a fleet of home servers. I answer only my owner: status@<node>, status@all, c:reboot@<node>, /help; and I post each node's alerts in its topic."
		if err := (telegram.Client{Token: tok}).SetProfile(ctx, desc, "hearthctl: your servers in one chat (status@<node>, /help)", bot.Menu(), telegram.Icon); err != nil {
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
		"botTokenSecretRef": nil, "node": node, "role": bot.RoleLeader,
		"pairing": bot.Pairing{CodeHash: hash, Expires: time.Now().Add(wait).UTC().Truncate(time.Second)},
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
`, wait, name, code, node, name, code, code, d.Bot)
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
		if p.ChatType != "private" {
			fmt.Fprintf(w, "\nThis node leads the fleet. Add another node with the same bot (its token never shows):\n"+
				"  ssh <this node> sudo hearthctl auth export telegram | ssh <node> hearthctl telegram join --token-stdin %s\n",
				joinCode(p.ChatID, []int64{p.User}))
		}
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
	if nt, err = patchObject(nt, notifierPatch(botObj)); err != nil {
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

// A join code carries what a member needs besides the token: the group and
// the people it answers. It is not a secret (the token is).
const joinPrefix = "hj1."

type joinInfo struct {
	Chat  int64   `json:"c"`
	Users []int64 `json:"u"`
}

func joinCode(chat int64, users []int64) string {
	b, _ := json.Marshal(joinInfo{chat, users})
	return joinPrefix + base64.RawURLEncoding.EncodeToString(b)
}

func parseJoinCode(s string) (joinInfo, error) {
	var j joinInfo
	raw, ok := strings.CutPrefix(strings.TrimSpace(s), joinPrefix)
	b, err := base64.RawURLEncoding.DecodeString(raw)
	if !ok || err != nil || json.Unmarshal(b, &j) != nil || j.Chat >= 0 || len(j.Users) == 0 || slices.ContainsFunc(j.Users, func(u int64) bool { return u <= 0 }) {
		return joinInfo{}, newErr(api.CodeInvalidArgument, "copy it from `hearthctl telegram join-code` on the leader", "not a join code: %q", s)
	}
	return j, nil
}

// TelegramJoinOutput is `hearthctl telegram join`'s result.
type TelegramJoinOutput struct {
	Bot      string `json:"bot"`
	Node     string `json:"node"`
	ChatID   int64  `json:"chatID"`
	TopicID  int64  `json:"topicID,omitempty"`
	Receiver string `json:"receiver"`
}

func newTelegramJoinCmd(e *cliEnv) *cobra.Command {
	var fromStdin bool
	var node string
	var topic int64
	cmd := &cobra.Command{
		Use:   "join <join-code>",
		Short: "Make this node a member of the fleet bot: it answers the commands the leader passes on",
		Long: `Joins this node to a fleet whose leader ran ` + "`hearthctl telegram setup`" + `: same bot, same
group. The leader reads the bot's messages; this node answers what is for it
(status@<node>, c:reboot@<node>, commands in its topic, roll calls) and posts
its alerts in its own topic.

Copy the token from the leader without showing it:

  ssh <leader> sudo hearthctl auth export telegram | hearthctl telegram join --token-stdin <join-code>

The join code comes from ` + "`hearthctl telegram join-code`" + ` on the leader. The bot creates
this node's topic (it needs the "manage topics" admin right), or pass --topic
to use one that exists.`,
		Args: cobra.ExactArgs(1),
		RunE: e.runE(func(cmd *cobra.Command, args []string) error {
			j, err := parseJoinCode(args[0])
			if err != nil {
				return err
			}
			if node == "" {
				node = strings.ToLower(hostname())
			}
			ctx, cancel := context.WithTimeout(cmd.Context(), 2*time.Minute)
			defer cancel()
			return e.telegramJoin(ctx, j, fromStdin, node, topic)
		}),
	}
	cmd.Flags().BoolVar(&fromStdin, "token-stdin", false, "read the fleet bot's token from stdin")
	cmd.Flags().StringVar(&node, "node", "", "this node's name in the fleet (default: the host name)")
	cmd.Flags().Int64Var(&topic, "topic", 0, "use this existing topic instead of creating one")
	return annotate(cmd, "yes", true, "TelegramJoinOutput")
}

func (e *cliEnv) telegramJoin(ctx context.Context, j joinInfo, fromStdin bool, node string, topic int64) error {
	raw, err := e.readSecretInput(fromStdin, "The fleet bot's token (input hidden): ",
		"pipe it: ssh <leader> sudo hearthctl auth export telegram | hearthctl telegram join --token-stdin <code>")
	if err != nil {
		return err
	}
	tok := tokenRe.FindString(raw)
	if tok == "" {
		return newErr(api.CodeInvalidArgument, "the token looks like 123456789:AA...", "no bot token found in the input")
	}
	tc := telegram.Client{Token: tok}
	me, err := tc.GetMe(ctx)
	if err != nil {
		return newErr(api.CodePermissionDenied, "check the token", "telegram rejected the token: %v", err)
	}
	r, err := tc.MyRights(ctx, j.Chat, me.ID)
	if err != nil || r.Status != "administrator" && r.Status != "creator" {
		return newErr(api.CodeNotReady, "make @"+me.Username+" an admin of the fleet group (pin, delete and manage topics)",
			"@%s is not an admin of the group (%v)", me.Username, err)
	}
	if topic == 0 {
		if !r.CanManageTopics {
			return newErr(api.CodeNotReady, "give @"+me.Username+" the \"manage topics\" right, or pass --topic <id>", "the bot may not create this node's topic")
		}
		if topic, err = tc.CreateTopic(ctx, j.Chat, node, "🖥"); err != nil {
			return newErr(api.CodeUnavailable, "pass --topic <id> to use an existing topic", "create the topic %q: %v", node, err)
		}
	}
	creds, err := e.credentials(ctx)
	if err != nil {
		return err
	}
	if err := creds.put(bot.DefaultTokenSecret, []byte(tok)); err != nil {
		return err
	}
	if err := e.applyMember(ctx, j, node, topic); err != nil {
		return err
	}
	welcome := fmt.Sprintf("🖥 <b>%s</b> joined the fleet. Try <code>status@%s</code>, or /status in this topic.", html.EscapeString(node), html.EscapeString(node))
	if err := tc.SendMessage(ctx, fmt.Sprint(j.Chat), welcome, topic, 0); err != nil {
		fmt.Fprintf(e.err, "note: the welcome message was not sent (%v)\n", err)
	}
	out := TelegramJoinOutput{Bot: "@" + me.Username, Node: node, ChatID: j.Chat, TopicID: topic, Receiver: SetupReceiver}
	return e.p().emit(out, func(w io.Writer) {
		fmt.Fprintf(w, "joined: %s answers status@%s (relayed by the leader) and posts this node's alerts in topic %d\n", out.Bot, node, topic)
	})
}

// applyMember writes the member's bot spec, the notifier and the Receiver
// in one config update.
func (e *cliEnv) applyMember(ctx context.Context, j joinInfo, node string, topic int64) error {
	st := e.resourceStore()
	ctl, err := st.Get(ctx, "Controller", bot.Name)
	if err != nil {
		return resErr(err, "controllers")
	}
	patch, _ := json.Marshal(map[string]any{"spec": map[string]any{"enabled": true, "settings": map[string]any{
		"role": bot.RoleMember, "node": node, "allowedUsers": j.Users, "pairing": nil, "botTokenSecretRef": nil,
		"group": bot.Group{ChatID: j.Chat, TopicID: topic},
	}}})
	botObj, err := patchObject(ctl, string(patch))
	if err != nil {
		return err
	}
	nt, err := st.Get(ctx, "Controller", notifier.Name)
	if err != nil {
		return resErr(err, "controllers")
	}
	if nt, err = patchObject(nt, notifierPatch(botObj)); err != nil {
		return err
	}
	rec, _ := json.Marshal(map[string]any{"apiVersion": "hearthctl/v1", "kind": "Receiver",
		"metadata": map[string]any{"name": SetupReceiver}, "spec": map[string]any{"telegram": map[string]any{"chatID": fmt.Sprint(j.Chat), "topicID": topic}}})
	objs, err := resources.DecodeObjects(strings.NewReader(string(rec)))
	if err != nil {
		return err
	}
	if _, err := st.Apply(ctx, append([]resources.Object{botObj, nt}, objs...), false); err != nil {
		return resErr(err, "")
	}
	return nil
}

func newTelegramJoinCodeCmd(e *cliEnv) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "join-code",
		Short: "Print the code other nodes join this fleet with (run on the leader)",
		Args:  cobra.NoArgs,
		RunE: e.runE(func(cmd *cobra.Command, args []string) error {
			ctl, err := e.resourceStore().Get(cmd.Context(), "Controller", bot.Name)
			if err != nil {
				return resErr(err, "controllers")
			}
			var cur struct {
				Settings bot.Spec `yaml:"settings"`
			}
			if ctl.Spec != nil {
				_ = ctl.Spec.Decode(&cur)
			}
			s := cur.Settings
			if s.Group == nil || len(s.AllowedUsers) == 0 {
				return newErr(api.CodeNotReady, "run hearthctl telegram setup and pair in the fleet group first", "this node has no fleet group")
			}
			code := joinCode(s.Group.ChatID, s.AllowedUsers)
			return e.p().emit(map[string]string{"joinCode": code}, func(w io.Writer) { fmt.Fprintln(w, code) })
		}),
	}
	return annotate(cmd, "no", false, "")
}

// notifierPatch enables the notifier and names its messages like the bot
// (spec.node), so a node's alerts and replies carry one name.
func notifierPatch(botObj resources.Object) string {
	var cur struct {
		Settings bot.Spec `yaml:"settings"`
	}
	if botObj.Spec != nil {
		_ = botObj.Spec.Decode(&cur)
	}
	settings := map[string]any{"node": nil}
	if cur.Settings.Node != "" {
		settings["node"] = cur.Settings.Node
	}
	b, _ := json.Marshal(map[string]any{"spec": map[string]any{"enabled": true, "settings": settings}})
	return string(b)
}
