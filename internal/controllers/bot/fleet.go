package bot

import (
	"context"
	"errors"
	"fmt"
	"html"
	"io/fs"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/cristiansteib/hearthctl/internal/runtime"
	"github.com/cristiansteib/hearthctl/internal/safefs"
	"github.com/cristiansteib/hearthctl/internal/telegram"
	"github.com/cristiansteib/hearthctl/internal/update"
)

// The fleet: one bot, one leader that reads its messages, members that
// answer what the leader relays through the group's pinned message (see the
// package doc).
//
// getChat reports only what is pinned in General, so a command sent in a
// topic is passed on as a ticket: the leader posts "🔁 relay #<id> topic
// <topic> → <node>" in General and pins that. A ticket is only a pointer
// (any node holding the token could write one): the member answers the
// original message ("👀 <node>…"), and Telegram's copy of what it answers
// (reply_to_message: the real sender, date, text and topic) is what it
// checks and acts on; when that fails the check, it deletes its answer.
//
// Talking to one node: besides cmd@node, a reply to a node's message goes
// to that node, and "/use <node>" in General sends plain commands there
// until "/use all". That target is not in the message, so the leader names
// it in a ticket; a member follows a ticket's target only for a command
// with no address of its own, and never for reboot (which must name its
// node in the text, or be sent in the node's topic).

var (
	// memberPoll: how often a member reads the group's pinned message.
	memberPoll = 3 * time.Second
	// relayWait: how long the leader keeps a command for one node pinned,
	// waiting for that node to take it (it unpins it).
	relayWait = 20 * time.Second
	// relayHold: how long a command for every node stays pinned (each
	// member reads it within memberPoll).
	relayHold = 4 * memberPoll
	// relayTick: how often the leader checks whether the node took it.
	relayTick = time.Second
)

// address is a command and the node it is for.
type address struct {
	cmd, arg string
	// node: "" (this chat or topic's node), a node name, or "all".
	node  string
	slash bool
}

// broadcast says whether every node answers.
func (a address) broadcast(m *telegram.Message) bool {
	return a.node == "all" || a.node == "" && !m.IsTopic && m.Chat.Type != "private"
}

// commands are the words a message without a slash may start with
// (status@node2, c:reboot@node2): anything else is just chat.
var commands = map[string]bool{"status": true, "node": true, "ip": true, "events": true, "reconcile": true,
	"check": true, "help": true, "menu": true, "reboot": true}

// parseFleet reads a command: "/status", "/status@<bot>", "/status@node2",
// "status@node2", "c:reboot@node2", "status@all", "/reconcile_ddns".
// Without a slash it needs @<node> and a known command.
func parseFleet(text, botName string) (address, bool) {
	text = strings.TrimSpace(text)
	first, rest, _ := strings.Cut(text, " ")
	if i := strings.IndexByte(first, '\n'); i >= 0 {
		first, rest = first[:i], first[i+1:]+" "+rest
	}
	a := address{arg: strings.TrimSpace(rest)}
	if p, ok := strings.CutPrefix(first, "/"); ok {
		a.slash, first = true, p
	} else {
		if len(first) > 2 && strings.EqualFold(first[:2], "c:") {
			first = first[2:]
		}
		if !strings.Contains(first, "@") {
			return address{}, false
		}
	}
	c, at, found := strings.Cut(first, "@")
	if found {
		at = strings.ToLower(at)
		if at == "" {
			return address{}, false
		}
		if !a.slash || !strings.EqualFold(at, botName) {
			a.node = at
		}
	}
	a.cmd = strings.ToLower(c)
	for _, p := range []string{"reconcile_", "check_"} {
		if x, ok := strings.CutPrefix(a.cmd, p); ok && a.arg == "" {
			a.cmd, a.arg = strings.TrimSuffix(p, "_"), x
		}
	}
	if a.cmd == "menu" {
		a.cmd = "help"
	}
	if a.cmd == "" || !a.slash && !commands[a.cmd] {
		return address{}, false
	}
	return a, true
}

