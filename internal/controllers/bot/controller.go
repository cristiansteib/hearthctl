package bot

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"html"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/cristiansteib/hearthctl/internal/runtime"
	"github.com/cristiansteib/hearthctl/internal/secrets"
	"github.com/cristiansteib/hearthctl/internal/telegram"
)

func init() {
	runtime.Register(runtime.Registration{
		Name: Name, Description: Description, Factory: New,
		// One long-poll request at a time: a few KiB in the daemon, where a
		// process of its own would cost ~10 MiB, and the daemon is what it
		// reports on.
		Process: runtime.ProcessInDaemon,
		Secrets: func(decode func(any) error) ([]string, error) {
			s := DefaultSpec()
			if err := decode(&s); err != nil {
				return nil, err
			}
			return []string{s.withDefaults().BotTokenSecretRef}, nil
		},
	})
}

const (
	// pollWait is the long-poll time: one request a minute while idle.
	pollWait = 50 * time.Second
	// maxAge: older messages (sent while the node was offline, or replayed)
	// are never acted on.
	maxAge = 2 * time.Minute
	// perUserPerMinute bounds the commands handled for one user.
	perUserPerMinute = 20
	// conflictBackoff: another reader polls this bot; competing for it would
	// make both lose messages, so it backs off for long.
	conflictBackoff = 10 * time.Minute
)

// Listener states (the Ready condition's reason).
const (
	StateStarting  = "Starting"
	StateListening = "Listening"
	StateNoToken   = "NoToken"
	StateBadToken  = "TokenRejected"
	StateConflict  = "ConflictingListener"
	StateNetwork   = "Unreachable"
	StateDryRun    = "DryRun"
	StateNoDaemon  = "NoDaemon"
)

// Details is the controller's status details.
type Details struct {
	Bot         string     `json:"bot,omitempty"` // @username
	Node        string     `json:"node,omitempty"`
	Role        string     `json:"role,omitempty"`
	State       string     `json:"state"`
	Relayed     int        `json:"relayed,omitempty"` // commands the leader passed on
	Handled     int        `json:"handled"`
	Ignored     int        `json:"ignored"` // from users not allowed, or too old
	LastCommand *time.Time `json:"lastCommand,omitempty"`
	// Paired is the result of a /pair with the current code, for
	// `hearthctl telegram setup` to write into the spec.
	Paired *Paired `json:"paired,omitempty"`
}

// Paired is who sent /pair, and where.
type Paired struct {
	CodeHash  string `json:"codeHash"`
	User      int64  `json:"user"`
	UserName  string `json:"userName,omitempty"`
	ChatID    int64  `json:"chatID"`
	ChatType  string `json:"chatType"`
	ChatTitle string `json:"chatTitle,omitempty"`
	TopicID   int64  `json:"topicID,omitempty"`
}

// maxPairFailures: wrong codes before a pairing stops working (a 6-digit
// code then has a 5 in a million chance of being guessed).
const maxPairFailures = 5

// StableDetails leaves the counters out of what is persisted: answering
// commands must not rewrite status.jsonc.
func (d Details) StableDetails() any {
	return struct {
		Bot   string `json:"bot,omitempty"`
		Node  string `json:"node,omitempty"`
		Role  string `json:"role,omitempty"`
		State string `json:"state"`
	}{d.Bot, d.Node, d.Role, d.State}
}

type controller struct {
	deps runtime.Deps
	http *http.Client
	// lookupIP finds the public IP when ddns is off (a test replaces it).
	lookupIP func(context.Context) (string, string)

	mu     sync.Mutex
	spec   Spec
	d      Details
	msg    string // the Ready message for the current state
	recent map[int64][]time.Time
	// using: the node each user talks to in General (/use), on the leader.
	using   map[int64]string
	enqueue func(runtime.Request)
	// pairFailures counts wrong /pair codes per code hash.
	pairFailures map[string]int
	botID        int64
	// taken: relayed commands a member has answered (by message id).
	taken map[int64]time.Time
	// stopPoll ends the leader's current long poll (a role change takes
	// effect at once, not after up to 50s).
	stopPoll context.CancelFunc
}

