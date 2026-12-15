package notifier

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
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

type events struct {
	mu  sync.Mutex
	evs []runtime.Event
}

func (e *events) add(kind runtime.EventKind, ctrl, reason, msg string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	t := time.Now()
	if n := len(e.evs); n > 0 && !t.After(e.evs[n-1].Time) {
		t = e.evs[n-1].Time.Add(time.Microsecond)
	}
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
	evs := &events{}
	ms := runtime.NewMemoryStatus(Name, Description)
	c := New(runtime.Deps{Status: ms, Events: evs, StateDir: t.TempDir(), Secrets: memSecrets{DefaultTelegramSecret: token + "\n"}}).(*controller)
	c.host = "pi"
	if err := c.Configure(decoder(spec)); err != nil {
		t.Fatal(err)
	}
	return c, tg, evs, ms
}

func reconcile(t *testing.T, c *controller) error {
	t.Helper()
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
	c2.host = "pi"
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
	evs := &events{}
	c := New(runtime.Deps{Events: evs, StateDir: t.TempDir(), Secrets: memSecrets{"hook": srv.URL}}).(*controller)
	c.host = "pi"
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
