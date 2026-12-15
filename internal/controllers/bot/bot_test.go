package bot

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/cristiansteib/hearthctl/internal/runtime"
	"github.com/cristiansteib/hearthctl/internal/secrets"
)

const token = "123:SECRET"

// fakeTelegram serves getMe, setMyCommands, getUpdates (from a queue) and
// records sendMessage. conflict makes getUpdates answer 409.
type fakeTelegram struct {
	mu         sync.Mutex
	queue      []map[string]any
	sent       []map[string]any
	commands   int
	conflict   bool
	nextID     int64
	left       []any // leaveChat chat ids
	calls      []string
	msgs       map[int64]map[string]any // every pushed message, by id
	pinned     map[string]any           // the group's pinned message (getChat)
	reacts     []string                 // "<message id>:<emoji>"
	deleted    []any
	topicIcons []string // "<topic>:<icon id>" from editForumTopic
}

func (f *fakeTelegram) push(from int64, chatType, text string, age time.Duration) {
	f.pushTopic(from, chatType, text, age, 0)
}

// pushTopic is push in a forum topic (0: General, or not a forum).
func (f *fakeTelegram) pushTopic(from int64, chatType, text string, age time.Duration, topic int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextID++
	chat := map[string]any{"id": 42, "type": chatType}
	if chatType != "private" {
		chat["id"], chat["is_forum"] = -100, true
	}
	if chatType == "stranger" {
		chat["id"], chat["type"] = -555, "supergroup"
	}
	msg := map[string]any{
		"message_id": f.nextID, "date": time.Now().Add(-age).Unix(), "text": text,
		"from": map[string]any{"id": from, "is_bot": false}, "chat": chat,
	}
	if topic != 0 {
		msg["message_thread_id"], msg["is_topic_message"] = topic, true
	}
	if f.msgs == nil {
		f.msgs = map[int64]map[string]any{}
	}
	f.msgs[f.nextID] = msg
	f.queue = append(f.queue, map[string]any{"update_id": f.nextID, "message": msg})
}

// pinAs sets the group's pinned message, as the leader would (for a member).
func (f *fakeTelegram) pinAs(id, from int64, text string, age time.Duration, topic int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pinned = map[string]any{"message_id": id, "date": time.Now().Add(-age).Unix(), "text": text,
		"from": map[string]any{"id": from, "is_bot": false}, "chat": map[string]any{"id": -100, "type": "supergroup", "is_forum": true}}
	if topic != 0 {
		f.pinned["message_thread_id"], f.pinned["is_topic_message"] = topic, true
	}
}

func (f *fakeTelegram) called(method string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if c == method {
			n++
		}
	}
	return n
}

func (f *fakeTelegram) replies() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, m := range f.sent {
		if slices.ContainsFunc(f.deleted, func(d any) bool { return fmt.Sprint(d) == fmt.Sprint(m["id"]) }) {
			continue
		}
		if t := m["text"].(string); !strings.HasPrefix(t, "🔁 relay") { // tickets are not replies
			out = append(out, t)
		}
	}
	return out
}

