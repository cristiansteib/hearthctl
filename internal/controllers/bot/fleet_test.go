package bot

import (
	"context"
	"fmt"
	"math/rand/v2"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cristiansteib/hearthctl/internal/runtime"
	"github.com/cristiansteib/hearthctl/internal/telegram"
	"github.com/cristiansteib/hearthctl/internal/update"
)

// fastRelay shortens the relay timings for a test.
func fastRelay(t *testing.T) {
	t.Helper()
	mp, rw, rh, rt := memberPoll, relayWait, relayHold, relayTick
	t.Cleanup(func() { memberPoll, relayWait, relayHold, relayTick = mp, rw, rh, rt })
	memberPoll, relayWait, relayHold, relayTick = 10*time.Millisecond, 300*time.Millisecond, 50*time.Millisecond, 10*time.Millisecond
}

func TestRouteAndAccept(t *testing.T) {
	spec := Spec{Node: "pi", Group: &Group{ChatID: -100, TopicID: 7}}
	msg := func(topic int64) *telegram.Message {
		return &telegram.Message{Chat: telegram.Chat{ID: -100, Type: "supergroup"}, TopicID: topic, IsTopic: topic != 0}
	}
	for _, tc := range []struct {
		text          string
		topic         int64
		local, relay  bool // on the leader (node pi)
		accept, alone bool // on a member (node pi)
	}{
		{"status@pi", 9, true, false, true, true},
		{"status@node2", 7, false, true, false, false},
		{"status@all", 9, true, true, true, false},
		{"/status", 0, true, true, true, false},   // General: a roll call
		{"/status", 7, true, false, true, true},   // this node's topic
		{"/status", 9, false, true, false, false}, // another node's topic
		{"c:reboot@all", 0, true, true, false, false},
	} {
		a, ok := parseFleet(tc.text, "fleet_bot")
		if !ok {
			t.Fatalf("%q not parsed", tc.text)
		}
		m := msg(tc.topic)
		if l, r := route(spec, a, m); l != tc.local || r != tc.relay {
			t.Errorf("route %q topic %d = local %v relay %v", tc.text, tc.topic, l, r)
		}
		if ok, alone := accept(spec, a, m); ok != tc.accept || alone != tc.alone {
			t.Errorf("accept %q topic %d = %v single %v", tc.text, tc.topic, ok, alone)
		}
	}
	other := msg(7)
	other.Chat.ID = -200
	a, _ := parseFleet("status@pi", "fleet_bot")
	if ok, _ := accept(spec, a, other); ok {
		t.Error("accepted a command pinned in another group")
	}
}

func TestMemberAnswersWhatIsPinnedForIt(t *testing.T) {
	fastRelay(t)
	c, tg, d, _ := start(t, "role: member\nallowedUsers: [367]\ngroup: {chatID: -100, topicID: 7}")
	eventually(t, "member listening", func() bool { c.mu.Lock(); defer c.mu.Unlock(); return c.d.State == StateListening })
	if tg.called("getUpdates") != 0 {
		t.Fatal("a member read the bot's updates (only the leader may)")
	}

	tg.pinAs(10, me, "status@node2", 0, 0) // another node's
	tg.pinAs(11, 999, "status@pi", 0, 0)   // a stranger
	tg.pinAs(12, me, "status@pi", time.Hour, 0)
	time.Sleep(50 * time.Millisecond)
	if len(tg.replies()) != 0 {
		t.Fatalf("answered %v", tg.replies())
	}

	tg.pinAs(13, me, "reconcile_ddns@pi", 0, 0)
	eventually(t, "taken and answered", func() bool {
		r := tg.replies()
		tg.mu.Lock()
		done := slices.Contains(tg.reacts, "13:👌")
		tg.mu.Unlock()
		return done && len(r) == 1 && strings.Contains(r[0], "ddns reconciled")
	})
	tg.mu.Lock()
	pinned, reacts := tg.pinned, slices.Clone(tg.reacts)
	tg.mu.Unlock()
	if pinned != nil {
		t.Fatal("did not unpin the command it took (the leader waits for that)")
	}
	if !slices.Contains(reacts, "13:👀") || !slices.Contains(reacts, "13:👌") {
		t.Fatalf("reactions %v", reacts)
	}
	if len(d.triggered) != 1 {
		t.Fatalf("triggered %v", d.triggered)
	}

	// A roll call stays pinned for the others; each member answers once.
	tg.pinAs(14, me, "status@all", 0, 0)
	eventually(t, "roll call", func() bool { return len(tg.replies()) == 2 })
	time.Sleep(50 * time.Millisecond)
	tg.mu.Lock()
	still := tg.pinned != nil
	tg.mu.Unlock()
	if !still || len(tg.replies()) != 2 {
		t.Fatalf("roll call: pinned %v, %d replies", still, len(tg.replies()))
	}
	// A reboot for everyone is never taken.
	tg.pinAs(15, me, "c:reboot@all", 0, 0)
	time.Sleep(50 * time.Millisecond)
	if len(tg.replies()) != 2 {
		t.Fatal("rebooted on a roll call")
	}
}