// New builds the bot. No I/O happens here.
func New(deps runtime.Deps) runtime.Controller {
	if deps.Log == nil {
		deps.Log = slog.New(slog.DiscardHandler)
	}
	if deps.Status == nil {
		deps.Status = runtime.NopStatus{}
	}
	return &controller{deps: deps, lookupIP: cloudflareTrace, taken: map[int64]time.Time{},
		// Longer than the long poll.
		http: &http.Client{Timeout: pollWait + 20*time.Second},
		spec: DefaultSpec().withDefaults(), d: Details{State: StateStarting}, recent: map[int64][]time.Time{}, using: map[int64]string{}, pairFailures: map[string]int{}}
}

func (c *controller) Name() string                  { return Name }
func (c *controller) Description() string           { return Description }
func (c *controller) ResyncInterval() time.Duration { return time.Hour }
func (c *controller) Sources() []runtime.Source {
	if c.deps.DryRun || c.deps.Daemon == nil {
		return nil // a dry run never reads (and so consumes) messages
	}
	return []runtime.Source{c}
}

func (c *controller) Configure(decode func(any) error) error {
	s := DefaultSpec()
	if err := decode(&s); err != nil {
		return err
	}
	if err := s.Validate(); err != nil {
		return err
	}
	c.mu.Lock()
	old := c.spec.Role
	c.spec = s.withDefaults()
	c.d.Node, c.d.Role = c.spec.Node, c.spec.Role
	if c.spec.Role != old && c.stopPoll != nil {
		c.stopPoll()
	}
	c.mu.Unlock()
	return nil
}

func (c *controller) snapshot() Spec {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.spec
}

// Reconcile publishes the listener's state; the listening itself is the
// source's. A dry run (check) verifies the token instead.
func (c *controller) Reconcile(ctx context.Context, _ runtime.Request) (runtime.Result, error) {
	if c.deps.DryRun {
		tok, err := c.token()
		if err != nil {
			return c.publish(StateNoToken, err.Error()), err
		}
		bot, err := (telegram.Client{Token: tok}).GetMe(ctx)
		if err != nil {
			return c.publish(StateBadToken, err.Error()), err
		}
		c.mu.Lock()
		c.d.Bot = "@" + bot.Username
		c.mu.Unlock()
		return c.publish(StateDryRun, "token valid; a dry run does not read messages"), nil
	}
	if c.deps.Daemon == nil {
		return c.publish(StateNoDaemon, "runs only inside the daemon"), errors.New("bot: no daemon")
	}
	c.mu.Lock()
	state, msg := c.d.State, c.msg
	c.mu.Unlock()
	return c.publish(state, msg), nil
}

// publish reports the state; Ready only while listening.
func (c *controller) publish(state, msg string) runtime.Result {
	c.mu.Lock()
	d := c.d
	c.mu.Unlock()
	ready := runtime.Condition{Type: runtime.ConditionReady, Status: runtime.ConditionFalse, Reason: state, Message: msg}
	if state == StateListening || state == StateDryRun {
		ready.Status = runtime.ConditionTrue
	}
	c.deps.Status.SetCondition(ready)
	c.deps.Status.SetDetails(d)
	return runtime.Result{}
}

// setState records a listener state change and asks for a reconcile to
// publish it; entering a conflict or a rejected token is a Warning event.
func (c *controller) setState(state, msg string) {
	c.mu.Lock()
	changed := c.d.State != state || c.msg != msg
	prev := c.d.State
	c.d.State, c.msg = state, msg
	enqueue := c.enqueue
	c.mu.Unlock()
	if !changed {
		return
	}
	if prev != state && (state == StateConflict || state == StateBadToken) {
		c.deps.Status.Event(runtime.EventWarning, state, msg)
	}
	if enqueue != nil {
		enqueue(runtime.Request{Key: runtime.DefaultKey, Reason: "listener"})
	}
}

func (c *controller) token() (string, error) {
	c.mu.Lock()
	ref := c.spec.BotTokenSecretRef
	c.mu.Unlock()
	if c.deps.Secrets == nil {
		return "", errors.New("no secrets available")
	}
	b, err := c.deps.Secrets.Get(ref)
	if errors.Is(err, secrets.ErrNotFound) {
		return "", fmt.Errorf("secret %s is not stored: run `hearthctl auth telegram --secret %s` with this node's bot token", ref, ref)
	}
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(b)), nil
}

// Source: the long-poll listener.