// trusted: from an allowed person, and fresh (older messages, sent while a
// node was offline or pinned again later, are never acted on).
func (c *controller) trusted(spec Spec, m *telegram.Message, now time.Time) bool {
	allowed := m.From != nil && !m.From.IsBot && slices.Contains(spec.AllowedUsers, m.From.ID)
	if allowed && now.Sub(time.Unix(m.Date, 0)) <= maxAge {
		return true
	}
	c.mu.Lock()
	c.d.Ignored++
	c.mu.Unlock()
	if !allowed {
		c.deps.Log.Info("bot: ignored a command from a user not allowed", "chatType", m.Chat.Type)
	}
	return false
}

// route decides, on the leader, who answers a command from the group:
// this node, the others (relayed), or both.
func route(spec Spec, a address, m *telegram.Message) (local, relay bool) {
	own := int64(0)
	if spec.Group != nil {
		own = spec.Group.TopicID
	}
	switch {
	case a.node == spec.Node:
		return true, false
	case a.node == "all":
		return true, true
	case a.node != "":
		return false, true
	case !m.IsTopic:
		return true, true // General: a roll call
	case own != 0 && m.TopicID == own:
		return true, false
	}
	return false, true // another node's topic
}

// accept decides, on a member, whether a relayed (pinned) command is for
// this node; single means only this node answers (it then unpins it).
func accept(spec Spec, a address, m *telegram.Message) (ok, single bool) {
	if spec.Group == nil || m.Chat.ID != spec.Group.ChatID {
		return false, false
	}
	switch {
	case a.node == spec.Node:
		return true, true
	case a.broadcast(m):
		return a.cmd != "reboot", false
	case a.node == "" && spec.Group.TopicID != 0 && m.IsTopic && m.TopicID == spec.Group.TopicID:
		return true, true
	}
	return false, false
}

// relayJob is a command the leader passes on.
type relayJob struct {
	tc     telegram.Client
	m      *telegram.Message
	target string // a node name, "" for a topic's node, or "all"
	single bool
	// implied: the target comes from a reply or /use, not the text; it is
	// always passed on as a ticket that names it.
	implied bool
}

// relayLoop passes commands on one at a time: a group has one pinned
// message the members read.
func (c *controller) relayLoop(ctx context.Context, jobs <-chan relayJob) {
	for {
		select {
		case <-ctx.Done():
			return
		case j := <-jobs:
			c.relay(ctx, j)
		}
	}
}

// ticketRe reads a relay ticket: the original message, its topic, and who
// it is for (a node, "topic" for the topic's node, or "all").
var ticketRe = regexp.MustCompile(`^🔁 relay #(\d+) topic (\d+) → ([a-z0-9._-]+)$`)

// relay pins the command (or, from a topic, a ticket for it) and waits: for
// one node, until it unpins it (it took it) or relayWait; for all,
// relayHold. Then it unpins it and deletes the ticket.
func (c *controller) relay(ctx context.Context, j relayJob) {
	chat, topic := j.m.Chat.ID, topicOf(j.m)
	pin := j.m.ID
	if topic != 0 || j.implied {
		to := j.target
		switch {
		case !j.single:
			to = "all"
		case to == "":
			to = "topic"
		}
		id, err := j.tc.Note(ctx, chat, fmt.Sprintf("🔁 relay #%d topic %d → %s", j.m.ID, topic, to))
		if err != nil {
			c.deps.Log.Warn("bot: relay: ticket", "err", err)
			c.say(ctx, j.tc, chat, topic, j.m.ID, "⚠️ I can't pass this on: the bot cannot post in General.")
			return
		}
		pin = id
		defer func() {
			if err := j.tc.Delete(context.WithoutCancel(ctx), chat, id); err != nil {
				c.deps.Log.Debug("bot: relay: delete ticket", "err", err)
			}
		}()
	}
	if err := j.tc.Pin(ctx, chat, pin); err != nil {
		c.deps.Log.Warn("bot: relay: pin", "err", err)
		c.say(ctx, j.tc, chat, topic, j.m.ID, "⚠️ I can't pass this on: the bot needs the right to pin messages in this group.")
		return
	}
	c.mu.Lock()
	c.d.Relayed++
	c.mu.Unlock()
	limit := relayHold
	if j.single {
		limit = relayWait
	}
	deadline := time.Now().Add(limit)
	t := time.NewTicker(relayTick)
	defer t.Stop()
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if !j.single {
			continue
		}
		if info, err := j.tc.GetChat(ctx, chat); err == nil && (info.Pinned == nil || info.Pinned.ID != pin) {
			return // the node took it
		}
	}
	if err := j.tc.Unpin(ctx, chat, pin); err != nil {
		c.deps.Log.Warn("bot: relay: unpin", "err", err)
	}
	if j.single {
		who := "The node of this topic"
		if j.target != "" {
			who = "<b>" + html.EscapeString(j.target) + "</b>"
		}
		c.say(ctx, j.tc, chat, topic, j.m.ID, fmt.Sprintf("⚠️ %s did not answer in %s: offline, or not in the fleet (bot spec.node, role member).",
			who, relayWait.Round(time.Second)))
	}
}