func TestLeaderPassesCommandsOn(t *testing.T) {
	fastRelay(t)
	c, tg, _, _ := start(t, "allowedUsers: [367]\ngroup: {chatID: -100, topicID: 7}")
	eventually(t, "listening", func() bool { c.mu.Lock(); defer c.mu.Unlock(); return c.d.State == StateListening })

	tg.push(me, "supergroup", "status@ghost", 0) // nobody takes it
	eventually(t, "timed out", func() bool {
		for _, r := range tg.replies() {
			if strings.Contains(r, "<b>ghost</b> did not answer") {
				return true
			}
		}
		return false
	})
	if tg.called("pinChatMessage") != 1 || tg.called("unpinChatMessage") != 1 {
		t.Fatalf("pins %d unpins %d", tg.called("pinChatMessage"), tg.called("unpinChatMessage"))
	}

	// Its own "pinned a message" notices are deleted.
	tg.mu.Lock()
	tg.nextID++
	id := tg.nextID
	tg.queue = append(tg.queue, map[string]any{"update_id": id, "message": map[string]any{"message_id": id, "date": time.Now().Unix(),
		"from": map[string]any{"id": 1, "is_bot": true}, "chat": map[string]any{"id": -100, "type": "supergroup"},
		"pinned_message": map[string]any{"message_id": 3, "date": 0, "chat": map[string]any{"id": -100, "type": "supergroup"}}}})
	tg.mu.Unlock()
	eventually(t, "notice deleted", func() bool { tg.mu.Lock(); defer tg.mu.Unlock(); return len(tg.deleted) == 1 })

	// A reboot for everyone is refused, not passed on.
	tg.push(me, "supergroup", "c:reboot@all", 0)
	eventually(t, "refused", func() bool {
		r := tg.replies()
		return strings.Contains(r[len(r)-1], "one node at a time")
	})
	if tg.called("pinChatMessage") != 1 {
		t.Fatal("passed a reboot for everyone on")
	}
	// In private, other nodes are out of reach.
	tg.push(me, "private", "status@node2", 0)
	eventually(t, "private", func() bool {
		r := tg.replies()
		return strings.Contains(r[len(r)-1], "fleet group")
	})
}

func TestRebootAndBack(t *testing.T) {
	c, tg, _, _ := start(t, "allowedUsers: [367]")
	eventually(t, "listening", func() bool { c.mu.Lock(); defer c.mu.Unlock(); return c.d.State == StateListening })
	tg.push(me, "private", "/reboot", 0)
	eventually(t, "rebooting", func() bool {
		r := tg.replies()
		return len(r) == 1 && strings.Contains(r[0], "rebooting")
	})
	root := filepath.Dir(c.deps.StateDir)
	req, err := update.Dir(filepath.Join(root, RebootDir)).ReadRequest()
	if err != nil || time.Since(req.RequestedAt) > time.Minute {
		t.Fatalf("reboot request %+v %v", req, err)
	}
	if _, err := os.Stat(filepath.Join(c.deps.StateDir, rebootPendingFile)); err != nil {
		t.Fatal("no reply saved to edit after the reboot")
	}

	// After the boot: the same reply says it is back, once.
	tg2 := &fakeTelegram{sent: tg.sent}
	srv := httptest.NewServer(tg2)
	defer srv.Close()
	t.Setenv("HEARTHCTL_TELEGRAM_API_BASE", srv.URL)
	c2 := New(runtime.Deps{Status: runtime.NewMemoryStatus(Name, Description), Secrets: memSecrets{DefaultTokenSecret: token},
		Daemon: &fakeDaemon{}, StateDir: c.deps.StateDir}).(*controller)
	_ = c2.Configure(decoder("allowedUsers: [367]\nnode: pi"))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = c2.Start(ctx, func(runtime.Request) {}); close(done) }()
	eventually(t, "back", func() bool { return strings.Contains(tg2.replies()[0], "back after") })
	cancel()
	<-done
	if _, err := os.Stat(filepath.Join(c.deps.StateDir, rebootPendingFile)); err == nil {
		t.Fatal("the saved reply was not cleared")
	}

	// Turned off: no request.
	c3, tg3, _, _ := start(t, "allowedUsers: [367]\nreboot: false")
	eventually(t, "listening", func() bool { c3.mu.Lock(); defer c3.mu.Unlock(); return c3.d.State == StateListening })
	tg3.push(me, "private", "/reboot", 0)
	eventually(t, "off", func() bool { r := tg3.replies(); return len(r) == 1 && strings.Contains(r[0], "turned off") })
	if _, err := update.Dir(filepath.Join(filepath.Dir(c3.deps.StateDir), RebootDir)).ReadRequest(); err == nil {
		t.Fatal("a reboot was requested while turned off")
	}
}