func (c *controller) Start(ctx context.Context, enqueue func(runtime.Request)) error {
	c.mu.Lock()
	c.enqueue = enqueue
	c.mu.Unlock()
	jobs := make(chan relayJob, 16)
	go c.relayLoop(ctx, jobs)
	for ctx.Err() == nil {
		if c.snapshot().Role == RoleMember {
			c.memberLoop(ctx)
		} else {
			c.leaderLoop(ctx, jobs)
		}
	}
	return nil
}

// leaderLoop long-polls the bot's messages. It returns when the role changes.
func (c *controller) leaderLoop(ctx context.Context, jobs chan<- relayJob) {
	var (
		offset  int64
		me      telegram.Bot
		lastTok string
		backoff = 5 * time.Second
	)
	wait := func(d time.Duration) bool {
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-ctx.Done():
			return false
		case <-t.C:
			return true
		}
	}
	for ctx.Err() == nil {
		if c.snapshot().Role != RoleLeader {
			return
		}
		tok, err := c.token()
		if err != nil {
			c.setState(StateNoToken, err.Error())
			if !wait(time.Minute) {
				break
			}
			continue
		}
		tc := telegram.Client{Token: tok, HTTP: c.http}
		if tok != lastTok {
			if me, err = tc.GetMe(ctx); err != nil {
				c.pollFailed(err, &backoff, wait)
				continue
			}
			// The menu is best effort: commands work without it.
			if err := tc.SetMyCommands(ctx, menu); err != nil {
				c.deps.Log.Warn("set bot commands", "err", err)
			}
			lastTok = tok
			c.mu.Lock()
			c.d.Bot = "@" + me.Username
			c.botID = me.ID
			c.mu.Unlock()
			c.setState(StateListening, fmt.Sprintf("listening as @%s for %d user(s)", me.Username, c.allowedCount()))
			c.backFromReboot(ctx, tc)
			c.decorate(ctx, tc)
		}
		pctx, stop := context.WithCancel(ctx)
		c.mu.Lock()
		c.stopPoll = stop
		c.mu.Unlock()
		ups, err := tc.GetUpdates(pctx, offset, pollWait)
		reconfigured := pctx.Err() != nil
		stop()
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			if reconfigured {
				continue // the loop checks the role again
			}
			if telegram.IsUnauthorized(err) {
				lastTok = "" // re-verify after the backoff
			}
			c.pollFailed(err, &backoff, wait)
			continue
		}
		backoff = 5 * time.Second
		c.setState(StateListening, fmt.Sprintf("listening as @%s for %d user(s)", me.Username, c.allowedCount()))
		for _, u := range ups {
			offset = max(offset, u.ID+1)
			switch {
			case u.Message != nil && u.Message.Pinned != nil:
				c.pinNotice(ctx, tc, u.Message)
			case u.Message != nil:
				c.handle(ctx, tc, me.Username, u.Message, jobs)
			case u.MyChatMember != nil && u.MyChatMember.Joined():
				c.guard(ctx, tc, u.MyChatMember.Chat)
			}
		}
		if len(ups) > 0 {
			c.mu.Lock()
			d := c.d
			c.mu.Unlock()
			c.deps.Status.SetDetails(d) // the counters (not persisted: StableDetails)
		}
	}
}

// pinNotice deletes the "pinned a message" notice of the leader's own
// relays, so passing commands on leaves no trace in the chat.
func (c *controller) pinNotice(ctx context.Context, tc telegram.Client, m *telegram.Message) {
	c.mu.Lock()
	mine := m.From != nil && m.From.ID == c.botID
	c.mu.Unlock()
	if mine {
		if err := tc.Delete(ctx, m.Chat.ID, m.ID); err != nil {
			c.deps.Log.Debug("bot: delete pin notice", "err", err)
		}
	}
}

// pollFailed reports err and waits: long for a conflict or a rejected token
// (retrying fast would fight the other reader, or hammer the API), with
// exponential backoff for the rest.
func (c *controller) pollFailed(err error, backoff *time.Duration, wait func(time.Duration) bool) {
	d := *backoff
	switch {
	case telegram.IsConflict(err):
		c.setState(StateConflict, "another host or program reads this bot's messages (a bot has one reader): "+
			"only the fleet's leader may; set bot spec.role: member on the other nodes")
		d = conflictBackoff
	case telegram.IsUnauthorized(err):
		c.setState(StateBadToken, "Telegram rejected the bot token: store a new one with hearthctl auth telegram")
		d = conflictBackoff
	default:
		var ra interface{ RetryAfter() time.Duration }
		if errors.As(err, &ra) && ra.RetryAfter() > 0 {
			d = ra.RetryAfter()
		}
		c.setState(StateNetwork, err.Error())
		*backoff = min(*backoff*2, 5*time.Minute)
	}
	c.deps.Log.Warn("bot: poll failed", "err", err, "retryIn", d)
	wait(d)
}