// memberLoop reads the group's pinned message and answers the commands for
// this node. It returns when the role changes.
func (c *controller) memberLoop(ctx context.Context) {
	var (
		me      telegram.Bot
		lastTok string
		last    int64
		backoff = 5 * time.Second
	)
	c.loadTaken()
	t := time.NewTicker(memberPoll)
	defer t.Stop()
	for ctx.Err() == nil {
		spec := c.snapshot()
		if spec.Role != RoleMember {
			return
		}
		tok, err := c.token()
		if err != nil {
			c.setState(StateNoToken, err.Error())
			c.sleep(ctx, time.Minute)
			continue
		}
		tc := telegram.Client{Token: tok, HTTP: c.http}
		if tok != lastTok {
			if me, err = tc.GetMe(ctx); err != nil {
				c.pollFailed(err, &backoff, func(d time.Duration) bool { return c.sleep(ctx, d) })
				continue
			}
			lastTok = tok
			c.mu.Lock()
			c.d.Bot, c.botID = "@"+me.Username, me.ID
			c.mu.Unlock()
			c.backFromReboot(ctx, tc)
			c.decorate(ctx, tc)
		}
		info, err := tc.GetChat(ctx, spec.Group.ChatID)
		if err != nil {
			if telegram.IsUnauthorized(err) {
				lastTok = ""
			}
			c.pollFailed(err, &backoff, func(d time.Duration) bool { return c.sleep(ctx, d) })
			continue
		}
		backoff = 5 * time.Second
		c.setState(StateListening, fmt.Sprintf("member %s of the fleet bot @%s: answers what the leader relays", spec.Node, me.Username))
		if p := info.Pinned; p != nil && p.ID != last {
			last = p.ID
			c.takeRelayed(ctx, tc, me.Username, spec, p)
		}
		select {
		case <-ctx.Done():
		case <-t.C:
		}
	}
}