func TestTicketsForCommandsSentInTopics(t *testing.T) {
	fastRelay(t)
	c, tg, d, _ := start(t, "role: member\nallowedUsers: [367]\ngroup: {chatID: -100, topicID: 7}")
	eventually(t, "member listening", func() bool { c.mu.Lock(); defer c.mu.Unlock(); return c.botID == 1 && c.d.State == StateListening })
	ticket := func(text string) {
		tg.mu.Lock()
		tg.nextID++
		id := tg.nextID
		tg.msgs[id] = map[string]any{"message_id": id, "date": time.Now().Unix(), "text": text,
			"from": map[string]any{"id": 1, "is_bot": true}, "chat": map[string]any{"id": -100, "type": "supergroup"}}
		tg.pinned = tg.msgs[id]
		tg.mu.Unlock()
	}
	// The user's command in this node's topic, and the leader's ticket for it.
	tg.pushTopic(me, "supergroup", "/reconcile_ddns", 0, 7)
	tg.mu.Lock()
	orig := tg.nextID
	tg.mu.Unlock()
	ticket(fmt.Sprintf("🔁 relay #%d topic 7 → topic", orig))
	eventually(t, "answered", func() bool {
		r := tg.replies()
		tg.mu.Lock()
		done := slices.Contains(tg.reacts, fmt.Sprintf("%d:👌", orig))
		tg.mu.Unlock()
		return done && len(r) == 1 && strings.Contains(r[0], "ddns reconciled")
	})
	tg.mu.Lock()
	reply, reacts, pinned, deleted := tg.sent[len(tg.sent)-1], slices.Clone(tg.reacts), tg.pinned, len(tg.deleted)
	tg.mu.Unlock()
	if reply["message_thread_id"] != float64(7) || fmt.Sprint(reply["reply_parameters"].(map[string]any)["message_id"]) != fmt.Sprint(orig) {
		t.Fatalf("reply not to the original in its topic: %v", reply)
	}
	if !slices.Contains(reacts, fmt.Sprintf("%d:👌", orig)) || pinned != nil || deleted != 0 || len(d.triggered) != 1 {
		t.Fatalf("reacts %v pinned %v deleted %d triggered %v", reacts, pinned, deleted, d.triggered)
	}

	// A ticket for another node's topic is not even read.
	tg.pushTopic(me, "supergroup", "/status", 0, 9)
	tg.mu.Lock()
	orig = tg.nextID
	sent := len(tg.sent)
	tg.mu.Unlock()
	ticket(fmt.Sprintf("🔁 relay #%d topic 9 → topic", orig))
	time.Sleep(50 * time.Millisecond)
	tg.mu.Lock()
	if len(tg.sent) != sent {
		t.Fatalf("answered a ticket for another topic: %v", tg.sent[sent:])
	}
	tg.mu.Unlock()

	// A forged ticket (pointing at someone else's message) does nothing:
	// what counts is the original's real sender. Its "👀" is deleted.
	tg.pushTopic(999, "supergroup", "c:reboot@pi", 0, 7)
	tg.mu.Lock()
	orig = tg.nextID
	tg.mu.Unlock()
	ticket(fmt.Sprintf("🔁 relay #%d topic 7 → pi", orig))
	eventually(t, "forged answer deleted", func() bool { tg.mu.Lock(); defer tg.mu.Unlock(); return len(tg.deleted) == 1 })
	if n := len(tg.replies()); n != 1 {
		t.Fatalf("%d replies: %v", n, tg.replies())
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(c.deps.StateDir), RebootDir, update.RequestFile)); err == nil {
		t.Fatal("a forged ticket asked for a reboot")
	}
}