func (c *controller) allowedCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.spec.AllowedUsers)
}

// handle answers one message on the leader: fresh commands from allowed
// users, run here, passed on to the node they are for, or both.
func (c *controller) handle(ctx context.Context, tc telegram.Client, botName string, m *telegram.Message, jobs chan<- relayJob) {
	spec := c.snapshot()
	now := time.Now()
	if !c.guard(ctx, tc, m.Chat) {
		return
	}
	a, ok := parseFleet(m.Text, botName)
	// /start <code> comes from the links `hearthctl telegram setup` prints.
	if ok && (a.cmd == "pair" || a.cmd == "start" && a.arg != "" && spec.Pairing.active(now)) {
		c.pair(ctx, tc, spec, m, a.arg, now)
		return
	}
	if !ok {
		return
	}
	private := m.Chat.Type == "private"
	if !private && (spec.Group == nil || m.Chat.ID != spec.Group.ChatID) {
		return
	}
	if !c.trusted(spec, m, now) || !c.allow(m.From.ID, now) {
		return
	}
	if private && (a.cmd == "use" || a.cmd == "close") {
		c.say(ctx, tc, m.Chat.ID, 0, m.ID, "/use works in the fleet group; here you talk to this node only.")
		return
	}
	if private {
		if a.node != "" && a.node != spec.Node {
			c.say(ctx, tc, m.Chat.ID, 0, m.ID, "Commands for other nodes work in the fleet group: there I pass them on.")
			return
		}
		c.respond(ctx, tc, botName, spec, a, m, 0)
		return
	}
	if a.cmd == "use" || a.cmd == "close" {
		c.use(ctx, tc, m, a)
		return
	}
	implied := false
	if a.node == "" {
		if n := c.target(m); n != "" {
			if a.cmd == "reboot" {
				c.say(ctx, tc, m.Chat.ID, topicOf(m), m.ID, "🔁 reboot needs the node's name: <code>reboot@"+html.EscapeString(n)+"</code>.")
				return
			}
			a.node, implied = n, true
		}
	}
	if a.cmd == "reboot" && a.broadcast(m) {
		c.say(ctx, tc, m.Chat.ID, topicOf(m), m.ID, "🔁 reboot is for one node at a time: reboot@&lt;node&gt;.")
		return
	}
	local, relay := route(spec, a, m)
	if relay {
		j := relayJob{tc: tc, m: m, target: a.node, single: !a.broadcast(m), implied: implied}
		select {
		case jobs <- j:
		default:
			c.say(ctx, tc, m.Chat.ID, topicOf(m), m.ID, "⚠️ too many commands waiting to be passed on; try again in a minute.")
		}
	}
	if local {
		c.respond(ctx, tc, botName, spec, a, m, 0)
	}
}

// allow is a per-user limit of perUserPerMinute commands.
func (c *controller) allow(user int64, now time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	ts := slices.DeleteFunc(c.recent[user], func(t time.Time) bool { return now.Sub(t) > time.Minute })
	if len(ts) >= perUserPerMinute {
		c.recent[user] = ts
		return false
	}
	c.recent[user] = append(ts, now)
	return true
}

// guard keeps the bot out of chats it does not belong to: it leaves any
// group or channel other than the configured group, except while a pairing
// is open (the owner adds the bot to the group, then sends /pair there).
func (c *controller) guard(ctx context.Context, tc telegram.Client, chat telegram.Chat) bool {
	if chat.Type == "private" {
		return true
	}
	c.mu.Lock()
	spec := c.spec
	c.mu.Unlock()
	if spec.Group != nil && chat.ID == spec.Group.ChatID {
		return true
	}
	if spec.Pairing.active(time.Now()) {
		return true
	}
	c.mu.Lock()
	c.d.Ignored++
	c.mu.Unlock()
	c.deps.Log.Warn("bot: leaving a chat it was not set up for", "chatType", chat.Type)
	c.deps.Status.Event(runtime.EventWarning, "LeftChat",
		fmt.Sprintf("someone added the bot to a %s it is not set up for; it left", chat.Type))
	if err := tc.LeaveChat(ctx, chat.ID); err != nil {
		c.deps.Log.Warn("bot: leave chat", "err", err)
	}
	return false
}