func (f *fakeTelegram) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !strings.HasPrefix(r.URL.Path, "/bot"+token+"/") {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"ok":false,"description":"Unauthorized"}`))
		return
	}
	method := strings.TrimPrefix(r.URL.Path, "/bot"+token+"/")
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, method)
	switch method {
	case "leaveChat":
		f.left = append(f.left, body["chat_id"])
		_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
	case "getChatMember":
		_, _ = w.Write([]byte(`{"ok":true,"result":{"status":"administrator","can_manage_topics":true,"can_change_info":true}}`))
	case "getForumTopicIconStickers":
		_, _ = w.Write([]byte(`{"ok":true,"result":[{"emoji":"🔞","custom_emoji_id":"9"},{"emoji":"💻","custom_emoji_id":"5350"}]}`))
	case "editForumTopic":
		f.topicIcons = append(f.topicIcons, fmt.Sprint(body["message_thread_id"])+":"+fmt.Sprint(body["icon_custom_emoji_id"]))
		_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
	case "createForumTopic":
		if body["name"] != "pi" || body["icon_custom_emoji_id"] != "5350" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"ok":false,"description":"bad topic"}`))
			return
		}
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_thread_id":77,"name":"pi"}}`))
	case "getChat":
		b, _ := json.Marshal(map[string]any{"ok": true, "result": map[string]any{"id": -100, "type": "supergroup", "is_forum": true, "pinned_message": f.pinned}})
		_, _ = w.Write(b)
	case "pinChatMessage":
		f.pinned = f.msgs[int64(body["message_id"].(float64))]
		_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
	case "unpinChatMessage":
		if f.pinned != nil && fmt.Sprint(f.pinned["message_id"]) == fmt.Sprint(body["message_id"]) {
			f.pinned = nil
		}
		_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
	case "deleteMessage":
		f.deleted = append(f.deleted, body["message_id"])
		_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
	case "setMessageReaction":
		r := body["reaction"].([]any)
		e := ""
		if len(r) > 0 {
			e = r[0].(map[string]any)["emoji"].(string)
		}
		f.reacts = append(f.reacts, fmt.Sprint(body["message_id"])+":"+e)
		_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
	case "editMessageText":
		for _, m := range f.sent {
			if fmt.Sprint(m["id"]) == fmt.Sprint(body["message_id"]) {
				m["text"] = body["text"]
			}
		}
		_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
	case "setChatPhoto":
		_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
	case "getMe":
		_, _ = w.Write([]byte(`{"ok":true,"result":{"id":1,"username":"pi_bot"}}`))
	case "setMyCommands":
		f.commands++
		_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
	case "getUpdates":
		if f.conflict {
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"ok":false,"description":"Conflict: terminated by other getUpdates request"}`))
			return
		}
		offset := int64(body["offset"].(float64))
		var out []map[string]any
		for _, u := range f.queue {
			if u["update_id"].(int64) >= offset {
				out = append(out, u)
			}
		}
		if len(out) == 0 {
			f.mu.Unlock()
			time.Sleep(20 * time.Millisecond) // a short "long poll"
			f.mu.Lock()
		}
		b, _ := json.Marshal(map[string]any{"ok": true, "result": out})
		_, _ = w.Write(b)
	case "sendMessage":
		f.nextID++
		body["id"] = f.nextID
		f.sent = append(f.sent, body)
		if f.msgs == nil {
			f.msgs = map[int64]map[string]any{}
		}
		chat, _ := strconv.ParseInt(fmt.Sprint(body["chat_id"]), 10, 64)
		sent := map[string]any{"message_id": f.nextID, "date": time.Now().Unix(), "text": body["text"],
			"from": map[string]any{"id": 1, "is_bot": true}, "chat": map[string]any{"id": chat, "type": "supergroup"}}
		f.msgs[f.nextID] = sent
		res := map[string]any{"message_id": f.nextID}
		if rp, ok := body["reply_parameters"].(map[string]any); ok {
			if orig := f.msgs[int64(rp["message_id"].(float64))]; orig != nil {
				res["reply_to_message"] = orig
			}
		}
		b, _ := json.Marshal(map[string]any{"ok": true, "result": res})
		_, _ = w.Write(b)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

type fakeDaemon struct {
	mu        sync.Mutex
	triggered []string
}

func (*fakeDaemon) Health() runtime.HealthInfo { return runtime.HealthInfo{} }
func (*fakeDaemon) Statuses() []runtime.ControllerStatus {
	return []runtime.ControllerStatus{
		{Name: "bot", Enabled: true, Phase: runtime.PhaseReady},
		{Name: "backup", Enabled: false, Phase: runtime.PhaseDisabled},
		{Name: "ddns", Enabled: true, Phase: runtime.PhaseReady, Details: json.RawMessage(`{"ips":{"ipv4":{"address":"203.0.113.7"}}}`),
			Conditions: []runtime.Condition{{Type: runtime.ConditionReady, Message: "1 record <in> sync"}}},
		{Name: "node", Enabled: true, Phase: runtime.PhaseDegraded, Details: json.RawMessage(`{"hostname":"pi","load":[0.5,0.4,0.3],"cpus":4,
			"memory":{"totalBytes":1000000000,"availableBytes":400000000,"usedPercent":60},"filesystems":[{"mountPoint":"/","usedPercent":63,"freeBytes":5000000000}],
			"conditions":[{"type":"RebootRequired","status":"True","message":"installed updates need a reboot"}],"problems":["RebootRequired"],"observedAt":"2026-12-15T10:00:00Z"}`),
			Conditions: []runtime.Condition{{Type: runtime.ConditionReady, Message: "host observed"}}},
	}
}

func (d *fakeDaemon) Status(name string) (runtime.ControllerStatus, bool) {
	for _, s := range d.Statuses() {
		if s.Name == name {
			return s, true
		}
	}
	return runtime.ControllerStatus{}, false
}

func (*fakeDaemon) Events(string, int) []runtime.Event {
	return []runtime.Event{{Time: time.Now(), Controller: "node", Kind: runtime.EventWarning, Reason: "RebootRequired", Message: "updates"}}
}

func (d *fakeDaemon) Trigger(_ context.Context, name string, _ time.Duration) (runtime.ControllerStatus, error) {
	d.mu.Lock()
	d.triggered = append(d.triggered, name)
	d.mu.Unlock()
	s, _ := d.Status(name)
	return s, nil
}

func (d *fakeDaemon) Check(_ context.Context, name string) (runtime.ControllerStatus, error) {
	s, _ := d.Status(name)
	return s, nil
}

type memSecrets map[string]string

func (m memSecrets) Get(n string) ([]byte, error) {
	if v, ok := m[n]; ok {
		return []byte(v), nil
	}
	return nil, secrets.ErrNotFound
}
func (m memSecrets) Put(string, []byte) error          { return nil }
func (m memSecrets) Delete(string) error               { return nil }
func (m memSecrets) Stat(string) (secrets.Info, error) { return secrets.Info{}, nil }
func (m memSecrets) List() ([]secrets.Info, error)     { return nil, nil }

func decoder(s string) func(any) error {
	return func(v any) error {
		dec := yaml.NewDecoder(strings.NewReader(s))
		dec.KnownFields(true)
		return dec.Decode(v)
	}
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for: %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func start(t *testing.T, spec string) (*controller, *fakeTelegram, *fakeDaemon, *runtime.MemoryStatus) {
	t.Helper()
	tg := &fakeTelegram{}
	srv := httptest.NewServer(tg)
	t.Cleanup(srv.Close)
	t.Setenv("HEARTHCTL_TELEGRAM_API_BASE", srv.URL)
	d := &fakeDaemon{}
	ms := runtime.NewMemoryStatus(Name, Description)
	c := New(runtime.Deps{Status: ms, Secrets: memSecrets{DefaultTokenSecret: token}, Daemon: d, StateDir: t.TempDir() + "/bot"}).(*controller)
	spec += "\nnode: pi"
	c.lookupIP = func(context.Context) (string, string) { return "198.51.100.1", "" }
	if err := c.Configure(decoder(spec)); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = c.Start(ctx, func(runtime.Request) {}); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	return c, tg, d, ms
}

const me = 367

func TestCommandsForAllowedUsersOnly(t *testing.T) {
	c, tg, d, _ := start(t, "allowedUsers: [367]\ngroup: {chatID: -100}")
	eventually(t, "listening", func() bool { c.mu.Lock(); defer c.mu.Unlock(); return c.d.State == StateListening })
	if tg.commands != 1 {
		t.Fatalf("menu registered %d times", tg.commands)
	}

	tg.push(999, "private", "/status", 0)        // not allowed: no reply
	tg.push(me, "private", "/status", time.Hour) // stale: never acted on
	tg.push(me, "private", "hello", 0)           // not a command
	tg.push(me, "private", "/status", 0)
	eventually(t, "status reply", func() bool { return len(tg.replies()) == 1 })
	got := tg.replies()[0]
	for _, want := range []string{"<b>pi</b>", "✅ ddns · 1 record &lt;in&gt; sync", "⚠️ node", "⏸ off: backup", "/reconcile_ddns"} {
		if !strings.Contains(got, want) {
			t.Fatalf("status %q lacks %q", got, want)
		}
	}
	if strings.Contains(got, "/reconcile_bot") {
		t.Fatal("offers to reconcile itself")
	}

	tg.push(me, "group", "/reconcile_ddns@pi_bot", 0)
	tg.push(me, "group", "/node", 0)
	tg.push(me, "private", "/ip", 0)
	tg.push(me, "private", "/reconcile nope", 0)
	eventually(t, "four more replies, edited", func() bool {
		r := tg.replies()
		return len(r) == 5 && !slices.ContainsFunc(r, func(x string) bool { return strings.Contains(x, "working…") })
	})
	r := tg.replies()
	if len(d.triggered) != 1 || d.triggered[0] != "ddns" || !strings.Contains(r[1], "ddns reconciled") {
		t.Fatalf("reconcile: %v %q", d.triggered, r[1])
	}
	if !strings.Contains(r[2], "RebootRequired") || !strings.Contains(r[2], "Disk / 63%") {
		t.Fatalf("node %q", r[2])
	}
	if !strings.Contains(r[3], "203.0.113.7") || !strings.Contains(r[3], "ddns") {
		t.Fatalf("ip %q", r[3])
	}
	if !strings.Contains(r[4], "Which controller?") || !strings.Contains(r[4], "/reconcile_node") {
		t.Fatalf("unknown controller %q", r[4])
	}
	eventually(t, "counters", func() bool { c.mu.Lock(); defer c.mu.Unlock(); return c.d.Handled == 5 })
	c.mu.Lock()
	ignored := c.d.Ignored
	c.mu.Unlock()
	if ignored != 2 {
		t.Fatalf("ignored %d", ignored)
	}
	// Replies quote the command and go to its chat; a group reply names the bot.
	tg.mu.Lock()
	if tg.sent[1]["chat_id"] != "-100" || tg.sent[1]["reply_parameters"] == nil {
		t.Fatalf("group reply %v", tg.sent[1])
	}
	tg.mu.Unlock()
}

func TestReconcileCanBeTurnedOffAndRateLimit(t *testing.T) {
	c, tg, d, _ := start(t, "allowedUsers: [367]\nreconcile: false")
	eventually(t, "listening", func() bool { c.mu.Lock(); defer c.mu.Unlock(); return c.d.State == StateListening })
	tg.push(me, "private", "/reconcile ddns", 0)
	eventually(t, "reply", func() bool { r := tg.replies(); return len(r) == 1 && !strings.Contains(r[0], "working…") })
	if len(d.triggered) != 0 || !strings.Contains(tg.replies()[0], "turned off") {
		t.Fatalf("reconcile ran: %v", tg.replies())
	}
	for range perUserPerMinute + 5 {
		tg.push(me, "private", "/help", 0)
	}
	eventually(t, "rate limited", func() bool { return len(tg.replies()) == perUserPerMinute })
	time.Sleep(100 * time.Millisecond)
	if n := len(tg.replies()); n != perUserPerMinute {
		t.Fatalf("%d replies past the limit", n)
	}
}

func TestConflictingListenerBacksOffAndWarns(t *testing.T) {
	tg := &fakeTelegram{conflict: true}
	srv := httptest.NewServer(tg)
	defer srv.Close()
	t.Setenv("HEARTHCTL_TELEGRAM_API_BASE", srv.URL)
	ms := runtime.NewMemoryStatus(Name, Description)
	c := New(runtime.Deps{Status: ms, Secrets: memSecrets{DefaultTokenSecret: token}, Daemon: &fakeDaemon{}}).(*controller)
	_ = c.Configure(decoder("allowedUsers: [367]"))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = c.Start(ctx, func(runtime.Request) {}); close(done) }()
	eventually(t, "conflict", func() bool { c.mu.Lock(); defer c.mu.Unlock(); return c.d.State == StateConflict })
	cancel()
	<-done
	var warned bool
	for _, e := range ms.Events() {
		if e.Kind == runtime.EventWarning && e.Reason == StateConflict {
			warned = true
		}
	}
	if !warned {
		t.Fatal("no warning event for the conflict")
	}
	if _, err := c.Reconcile(context.Background(), runtime.Request{Key: runtime.DefaultKey}); err != nil {
		t.Fatal(err)
	}
	if s := ms.Snapshot(); s.Conditions[0].Reason != StateConflict || s.Conditions[0].Status != runtime.ConditionFalse {
		t.Fatalf("condition %+v", s.Conditions)
	}
}

func TestParseAndValidate(t *testing.T) {
	for in, want := range map[string]string{
		"/status": "status||", "/Status@Pi_Bot": "status||", "/reconcile ddns": "reconcile|ddns|",
		"/reconcile_ddns@pi_bot": "reconcile|ddns|", "/check_backup": "check|backup|",
		"status@node2": "status||node2", "C:reboot@Node2": "reboot||node2", "status@all": "status||all",
		"/status@node2": "status||node2", "reconcile_ddns@node2": "reconcile|ddns|node2", "check@pi ddns": "check|ddns|pi",
		"/menu": "help||", "menu@node2": "help||node2",
	} {
		a, ok := parseFleet(in, "pi_bot")
		if got := a.cmd + "|" + a.arg + "|" + a.node; !ok || got != want {
			t.Errorf("%q -> %q %v, want %q", in, got, ok, want)
		}
	}
	for _, chat := range []string{"hello", "write to me@example.com", "status", "c:status", "lunch@noon", "status@"} {
		if a, ok := parseFleet(chat, "pi_bot"); ok {
			t.Errorf("%q read as a command: %+v", chat, a)
		}
	}
	for _, bad := range []string{"allowedUsers: []", "allowedUsers: [-100]", "allowedUsers: [1]\ngroup: {chatID: 5}", "allowedUsers: [1]\nbotTokenSecretRef: BAD",
		"allowedUsers: [1]\nrole: member", "allowedUsers: [1]\nrole: boss", "allowedUsers: [1]\nnode: all", "allowedUsers: [1]\nnode: Has Space"} {
		if err := New(runtime.Deps{}).Configure(decoder(bad)); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestForumTopics(t *testing.T) {
	fastRelay(t)
	c, tg, _, _ := start(t, "allowedUsers: [367]\ngroup: {chatID: -100, topicID: 7}")
	eventually(t, "listening", func() bool { c.mu.Lock(); defer c.mu.Unlock(); return c.d.State == StateListening })
	tg.pushTopic(me, "supergroup", "/status", 0, 9) // another node's topic: passed on, not answered here
	tg.pushTopic(me, "supergroup", "/ip", 0, 7)     // our topic
	tg.pushTopic(me, "supergroup", "/help", 0, 0)   // General: everyone answers
	eventually(t, "two replies", func() bool { return len(tg.replies()) >= 2 })
	eventually(t, "both relays done", func() bool { return tg.called("unpinChatMessage") >= 2 })
	tg.mu.Lock()
	defer tg.mu.Unlock()
	var mine []map[string]any
	for _, m := range tg.sent {
		if t := m["text"].(string); !strings.Contains(t, "did not answer") && !strings.HasPrefix(t, "🔁 relay") {
			mine = append(mine, m)
		}
	}
	if len(mine) != 2 {
		t.Fatalf("%d replies: %v", len(mine), tg.sent)
	}
	for i, want := range []any{float64(7), nil} {
		if got := mine[i]["message_thread_id"]; got != want {
			t.Errorf("reply %d in topic %v, want %v", i, got, want)
		}
	}
}

func TestLeavesGroupsItWasNotSetUpFor(t *testing.T) {
	c, tg, _, ms := start(t, "allowedUsers: [367]\ngroup: {chatID: -100}")
	eventually(t, "listening", func() bool { c.mu.Lock(); defer c.mu.Unlock(); return c.d.State == StateListening })
	tg.push(me, "stranger", "/status", 0) // even the owner, in a group it was not set up for
	eventually(t, "left", func() bool { tg.mu.Lock(); defer tg.mu.Unlock(); return len(tg.left) == 1 })
	tg.mu.Lock()
	if tg.left[0] != float64(-555) || len(tg.sent) != 0 {
		t.Fatalf("left %v, sent %v", tg.left, tg.sent)
	}
	tg.mu.Unlock()
	var warned bool
	for _, e := range ms.Events() {
		warned = warned || e.Reason == "LeftChat"
	}
	if !warned {
		t.Fatal("no LeftChat warning")
	}
}

func pairingSpec(code string, d time.Duration) string {
	sum := sha256.Sum256([]byte(code))
	return fmt.Sprintf("pairing: {codeHash: %s, expires: %q}", hex.EncodeToString(sum[:]), time.Now().Add(d).UTC().Format(time.RFC3339))
}

func TestPairingInAForumCreatesTheTopic(t *testing.T) {
	c, tg, _, _ := start(t, pairingSpec("123456", time.Minute)) // no allowed users yet
	eventually(t, "listening", func() bool { c.mu.Lock(); defer c.mu.Unlock(); return c.d.State == StateListening })
	tg.push(999, "private", "/status", 0)                         // nobody is allowed yet
	tg.pushTopic(999, "supergroup", "/start@pi_bot 000000", 0, 0) // wrong code: no reply
	tg.pushTopic(me, "supergroup", "/start@pi_bot 123456", 0, 0)  // the setup link, from General
	eventually(t, "paired", func() bool { c.mu.Lock(); defer c.mu.Unlock(); return c.d.Paired != nil })
	c.mu.Lock()
	p := *c.d.Paired
	c.mu.Unlock()
	if p.User != me || p.ChatID != -100 || p.TopicID != 77 || p.ChatType != "supergroup" {
		t.Fatalf("paired %+v", p)
	}
	eventually(t, "welcome", func() bool { return len(tg.replies()) == 1 })
	tg.mu.Lock()
	welcome := tg.sent[0]
	calls := strings.Join(tg.calls, ",")
	tg.mu.Unlock()
	if welcome["message_thread_id"] != float64(77) || !strings.Contains(welcome["text"].(string), "paired") {
		t.Fatalf("welcome %v", welcome)
	}
	if !strings.Contains(calls, "createForumTopic") || !strings.Contains(calls, "setChatPhoto") {
		t.Fatalf("calls %s", calls)
	}
	if len(tg.left) != 0 {
		t.Fatal("left the group while pairing")
	}
	c.mu.Lock()
	ignored := c.d.Ignored
	c.mu.Unlock()
	if ignored != 2 {
		t.Fatalf("ignored %d", ignored)
	}
	// The same code never works twice.
	tg.pushTopic(me, "supergroup", "/pair 123456", 0, 77)
	time.Sleep(100 * time.Millisecond)
	if len(tg.replies()) != 1 {
		t.Fatal("paired twice")
	}
}

func TestPairingLocksAfterWrongCodes(t *testing.T) {
	c, tg, _, ms := start(t, pairingSpec("123456", time.Minute))
	eventually(t, "listening", func() bool { c.mu.Lock(); defer c.mu.Unlock(); return c.d.State == StateListening })
	for i := range maxPairFailures {
		tg.push(999, "private", fmt.Sprintf("/pair %06d", i), 0)
	}
	tg.push(me, "private", "/pair 123456", 0) // right, but too late
	eventually(t, "locked", func() bool {
		for _, e := range ms.Events() {
			if e.Reason == "PairingLocked" {
				return true
			}
		}
		return false
	})
	time.Sleep(100 * time.Millisecond)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.d.Paired != nil || len(tg.replies()) != 0 {
		t.Fatal("paired after the code was locked")
	}
}

func TestExpiredPairingDoesNothing(t *testing.T) {
	c, tg, _, _ := start(t, "allowedUsers: [1]\n"+pairingSpec("123456", -time.Minute))
	eventually(t, "listening", func() bool { c.mu.Lock(); defer c.mu.Unlock(); return c.d.State == StateListening })
	tg.push(me, "private", "/pair 123456", 0)
	tg.pushTopic(me, "stranger", "/start 123456", 0, 0) // and no group can keep it
	eventually(t, "left", func() bool { tg.mu.Lock(); defer tg.mu.Unlock(); return len(tg.left) == 1 })
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.d.Paired != nil || len(tg.replies()) != 0 {
		t.Fatal("an expired pairing worked")
	}
}