// A restart (an update, a unit refresh) must not answer a command that is
// still pinned a second time.
func TestAnsweredRelaysSurviveARestart(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	a := New(runtime.Deps{StateDir: dir}).(*controller)
	if !a.firstTime(42, now) || a.firstTime(42, now) {
		t.Fatal("first time")
	}
	b := New(runtime.Deps{StateDir: dir}).(*controller)
	b.loadTaken()
	if b.firstTime(42, now) {
		t.Fatal("answered again after a restart")
	}
	if !b.firstTime(43, now) {
		t.Fatal("a new message refused")
	}
}

// Becoming a member ends the leader's long poll at once.
func TestRoleChangeEndsThePoll(t *testing.T) {
	c := New(runtime.Deps{}).(*controller)
	if err := c.Configure(decoder("allowedUsers: [1]\ngroup: {chatID: -100}")); err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	c.mu.Lock()
	c.stopPoll = stop
	c.mu.Unlock()
	if err := c.Configure(decoder("role: member\nallowedUsers: [1]\ngroup: {chatID: -100}")); err != nil {
		t.Fatal(err)
	}
	if ctx.Err() == nil {
		t.Fatal("the poll goes on")
	}
}

func TestNodeOf(t *testing.T) {
	bot := &telegram.User{ID: 1}
	for text, want := range map[string]string{
		"node2\n✅ bot · member":             "node2",
		"⚠️ node2 · node · DiskPressure":    "node2",
		"🟢 edge-1 · hearthctl · Started":    "edge-1",
		"🔁 relay #4 topic 0 → node2":        "",
		"👥 Plain commands in General go to": "",
		"":                                  "",
	} {
		if got := nodeOf(&telegram.Message{From: bot, Text: text}, 1); got != want {
			t.Errorf("%q -> %q, want %q", text, got, want)
		}
	}
	if nodeOf(&telegram.Message{From: &telegram.User{ID: 9}, Text: "node2\nhi"}, 1) != "" {
		t.Error("a person's message read as a node's")
	}
}

// A reply to a node's message, and /use, reach that node only.
func TestLeaderTalksToOneNode(t *testing.T) {
	fastRelay(t)
	c, tg, _, _ := start(t, "allowedUsers: [367]\ngroup: {chatID: -100, topicID: 7}")
	eventually(t, "listening", func() bool { c.mu.Lock(); defer c.mu.Unlock(); return c.d.State == StateListening && c.botID == 1 })
	tickets := func() []string {
		tg.mu.Lock()
		defer tg.mu.Unlock()
		var out []string
		for _, m := range tg.sent {
			if t := m["text"].(string); strings.HasPrefix(t, "🔁 relay") {
				out = append(out, t)
			}
		}
		return out
	}
	reply := func(text string, to map[string]any) {
		tg.pushTopic(me, "supergroup", text, 0, 0)
		tg.mu.Lock()
		tg.queue[len(tg.queue)-1]["message"].(map[string]any)["reply_to_message"] = to
		tg.mu.Unlock()
	}
	node2 := map[string]any{"message_id": 500, "date": time.Now().Unix(), "text": "node2\n✅ bot · member",
		"from": map[string]any{"id": 1, "is_bot": true}, "chat": map[string]any{"id": -100, "type": "supergroup"}}

	// Reply in General to node2's message: a ticket for node2, not a roll call.
	reply("/status", node2)
	eventually(t, "ticket", func() bool { return len(tickets()) == 1 })
	if tk := tickets()[0]; !strings.HasSuffix(tk, "topic 0 → node2") {
		t.Fatalf("ticket %q", tk)
	}
	if r := tg.replies(); len(r) != 0 {
		t.Fatalf("the leader answered too: %v", r)
	}
	// Reboot by reply is refused: it must name the node.
	reply("/reboot", node2)
	eventually(t, "refused", func() bool {
		r := tg.replies()
		return len(r) > 0 && strings.Contains(r[len(r)-1], "reboot@node2")
	})

	// /use node2: plain commands in General go to node2 until /use all.
	tg.push(me, "supergroup", "/use node2", 0)
	eventually(t, "use", func() bool { r := tg.replies(); return strings.Contains(r[len(r)-1], "<b>node2</b> only") })
	tg.push(me, "supergroup", "/ip", 0)
	eventually(t, "second ticket", func() bool { return len(tickets()) >= 2 })
	if tk := tickets()[1]; !strings.HasSuffix(tk, "→ node2") {
		t.Fatalf("ticket %q", tk)
	}
	tg.push(me, "supergroup", "/use all", 0)
	eventually(t, "use all", func() bool { r := tg.replies(); return strings.Contains(r[len(r)-1], "every node again") })
	c.mu.Lock()
	n := len(c.using)
	c.mu.Unlock()
	if n != 0 {
		t.Fatal("/use all kept the choice")
	}
}