// takeRelayed answers a pinned command, or the command a pinned ticket
// points at, if it is for this node.
func (c *controller) takeRelayed(ctx context.Context, tc telegram.Client, botName string, spec Spec, p *telegram.Message) {
	now := time.Now()
	m := p
	if t := ticketRe.FindStringSubmatch(p.Text); t != nil {
		c.mu.Lock()
		fromBot := p.From != nil && p.From.ID == c.botID
		c.mu.Unlock()
		orig, _ := strconv.ParseInt(t[1], 10, 64)
		topic, _ := strconv.ParseInt(t[2], 10, 64)
		to := t[3]
		own := spec.Group != nil && spec.Group.TopicID != 0 && topic == spec.Group.TopicID
		if !fromBot || !(to == spec.Node || to == "all" || to == "topic" && own) || !c.firstTime(p.ID, now) {
			return
		}
		var working int64
		if m, working = c.original(ctx, tc, spec, p.Chat, orig, topic); m == nil {
			return
		}
		a, ok := parseFleet(m.Text, botName)
		in, single := false, false
		if ok {
			in, single = accept(spec, a, m)
			if !in && implied(a, to, spec.Node) {
				in = true
			}
			// A ticket for one node is answered by that node only: it
			// unpins it, which tells the leader it was taken.
			single = single || to != "all"
		}
		if !in || !c.trusted(spec, m, now) || !c.allow(m.From.ID, now) {
			if err := tc.Delete(ctx, p.Chat.ID, working); err != nil {
				c.deps.Log.Debug("bot: delete an answer to a command not taken", "err", err)
			}
			return
		}
		c.take(ctx, tc, p, single)
		go c.respond(ctx, tc, botName, spec, a, m, working)
		return
	}
	if !c.firstTime(p.ID, now) {
		return
	}
	a, ok := parseFleet(m.Text, botName)
	if !ok {
		return
	}
	in, single := accept(spec, a, m)
	if !in || !c.trusted(spec, m, now) || !c.allow(m.From.ID, now) {
		return
	}
	c.take(ctx, tc, p, single)
	go c.respond(ctx, tc, botName, spec, a, m, 0)
}

// take unpins a command meant for this node only: that tells the leader it
// was taken.
func (c *controller) take(ctx context.Context, tc telegram.Client, p *telegram.Message, single bool) {
	if !single {
		return
	}
	if err := tc.Unpin(ctx, p.Chat.ID, p.ID); err != nil {
		c.deps.Log.Warn("bot: unpin a taken command", "err", err)
	}
}

// original reads the message a ticket points at, as Telegram has it: it
// answers it ("👀 <node>…", in the ticket's topic) and takes the answered
// message from the reply. It returns that message and the answer (to edit
// with the result, or delete); nil when the message cannot be answered.
func (c *controller) original(ctx context.Context, tc telegram.Client, spec Spec, chat telegram.Chat, id, topic int64) (*telegram.Message, int64) {
	rep, err := tc.SendFull(ctx, fmt.Sprint(chat.ID), "👀 <b>"+html.EscapeString(spec.Node)+"</b>…", topic, id)
	if err != nil {
		c.deps.Log.Warn("bot: answer a relayed command", "err", err)
		return nil, 0
	}
	o := rep.ReplyTo
	if o == nil || o.ID != id || o.From == nil {
		_ = tc.Delete(ctx, chat.ID, rep.ID) // sent without a reply: the message is gone
		return nil, 0
	}
	o.Chat = chat
	return o, rep.ID
}

// firstTime records a relayed message, and says whether it is new: a
// member answers each command once, however long it stays pinned.
//
// The ids are kept in takenFile, so that a restart (an update, a unit
// refresh) does not answer a command that is still pinned again.
func (c *controller) firstTime(id int64, now time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, t := range c.taken {
		if now.Sub(t) > 2*maxAge {
			delete(c.taken, k)
		}
	}
	if _, seen := c.taken[id]; seen {
		return false
	}
	c.taken[id] = now
	if c.deps.StateDir != "" {
		if err := writeJSONC(c.deps.StateDir, takenFile, "hearthctl bot: relayed messages this node has answered (message id: when).", c.taken); err != nil {
			c.deps.Log.Warn("bot: save answered relays", "err", err)
		}
	}
	return true
}

// takenFile keeps the relayed messages a member answered.
const takenFile = "relayed.jsonc"

// loadTaken reads takenFile (once, when the member starts).
func (c *controller) loadTaken() {
	if c.deps.StateDir == "" {
		return
	}
	var t map[int64]time.Time
	if err := readJSONC(c.deps.StateDir, takenFile, &t); err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			c.deps.Log.Warn("bot: read answered relays", "err", err)
		}
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	maps.Copy(c.taken, t)
}

// slow commands get a "working" reply first, edited with the result.
var slow = map[string]bool{"reconcile": true, "check": true, "reboot": true}

