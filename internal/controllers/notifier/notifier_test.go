package notifier

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/cristiansteib/hearthctl/internal/runtime"
	"github.com/cristiansteib/hearthctl/internal/secrets"
)

const token = "123456:SECRET-token"

// fakeTelegram records sendMessage texts.
type fakeTelegram struct {
	mu    sync.Mutex
	texts []string
	fail  int // answer 429 to this many calls
}

func (f *fakeTelegram) handler(t *testing.T) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/bot"+token+"/") {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"ok":false,"error_code":401,"description":"Unauthorized"}`))
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.fail > 0 {
			f.fail--
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"ok":false,"error_code":429,"description":"Too Many Requests: retry after 7","parameters":{"retry_after":7}}`))
			return
		}
		var body struct {
			ChatID string `json:"chat_id"`
			Text   string `json:"text"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body.ChatID != "42" {
			t.Errorf("chat_id %q", body.ChatID)
		}
		f.texts = append(f.texts, body.Text)
		_, _ = w.Write([]byte(`{"ok":true,"result":{}}`))
	})
}

func (f *fakeTelegram) sent() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.texts
	f.texts = nil
	return out
}

// fakeClock is the time of the controller and the events of one test.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (f *fakeClock) Now() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.t
}

func (f *fakeClock) Add(d time.Duration) {
	f.mu.Lock()
	f.t = f.t.Add(d)
	f.mu.Unlock()
}

var clocks sync.Map // *controller -> *fakeClock

type events struct {
	mu  sync.Mutex
	clk *fakeClock
	evs []runtime.Event
}

func (e *events) add(kind runtime.EventKind, ctrl, reason, msg string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.clk.Add(time.Microsecond) // after the cursor, in order
	t := e.clk.Now()
	e.evs = append(e.evs, runtime.Event{Time: t, Controller: ctrl, Kind: kind, Reason: reason, Message: msg})
}