func TestImplied(t *testing.T) {
	for _, tc := range []struct {
		a    address
		to   string
		want bool
	}{
		{address{cmd: "status"}, "pi", true},
		{address{cmd: "reboot"}, "pi", false},            // reboot must name its node
		{address{cmd: "status", node: "x"}, "pi", false}, // the text names another node
		{address{cmd: "status"}, "other", false},
	} {
		if got := implied(tc.a, tc.to, "pi"); got != tc.want {
			t.Errorf("%+v → %s: %v", tc.a, tc.to, got)
		}
	}
}

func TestNodeOfMore(t *testing.T) {
	bot := &telegram.User{ID: 1}
	for text, want := range map[string]string{"pi ⏳ working…": "pi", "👀 pi…": "pi", "hello world": "", "all": "", "Unknown command.": ""} {
		if got := nodeOf(&telegram.Message{From: bot, Text: text}, 1); got != want {
			t.Errorf("%q -> %q, want %q", text, got, want)
		}
	}
}

// A plain command in General that the leader sends to one node (a reply,
// /use) is acknowledged: the node unpins the ticket.
func TestImpliedTicketIsAcknowledged(t *testing.T) {
	fastRelay(t)
	c, tg, _, _ := start(t, "role: member\nallowedUsers: [367]\ngroup: {chatID: -100, topicID: 7}")
	eventually(t, "member listening", func() bool { c.mu.Lock(); defer c.mu.Unlock(); return c.botID == 1 && c.d.State == StateListening })
	tg.pushTopic(me, "supergroup", "/ip", 0, 0)
	tg.mu.Lock()
	orig := tg.nextID
	tg.nextID++
	id := tg.nextID
	tg.msgs[id] = map[string]any{"message_id": id, "date": time.Now().Unix(), "text": fmt.Sprintf("🔁 relay #%d topic 0 → pi", orig),
		"from": map[string]any{"id": 1, "is_bot": true}, "chat": map[string]any{"id": -100, "type": "supergroup"}}
	tg.pinned = tg.msgs[id]
	tg.mu.Unlock()
	eventually(t, "answered and unpinned", func() bool {
		tg.mu.Lock()
		unpinned := tg.pinned == nil
		tg.mu.Unlock()
		return unpinned && len(tg.replies()) == 1
	})
}

func TestRandomIconOnlyFromThePool(t *testing.T) {
	icons := []telegram.TopicIcon{{Emoji: "🔞", CustomEmojiID: "1"}, {Emoji: "⚡\ufe0f", CustomEmojiID: "2"}, {Emoji: "💄", CustomEmojiID: "3"}}
	for range 20 {
		ic, ok := telegram.RandomIcon(icons, rand.IntN)
		if !ok || ic.CustomEmojiID != "2" {
			t.Fatalf("%+v %v", ic, ok)
		}
	}
	if _, ok := telegram.RandomIcon(icons[:1], rand.IntN); ok {
		t.Fatal("picked an icon outside the pool")
	}
}

// A node gives its topic an icon once, and remembers it.
func TestNodeIconsItsTopicOnce(t *testing.T) {
	c, tg, _, _ := start(t, "role: member\nallowedUsers: [367]\ngroup: {chatID: -100, topicID: 7}")
	eventually(t, "icon", func() bool { tg.mu.Lock(); defer tg.mu.Unlock(); return len(tg.topicIcons) == 1 })
	tg.mu.Lock()
	got := tg.topicIcons[0]
	tg.mu.Unlock()
	if got != "7:5350" {
		t.Fatalf("icon %s", got)
	}
	var saved topicIcon
	eventually(t, "saved", func() bool { return readJSONC(c.deps.StateDir, iconFile, &saved) == nil })
	if saved.Topic != 7 || saved.Emoji != "💻" {
		t.Fatalf("saved %+v", saved)
	}
	c2 := New(runtime.Deps{StateDir: c.deps.StateDir}).(*controller)
	_ = c2.Configure(decoder("role: member\nallowedUsers: [367]\ngroup: {chatID: -100, topicID: 7}"))
	c2.botID = 1
	c2.decorate(context.Background(), telegram.Client{Token: token})
	tg.mu.Lock()
	n := len(tg.topicIcons)
	tg.mu.Unlock()
	if n != 1 {
		t.Fatalf("icon set again: %d", n)
	}
}