// respond runs a command and answers: 👀 on the message, the reply (a
// "working" reply edited with the result for slow commands), then 👌.
func (c *controller) respond(ctx context.Context, tc telegram.Client, botName string, spec Spec, a address, m *telegram.Message, working int64) {
	now := time.Now()
	chat, topic := m.Chat.ID, topicOf(m)
	c.react(ctx, tc, chat, m.ID, "👀")
	s := session{daemon: c.deps.Daemon, host: spec.Node, botName: botName, group: m.Chat.Type != "private",
		reconcile: *spec.Reconcile, lookupIP: c.lookupIP}
	if working == 0 && slow[a.cmd] {
		var err error
		if working, err = tc.Send(ctx, fmt.Sprint(chat), s.header()+" ⏳ working…", topic, m.ID); err != nil {
			c.deps.Log.Warn("bot: working reply", "err", err)
		}
	}
	var reply string
	if a.cmd == "reboot" {
		reply = c.reboot(spec, s, chat, working, now)
	} else {
		reply = s.run(ctx, a.cmd, a.arg)
	}
	if len(reply) > telegram.MaxText {
		reply = cut(reply, telegram.MaxText-200) // only plain text is this long
	}
	c.deps.Log.Info("bot: command", "command", a.cmd, "arg", a.arg, "node", a.node)
	if working == 0 || tc.EditText(ctx, chat, working, reply) != nil {
		c.say(ctx, tc, chat, topic, m.ID, reply)
	}
	c.react(ctx, tc, chat, m.ID, "👌")
	c.mu.Lock()
	c.d.Handled++
	c.d.LastCommand = &now
	c.mu.Unlock()
}

// react is best effort: a group may limit the reactions allowed.
func (c *controller) react(ctx context.Context, tc telegram.Client, chat, msg int64, emoji string) {
	if err := tc.React(ctx, chat, msg, emoji); err != nil {
		c.deps.Log.Debug("bot: reaction", "err", err)
	}
}

// say replies, waiting once when Telegram's flood control asks to (about
// 20 messages a minute in a group).
func (c *controller) say(ctx context.Context, tc telegram.Client, chat, topic, replyTo int64, text string) {
	err := tc.SendMessage(ctx, fmt.Sprint(chat), text, topic, replyTo)
	var ra interface{ RetryAfter() time.Duration }
	if errors.As(err, &ra) && ra.RetryAfter() > 0 && ra.RetryAfter() <= 30*time.Second {
		if c.sleep(ctx, ra.RetryAfter()) {
			err = tc.SendMessage(ctx, fmt.Sprint(chat), text, topic, replyTo)
		}
	}
	if err != nil {
		c.deps.Log.Warn("bot: reply not sent", "err", err)
	}
}

func topicOf(m *telegram.Message) int64 {
	if m.IsTopic {
		return m.TopicID
	}
	return 0
}

// sleep waits d, or until ctx ends (false).
func (c *controller) sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// Reboot: the daemon cannot reboot the host (it has no privileges); it
// writes a request that hearthctl-reboot.path hands to root
// (`hearthctl reboot-request`), which reboots if the request is fresh. The
// reply to edit once the node is back is kept in the bot's state.

const (
	// RebootDir is, below the state root, where reboot requests go.
	RebootDir         = "reboot"
	rebootPendingFile = "reboot-pending.jsonc"
	// rebootReportWithin: after a longer time the node does not report it
	// is back (that reboot was not this request's).
	rebootReportWithin = 30 * time.Minute
)

type pendingReboot struct {
	Chat    int64     `json:"chat"`
	Message int64     `json:"message"` // the reply to edit
	At      time.Time `json:"at"`
}