// pair accepts the one-time code: the sender becomes the owner and the chat
// the bot's place; `hearthctl telegram setup` reads Details.Paired and
// writes the spec. Wrong codes get no reply, and the code stops working
// after maxPairFailures of them.
func (c *controller) pair(ctx context.Context, tc telegram.Client, spec Spec, m *telegram.Message, code string, now time.Time) {
	p := spec.Pairing
	if !p.active(now) || m.From == nil || m.From.IsBot || now.Sub(time.Unix(m.Date, 0)) > maxAge {
		return
	}
	c.mu.Lock()
	failed := c.pairFailures[p.CodeHash]
	done := c.d.Paired != nil && c.d.Paired.CodeHash == p.CodeHash
	c.mu.Unlock()
	if failed >= maxPairFailures || done {
		return
	}
	sum := sha256.Sum256([]byte(strings.TrimSpace(code)))
	want, _ := hex.DecodeString(p.CodeHash)
	if subtle.ConstantTimeCompare(sum[:], want) != 1 {
		c.mu.Lock()
		c.pairFailures[p.CodeHash]++
		c.d.Ignored++
		n := c.pairFailures[p.CodeHash]
		c.mu.Unlock()
		if n == maxPairFailures {
			c.deps.Status.Event(runtime.EventWarning, "PairingLocked",
				fmt.Sprintf("%d wrong pairing codes: this code no longer works; run hearthctl telegram setup again", n))
		}
		return
	}
	pd := &Paired{CodeHash: p.CodeHash, User: m.From.ID, UserName: m.From.Username, ChatID: m.Chat.ID,
		ChatType: m.Chat.Type, ChatTitle: m.Chat.Title}
	var topic int64
	if m.IsTopic {
		topic = m.TopicID
	}
	created := false
	if m.Chat.Type != "private" {
		topic, created = c.settleIn(ctx, tc, m.Chat, topic)
	}
	pd.TopicID = topic
	c.mu.Lock()
	c.d.Paired = pd
	d := c.d
	c.mu.Unlock()
	c.deps.Status.SetDetails(d)
	c.deps.Status.Event(runtime.EventNormal, "Paired", fmt.Sprintf("paired in a %s chat", m.Chat.Type))
	where := "here"
	if m.Chat.Type != "private" {
		where = "in this chat"
		if topic != 0 {
			where = "in this topic"
		}
	}
	msg := fmt.Sprintf("✅ <b>%s</b> is paired. I answer only you, and post this node's alerts %s. Try /status.", html.EscapeString(spec.Node), where)
	replyTo := m.ID
	if created {
		replyTo = 0 // the command is in General; the welcome opens the new topic
	}
	if err := tc.SendMessage(ctx, fmt.Sprint(m.Chat.ID), msg, topic, replyTo); err != nil {
		c.deps.Log.Warn("bot: pairing reply", "err", err)
	}
}

// settleIn makes the bot at home in a group it was paired in: in a group
// with topics, paired from General, it creates its own topic (named after
// the host) when it may manage topics; it gives the group hearthctl's icon
// when the group has no photo and the bot may change it. Both are best
// effort: without the rights it uses the chat (or topic) it was paired in.
func (c *controller) settleIn(ctx context.Context, tc telegram.Client, chat telegram.Chat, topic int64) (int64, bool) {
	c.mu.Lock()
	botID := c.botID
	c.mu.Unlock()
	r, err := tc.MyRights(ctx, chat.ID, botID)
	if err != nil {
		c.deps.Log.Warn("bot: read own rights", "err", err)
		return topic, false
	}
	created := false
	if topic == 0 && chat.IsForum && r.CanManageTopics {
		if id, err := tc.CreateTopic(ctx, chat.ID, c.snapshot().Node); err != nil {
			c.deps.Log.Warn("bot: create topic", "err", err)
		} else {
			topic, created = id, true
		}
	}
	if r.CanChangeInfo {
		if info, err := tc.GetChat(ctx, chat.ID); err == nil && info.Photo == nil {
			if err := tc.SetChatPhoto(ctx, chat.ID, telegram.Icon); err != nil {
				c.deps.Log.Warn("bot: set group photo", "err", err)
			}
		}
	}
	return topic, created
}