func (e *events) EventsSince(t time.Time) ([]runtime.Event, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []runtime.Event
	for _, ev := range e.evs {
		if ev.Time.After(t) {
			out = append(out, ev)
		}
	}
	return out, nil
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

func setup(t *testing.T, spec string) (*controller, *fakeTelegram, *events, *runtime.MemoryStatus) {
	t.Helper()
	tg := &fakeTelegram{}
	srv := httptest.NewServer(tg.handler(t))
	t.Cleanup(srv.Close)
	t.Setenv("HEARTHCTL_TELEGRAM_API_BASE", srv.URL)
	clk := &fakeClock{t: time.Now()}
	evs := &events{clk: clk}
	ms := runtime.NewMemoryStatus(Name, Description)
	c := New(runtime.Deps{Status: ms, Events: evs, StateDir: t.TempDir(), Secrets: memSecrets{DefaultTelegramSecret: token + "\n"}}).(*controller)
	c.host, c.now = "pi", clk.Now
	clocks.Store(c, clk)
	if err := c.Configure(decoder(spec)); err != nil {
		t.Fatal(err)
	}
	return c, tg, evs, ms
}

// reconcile runs one reconcile two minutes after the previous one, past
// the receivers' minInterval.
func reconcile(t *testing.T, c *controller) error {
	t.Helper()
	if clk, ok := clocks.Load(c); ok {
		clk.(*fakeClock).Add(2 * time.Minute)
	}
	_, err := c.Reconcile(context.Background(), runtime.Request{Key: runtime.DefaultKey, Reason: "watch"})
	return err
}

const telegramSpec = `receivers:
  - name: me
    telegram: {chatID: "42"}
`

func TestNotifierSendsWhatMatchesAtLeastOnce(t *testing.T) {
	c, tg, evs, _ := setup(t, telegramSpec)
	evs.add(runtime.EventWarning, "ddns", "Old", "before the notifier existed")
	if err := reconcile(t, c); err != nil {
		t.Fatal(err)
	}
	if got := tg.sent(); len(got) != 0 {
		t.Fatalf("history replayed on first run: %q", got)
	}

	evs.add(runtime.EventWarning, "node", "DiskPressure", "/ is 95% full")
	evs.add(runtime.EventWarning, "ddns", "ReconcileFailed", "one blip")       // excluded by default
	evs.add(runtime.EventNormal, "ddns", "Updated", "home A 1.2.3.4")          // Normal: not asked for
	evs.add(runtime.EventWarning, Name, "SendFailed", "own events never loop") // its own
	evs.add(runtime.EventNormal, "node", "Rebooted", "host booted")
	if err := reconcile(t, c); err != nil {
		t.Fatal(err)
	}
	got := tg.sent()
	if len(got) != 1 || !strings.Contains(got[0], "DiskPressure") || !strings.Contains(got[0], "Rebooted") ||
		strings.Contains(got[0], "ReconcileFailed") || strings.Contains(got[0], "Updated") || strings.Contains(got[0], "SendFailed") {
		t.Fatalf("sent %q", got)
	}
	if !strings.Contains(got[0], "<b>pi</b>") {
		t.Fatalf("no host in %q", got[0])
	}

	// Same controller/reason again within the repeat interval: not sent.
	evs.add(runtime.EventWarning, "node", "DiskPressure", "/ is 96% full")
	// The recovery of an alerted controller is sent.
	evs.add(runtime.EventNormal, "node", "DiskPressureResolved", "below the threshold")
	// A recovery of a controller nobody was told about is not.
	evs.add(runtime.EventNormal, "ddns", "Recovered", "reconcile succeeded again")
	if err := reconcile(t, c); err != nil {
		t.Fatal(err)
	}
	got = tg.sent()
	if len(got) != 1 || strings.Contains(got[0], "96%") || !strings.Contains(got[0], "DiskPressureResolved") || strings.Contains(got[0], "Recovered") {
		t.Fatalf("second batch %q", got)
	}

	// A failed send is retried later (with Telegram's retry hint) and
	// nothing is lost, even across a restart (a new process).
	tg.fail = 1
	evs.add(runtime.EventWarning, "selfupdate", "UpdateFailed", "bad <tag> & stuff")
	err := reconcile(t, c)
	var ra runtime.RetryAfterError
	if !errors.As(err, &ra) || ra.RetryAfter() != 7*time.Second {
		t.Fatalf("want a retry-after error, got %v", err)
	}
	if strings.Contains(err.Error(), "SECRET") {
		t.Fatalf("token leaked in %v", err)
	}
	c2 := New(c.deps).(*controller)
	c2.host, c2.now = "pi", c.now
	clk, _ := clocks.Load(c)
	clocks.Store(c2, clk)
	if err := c2.Configure(decoder(telegramSpec)); err != nil {
		t.Fatal(err)
	}
	if err := reconcile(t, c2); err != nil {
		t.Fatal(err)
	}
	got = tg.sent()
	if len(got) != 1 || !strings.Contains(got[0], "bad &lt;tag&gt; &amp; stuff") {
		t.Fatalf("retried %q", got)
	}
}

func TestNotifierBadTokenNeverLeaks(t *testing.T) {
	c, _, evs, ms := setup(t, telegramSpec)
	c.deps.Secrets = memSecrets{DefaultTelegramSecret: "999:WRONG-secret"}
	if err := reconcile(t, c); err != nil {
		t.Fatal(err)
	}
	evs.add(runtime.EventWarning, "node", "DiskPressure", "full")
	err := reconcile(t, c)
	if err == nil || !strings.Contains(err.Error(), "Unauthorized") || strings.Contains(err.Error(), "WRONG") {
		t.Fatalf("err %v", err)
	}
	b, _ := json.Marshal(ms.Snapshot())
	if strings.Contains(string(b), "WRONG") {
		t.Fatal("token in status")
	}
}

func TestReceiverValidationAndSecretRefs(t *testing.T) {
	bad := []string{
		`receivers: [{name: a}]`,
		`receivers: [{name: a, telegram: {chatID: "x y"}}]`,
		`receivers: [{name: a, webhook: {url: "http://example.com/hook"}}]`,
		`receivers: [{name: a, webhook: {url: "https://example.com", urlSecretRef: "x"}}]`,
		`receivers: [{name: a, telegram: {chatID: "1"}, match: {kinds: [Info]}}]`,
		`receivers: [{name: a, telegram: {chatID: "1"}}, {name: a, telegram: {chatID: "2"}}]`,
	}
	for _, s := range bad {
		if err := New(runtime.Deps{}).Configure(decoder(s)); err == nil {
			t.Errorf("accepted %s", s)
		}
	}
	s := DefaultSpec()
	if err := decoder(`receivers: [{name: a, telegram: {chatID: "1"}}, {name: b, webhook: {urlSecretRef: hook}}]`)(&s); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(s.secretRefs(), ","); got != "telegram-bot-token,hook" {
		t.Fatalf("refs %s", got)
	}
}

func TestWebhookReceiver(t *testing.T) {
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Host   string          `json:"host"`
			Events []runtime.Event `json:"events"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		for _, e := range body.Events {
			got = append(got, body.Host+":"+e.Reason)
		}
	}))
	defer srv.Close()
	clk := &fakeClock{t: time.Now()}
	evs := &events{clk: clk}
	c := New(runtime.Deps{Events: evs, StateDir: t.TempDir(), Secrets: memSecrets{"hook": srv.URL}}).(*controller)
	c.host, c.now = "pi", clk.Now
	clocks.Store(c, clk)
	// httptest serves http on 127.0.0.1, which checkURL allows.
	if err := c.Configure(decoder(`receivers: [{name: hook, webhook: {urlSecretRef: hook}, match: {kinds: [Warning, Normal]}}]`)); err != nil {
		t.Fatal(err)
	}
	if err := reconcile(t, c); err != nil {
		t.Fatal(err)
	}
	evs.add(runtime.EventNormal, "ddns", "Updated", "x")
	if err := reconcile(t, c); err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, ",") != "pi:Updated" {
		t.Fatalf("got %v", got)
	}
}

func TestNotificationsReachEveryReceiverEveryTime(t *testing.T) {
	c, tg, evs, _ := setup(t, `receivers:
  - name: me
    telegram: {chatID: "42"}
    match: {controllers: [ddns], kinds: [Warning]}
`)
	if err := reconcile(t, c); err != nil { // first run: cursor = now
		t.Fatal(err)
	}
	evs.add(runtime.EventNormal, runtime.NotifySource, runtime.ReasonNotification, "backup <done> & ok")
	if err := reconcile(t, c); err != nil {
		t.Fatal(err)
	}
	evs.add(runtime.EventNormal, runtime.NotifySource, runtime.ReasonNotification, "second, right away")
	if err := reconcile(t, c); err != nil {
		t.Fatal(err)
	}
	got := tg.sent()
	if len(got) != 2 || got[0] != "💬 <b>pi</b>\nbackup &lt;done&gt; &amp; ok" || !strings.Contains(got[1], "second") {
		t.Fatalf("sent %q", got)
	}
}

func TestNoFlood(t *testing.T) {
	c, tg, evs, ms := setup(t, `receivers:
  - name: me
    telegram: {chatID: "42"}
    maxPerHour: 3
`)
	if err := reconcile(t, c); err != nil {
		t.Fatal(err)
	}
	// A flapping condition: one warning and one recovery per repeat interval.
	for range 5 {
		evs.add(runtime.EventWarning, "node", "DiskPressure", "/ is 90% full")
		evs.add(runtime.EventNormal, "node", "DiskPressureResolved", "below again")
	}
	if err := reconcile(t, c); err != nil {
		t.Fatal(err)
	}
	got := tg.sent()
	if len(got) != 1 || strings.Count(got[0], "DiskPressure ") != 1 || strings.Count(got[0], "DiskPressureResolved") != 1 {
		t.Fatalf("flapping: %q", got)
	}
	evs.add(runtime.EventWarning, "node", "DiskPressure", "again")
	evs.add(runtime.EventNormal, "node", "DiskPressureResolved", "below again")
	if err := reconcile(t, c); err != nil {
		t.Fatal(err)
	}
	if got := tg.sent(); len(got) != 0 {
		t.Fatalf("a suppressed warning's recovery was sent: %q", got)
	}

	// A burst within minInterval waits and goes out as one message.
	evs.add(runtime.EventWarning, "ddns", "Failed", "a")
	if err := reconcile(t, c); err != nil {
		t.Fatal(err)
	}
	evs.add(runtime.EventWarning, "backup", "BackupFailed", "b")
	evs.add(runtime.EventNormal, runtime.NotifySource, runtime.ReasonNotification, "c")
	clk, _ := clocks.Load(c)
	clk.(*fakeClock).Add(10 * time.Second)
	res, err := c.Reconcile(context.Background(), runtime.Request{Key: runtime.DefaultKey, Reason: "watch"})
	if err != nil || res.RequeueAfter < 49*time.Second || res.RequeueAfter > 50*time.Second {
		t.Fatalf("batching: %+v %v", res, err)
	}
	if got := tg.sent(); len(got) != 1 {
		t.Fatalf("burst: %q", got)
	}
	var d Details
	_ = json.Unmarshal(ms.Snapshot().Details, &d)
	if d.Receivers[0].Pending != 2 || d.Receivers[0].NextSend == nil {
		t.Fatalf("pending %+v", d.Receivers[0])
	}
	// The hourly cap (3) is reached: the rest waits for the hour to pass.
	if err := reconcile(t, c); err != nil {
		t.Fatal(err)
	}
	if got := tg.sent(); len(got) != 1 || !strings.Contains(got[0], "BackupFailed") {
		t.Fatalf("batch: %q", got)
	}
	evs.add(runtime.EventWarning, "selfupdate", "UpdateFailed", "d")
	if err := reconcile(t, c); err != nil {
		t.Fatal(err)
	}
	if got := tg.sent(); len(got) != 0 {
		t.Fatalf("over the hourly cap: %q", got)
	}
}

func TestTelegramTextFitsAndFolds(t *testing.T) {
	var evs []runtime.Event
	for i := range 40 {
		evs = append(evs, runtime.Event{Time: time.Now(), Controller: "c" + strconv.Itoa(i%20), Kind: runtime.EventWarning, Reason: "R",
			Message: strings.Repeat("<&>", 300)})
	}
	s := telegramText("pi", evs)
	if len(s) > 4096 || !strings.Contains(s, "×2") || !strings.Contains(s, "more (hearthctl get events)") {
		t.Fatalf("%d bytes:\n%s", len(s), s)
	}
	long := []runtime.Event{{Time: time.Now(), Controller: runtime.NotifySource, Reason: runtime.ReasonNotification, Kind: runtime.EventNormal,
		Message: strings.Repeat("<", runtime.MaxNotificationBytes)}}
	if s := telegramText("pi", long); len(s) > 4096 || strings.Count(s, "<b>") != 1 || !strings.HasSuffix(strings.Split(s, "\n")[1], "…") {
		t.Fatalf("notification: %d bytes", len(s))
	}
}

func TestNodeNamesMessages(t *testing.T) {
	c := New(runtime.Deps{}).(*controller)
	c.host = "ip-192-0-2-1"
	if c.node() != "ip-192-0-2-1" {
		t.Fatal(c.node())
	}
	if err := c.Configure(decoder("node: edge\nreceivers: []")); err != nil {
		t.Fatal(err)
	}
	if c.node() != "edge" {
		t.Fatal(c.node())
	}
}