func (c *controller) reboot(spec Spec, s session, chat, working int64, now time.Time) string {
	if !*spec.Reboot {
		return s.header() + "\nreboot is turned off on this node (bot spec.reboot: false)."
	}
	if c.deps.StateDir == "" || c.deps.DryRun {
		return s.header() + "\n❌ cannot reboot from here (no state directory, or a dry run)."
	}
	if working != 0 {
		if err := writeJSONC(c.deps.StateDir, rebootPendingFile, "hearthctl bot: the reply to edit when the node is back from a reboot it was asked for.",
			pendingReboot{Chat: chat, Message: working, At: now}); err != nil {
			c.deps.Log.Warn("bot: save the reboot reply", "err", err)
		}
	}
	dir := filepath.Join(filepath.Dir(c.deps.StateDir), RebootDir)
	if err := writeJSONC(dir, update.RequestFile, "hearthctl: a reboot asked for from Telegram; `hearthctl reboot-request` (root) reboots if it is fresh, and deletes it.",
		update.Request{Version: "reboot", RequestedAt: now.UTC()}); err != nil {
		return fmt.Sprintf("%s\n❌ reboot: %s", s.header(), html.EscapeString(err.Error()))
	}
	c.deps.Status.Event(runtime.EventNormal, "RebootRequested", "reboot asked for from Telegram")
	return s.header() + "\n🔁 rebooting… I'll edit this when I'm back."
}

// backFromReboot edits the "rebooting" reply once the node runs again.
func (c *controller) backFromReboot(ctx context.Context, tc telegram.Client) {
	if c.deps.StateDir == "" {
		return
	}
	var p pendingReboot
	if err := readJSONC(c.deps.StateDir, rebootPendingFile, &p); err != nil {
		return
	}
	if d, err := safefs.OpenDir(c.deps.StateDir); err == nil {
		_ = d.Remove(rebootPendingFile)
		d.Close()
	}
	took := time.Since(p.At)
	if took > rebootReportWithin || p.Message == 0 {
		return
	}
	text := fmt.Sprintf("<b>%s</b>\n✅ back after %s.", html.EscapeString(c.snapshot().Node), took.Round(time.Second))
	if err := tc.EditText(ctx, p.Chat, p.Message, text); err != nil {
		c.deps.Log.Warn("bot: edit the reboot reply", "err", err)
	}
}

