package bot

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/cristiansteib/hearthctl/internal/runtime"
	"github.com/cristiansteib/hearthctl/internal/secrets"
	"github.com/cristiansteib/hearthctl/internal/telegram"
)

const token = "123:SECRET"

// fakeTelegram serves getMe, setMyCommands, getUpdates (from a queue) and
// records sendMessage. conflict makes getUpdates answer 409.
type fakeTelegram struct {
	mu       sync.Mutex
	queue    []map[string]any
	sent     []map[string]any
	commands int
	conflict bool
	nextID   int64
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
		chat["id"] = -100
	}
	msg := map[string]any{
		"message_id": f.nextID, "date": time.Now().Add(-age).Unix(), "text": text,
		"from": map[string]any{"id": from, "is_bot": false}, "chat": chat,
	}
	if topic != 0 {
		msg["message_thread_id"], msg["is_topic_message"] = topic, true
	}
	f.queue = append(f.queue, map[string]any{"update_id": f.nextID, "message": msg})
}

func (f *fakeTelegram) replies() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, m := range f.sent {
		out = append(out, m["text"].(string))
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
	switch method {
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
		f.sent = append(f.sent, body)
		_, _ = w.Write([]byte(`{"ok":true,"result":{}}`))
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
	c := New(runtime.Deps{Status: ms, Secrets: memSecrets{DefaultTokenSecret: token}, Daemon: d}).(*controller)
	c.host = "pi"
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
	c, tg, d, _ := start(t, "allowedUsers: [367]")
	eventually(t, "listening", func() bool { c.mu.Lock(); defer c.mu.Unlock(); return c.d.State == StateListening })
	if tg.commands != 1 {
		t.Fatalf("menu registered %d times", tg.commands)
	}

	tg.push(999, "private", "/status", 0)        // not allowed: no reply
	tg.push(me, "private", "/status", time.Hour) // stale: never acted on
	tg.push(me, "group", "/status@other_bot", 0) // another node's bot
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
	eventually(t, "four more replies", func() bool { return len(tg.replies()) == 5 })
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
	c.mu.Lock()
	ignored, handled := c.d.Ignored, c.d.Handled
	c.mu.Unlock()
	if ignored != 2 || handled != 5 {
		t.Fatalf("ignored %d handled %d", ignored, handled)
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
	eventually(t, "reply", func() bool { return len(tg.replies()) == 1 })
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
		"/status": "status|", "/Status@Pi_Bot": "status|", "/reconcile ddns": "reconcile|ddns",
		"/reconcile_ddns@pi_bot": "reconcile|ddns", "/check_backup": "check|backup",
	} {
		c, a, ok := parse(in, "pi_bot")
		if !ok || c+"|"+a != want {
			t.Errorf("%q -> %q %q %v", in, c, a, ok)
		}
	}
	if _, _, ok := parse("/status@other_bot", "pi_bot"); ok {
		t.Error("a command for another bot was accepted")
	}
	for _, bad := range []string{"allowedUsers: []", "allowedUsers: [-100]", "allowedUsers: [1]\ngroup: {chatID: 5}", "allowedUsers: [1]\nbotTokenSecretRef: BAD"} {
		if err := New(runtime.Deps{}).Configure(decoder(bad)); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestForumTopics(t *testing.T) {
	c, tg, _, _ := start(t, "allowedUsers: [367]\ngroup: {chatID: -100, topicID: 7}")
	eventually(t, "listening", func() bool { c.mu.Lock(); defer c.mu.Unlock(); return c.d.State == StateListening })
	tg.pushTopic(me, "supergroup", "/status", 0, 9)      // another node's topic: not ours
	tg.pushTopic(me, "supergroup", "/ip", 0, 7)          // our topic
	tg.pushTopic(me, "supergroup", "/help", 0, 0)        // General: everyone answers
	tg.pushTopic(me, "supergroup", "/node@pi_bot", 0, 9) // named: answered anywhere in the group
	eventually(t, "three replies", func() bool { return len(tg.replies()) == 3 })
	time.Sleep(100 * time.Millisecond)
	tg.mu.Lock()
	defer tg.mu.Unlock()
	if len(tg.sent) != 3 {
		t.Fatalf("%d replies", len(tg.sent))
	}
	for i, want := range []any{float64(7), nil, float64(9)} {
		if got := tg.sent[i]["message_thread_id"]; got != want {
			t.Errorf("reply %d in topic %v, want %v", i, got, want)
		}
	}
}

func TestInScope(t *testing.T) {
	g := &Group{ChatID: -100, TopicID: 7}
	msg := func(chat int64, typ string, topic int64) *telegram.Message {
		return &telegram.Message{Chat: telegram.Chat{ID: chat, Type: typ}, TopicID: topic, IsTopic: topic != 0}
	}
	for _, tc := range []struct {
		g     *Group
		m     *telegram.Message
		named bool
		want  bool
	}{
		{g, msg(42, "private", 0), false, true},
		{g, msg(-200, "supergroup", 0), true, false}, // another group, even named
		{g, msg(-100, "supergroup", 7), false, true},
		{g, msg(-100, "supergroup", 0), false, true},
		{g, msg(-100, "supergroup", 9), false, false},
		{g, msg(-100, "supergroup", 9), true, true},
		{nil, msg(-300, "group", 0), false, true},
		{&Group{ChatID: -100}, msg(-100, "supergroup", 9), false, true},
	} {
		if got := inScope(tc.g, tc.m, tc.named); got != tc.want {
			t.Errorf("inScope(%+v, chat %d topic %d, named %v) = %v", tc.g, tc.m.Chat.ID, tc.m.TopicID, tc.named, got)
		}
	}
}