func writeJSONC(dir, name, header string, v any) error {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	d, err := safefs.OpenDir(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.WriteJSONC(name, v, header, 0o640)
}

func readJSONC(dir, name string, v any) error {
	d, err := safefs.OpenDir(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	err = d.ReadJSONC(name, safefs.MaxSmallFile, v)
	if errors.Is(err, fs.ErrNotExist) {
		return fs.ErrNotExist
	}
	return err
}

// implied says whether a member follows a ticket's target: only for a
// command that names no node itself, and never for reboot.
func implied(a address, to, node string) bool {
	return to == node && a.node == "" && a.cmd != "reboot"
}

// nodeOf reads which node wrote a message the bot sent: replies start with
// the node's name, alerts with an icon and the name ("⚠️ pi · node · …").
// "" when it is not a node's message.
func nodeOf(m *telegram.Message, botID int64) string {
	if m == nil || m.From == nil || m.From.ID != botID {
		return ""
	}
	line, _, _ := strings.Cut(strings.TrimSpace(m.Text), "\n")
	f := strings.Fields(line)
	isNode := func(w string) bool { return nodeRe.MatchString(w) && w != "all" }
	word := func(w string) bool { r := w[0]; return r < 0x80 } // ASCII: a word, not an icon
	switch {
	case len(f) == 0:
	case isNode(f[0]) && (len(f) == 1 || !word(f[1])): // "pi", "pi ⏳ working…"
		return f[0]
	case !word(f[0]) && len(f) >= 2 && isNode(strings.TrimSuffix(f[1], "…")) && (len(f) == 2 || f[2] == "·"): // "⚠️ pi · node", "👀 pi…"
		return strings.TrimSuffix(f[1], "…")
	}
	return ""
}

// target picks the node an unaddressed command in the group is for: the
// node whose message it replies to, else the /use choice (General only).
// "" when neither applies.
func (c *controller) target(m *telegram.Message) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if n := nodeOf(m.ReplyTo, c.botID); n != "" {
		return n
	}
	if !m.IsTopic && m.From != nil {
		return c.using[m.From.ID]
	}
	return ""
}

// use handles "/use <node>" and "/use all" (or "/close"): where plain
// commands in General go, for this user.
func (c *controller) use(ctx context.Context, tc telegram.Client, m *telegram.Message, a address) {
	n := strings.ToLower(strings.TrimSpace(a.arg))
	if a.cmd == "close" {
		n = "all"
	}
	if n != "all" && !nodeRe.MatchString(n) {
		c.say(ctx, tc, m.Chat.ID, topicOf(m), m.ID, "Usage: <code>/use &lt;node&gt;</code> to talk to one node in General, <code>/use all</code> to talk to every node again.")
		return
	}
	c.mu.Lock()
	if n == "all" {
		delete(c.using, m.From.ID)
	} else {
		c.using[m.From.ID] = n
	}
	c.mu.Unlock()
	if n == "all" {
		c.say(ctx, tc, m.Chat.ID, topicOf(m), m.ID, "👥 Plain commands in General go to every node again.")
		return
	}
	c.say(ctx, tc, m.Chat.ID, topicOf(m), m.ID, "🎯 Plain commands in General now go to <b>"+html.EscapeString(n)+"</b> only. <code>/use all</code> to stop.")
}

// iconFile records the icon this node gave its topic, so it is picked once.
const iconFile = "topic-icon.jsonc"

type topicIcon struct {
	Chat  int64  `json:"chat"`
	Topic int64  `json:"topic"`
	Emoji string `json:"emoji"`
}

// decorate dresses the group once the bot is up: each node gives its own
// topic a random icon (once; kept in iconFile), and the leader gives the
// group hearthctl's photo when it has none. Best effort: each needs an
// admin right ("manage topics", "change group info").
func (c *controller) decorate(ctx context.Context, tc telegram.Client) {
	spec := c.snapshot()
	if spec.Group == nil || c.deps.DryRun {
		return
	}
	c.mu.Lock()
	botID := c.botID
	c.mu.Unlock()
	r, err := tc.MyRights(ctx, spec.Group.ChatID, botID)
	if err != nil {
		c.deps.Log.Warn("bot: read own rights", "err", err)
		return
	}
	if t := spec.Group.TopicID; t != 0 && r.CanManageTopics && c.deps.StateDir != "" {
		var done topicIcon
		if err := readJSONC(c.deps.StateDir, iconFile, &done); err != nil || done.Chat != spec.Group.ChatID || done.Topic != t {
			c.iconTopic(ctx, tc, spec.Group.ChatID, t)
		}
	}
	if spec.Role != RoleLeader {
		return
	}
	info, err := tc.GetChat(ctx, spec.Group.ChatID)
	if err != nil || info.Photo != nil {
		return
	}
	if !r.CanChangeInfo {
		c.deps.Log.Info("bot: the group has no photo; give the bot the admin right \"Change group info\" and it sets hearthctl's")
		return
	}
	if err := tc.SetChatPhoto(ctx, spec.Group.ChatID, telegram.Icon); err != nil {
		c.deps.Log.Warn("bot: set group photo", "err", err)
	}
}

func (c *controller) iconTopic(ctx context.Context, tc telegram.Client, chat, topic int64) {
	icons, err := tc.TopicIcons(ctx)
	if err != nil {
		c.deps.Log.Warn("bot: topic icons", "err", err)
		return
	}
	ic, ok := telegram.RandomIcon(icons, rand.IntN)
	if !ok {
		return
	}
	if err := tc.SetTopicIcon(ctx, chat, topic, ic.CustomEmojiID); err != nil {
		c.deps.Log.Warn("bot: set topic icon", "err", err)
		return
	}
	if err := writeJSONC(c.deps.StateDir, iconFile, "hearthctl bot: the icon this node gave its topic (delete to pick a new one).",
		topicIcon{Chat: chat, Topic: topic, Emoji: ic.Emoji}); err != nil {
		c.deps.Log.Warn("bot: save topic icon", "err", err)
	}
}
