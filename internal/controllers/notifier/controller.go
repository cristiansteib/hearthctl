package notifier

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/cristiansteib/hearthctl/internal/jsonc"
	"github.com/cristiansteib/hearthctl/internal/runtime"
	"github.com/cristiansteib/hearthctl/internal/safefs"
	"github.com/cristiansteib/hearthctl/internal/secrets"
	"github.com/cristiansteib/hearthctl/internal/telegram"
)

func init() {
	runtime.Register(runtime.Registration{
		Name: Name, Description: Description, Factory: New,
		// Only alive while there is something to send.
		Process: runtime.ProcessOnDemand,
		// The daemon wakes it for every event another controller records.
		Watches: []string{runtime.KindEvent},
		Secrets: func(decode func(any) error) ([]string, error) {
			s := DefaultSpec()
			if err := decode(&s); err != nil {
				return nil, err
			}
			return s.secretRefs(), nil
		},
	})
}

const (
	stateFile   = "state.jsonc"
	stateHeader = "hearthctl notifier state: per receiver, the time of the last event handled and what was sent.\n" +
		"Written by the hearthctl daemon; delete it to start over from now (older events are then not sent)."
	// resync: watching wakes it on new events; the resync only retries
	// receivers that failed without a retry pending.
	resync = time.Hour
)

// receiverState is persisted per receiver.
type receiverState struct {
	// Cursor is the time of the newest event handled (sent or skipped).
	Cursor time.Time `json:"cursor"`
	// LastSent maps controller/reason to when it was last sent (RepeatInterval).
	LastSent map[string]time.Time `json:"lastSent,omitempty"`
	// Open lists the warnings (controller/reason) sent and not recovered yet.
	Open map[string]bool `json:"open,omitempty"`
	// Recent holds when the messages of the last hour were sent
	// (minInterval, maxPerHour).
	Recent []time.Time `json:"recent,omitempty"`
	Sent   int         `json:"sent"`
}

type state struct {
	Receivers map[string]*receiverState `json:"receivers"`
}

// ReceiverStatus is one receiver's observed state (the Receiver object's status).
type ReceiverStatus struct {
	Name     string     `json:"name"`
	Type     string     `json:"type"`
	Ready    bool       `json:"ready"`
	Sent     int        `json:"sent"`
	LastSent *time.Time `json:"lastSent,omitempty"`
	Pending  int        `json:"pending,omitempty"`
	// NextSend is when the pending events go out (batching, hourly cap).
	NextSend  *time.Time `json:"nextSend,omitempty"`
	LastError string     `json:"lastError,omitempty"`
}

// Details is the controller's status details.
type Details struct {
	Receivers []ReceiverStatus `json:"receivers"`
}

type controller struct {
	deps runtime.Deps
	http *http.Client
	now  func() time.Time
	host string

	mu   sync.Mutex
	spec Spec
}

// New builds the notifier. No I/O happens here.
func New(deps runtime.Deps) runtime.Controller {
	if deps.Log == nil {
		deps.Log = slog.New(slog.DiscardHandler)
	}
	if deps.Status == nil {
		deps.Status = runtime.NopStatus{}
	}
	host, _ := os.Hostname()
	return &controller{deps: deps, http: &http.Client{Timeout: 20 * time.Second}, now: time.Now, host: host, spec: DefaultSpec()}
}

func (c *controller) Name() string                  { return Name }
func (c *controller) Description() string           { return Description }
func (c *controller) Sources() []runtime.Source     { return nil }
func (c *controller) ResyncInterval() time.Duration { return resync }

func (c *controller) Configure(decode func(any) error) error {
	s := DefaultSpec()
	if err := decode(&s); err != nil {
		return err
	}
	if err := s.Validate(); err != nil {
		return err
	}
	for i := range s.Receivers {
		s.Receivers[i].ReceiverSpec = s.Receivers[i].withDefaults()
	}
	c.mu.Lock()
	c.spec = s
	c.mu.Unlock()
	return nil
}

// node is the name messages carry: spec.node, else the hostname.
func (c *controller) node() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.spec.Node != "" {
		return c.spec.Node
	}
	return c.host
}

func (c *controller) Reconcile(ctx context.Context, _ runtime.Request) (runtime.Result, error) {
	c.mu.Lock()
	spec := c.spec
	c.mu.Unlock()
	st := c.load()
	now := c.now()

	// A receiver seen for the first time starts from now: enabling the
	// notifier must not replay the event history.
	oldest := now
	changed := false
	for _, r := range spec.Receivers {
		rs := st.Receivers[r.Name]
		if rs == nil {
			rs = &receiverState{Cursor: now}
			st.Receivers[r.Name] = rs
			changed = true
		}
		if rs.Cursor.Before(oldest) {
			oldest = rs.Cursor
		}
	}
	for name := range st.Receivers {
		if !hasReceiver(spec, name) {
			delete(st.Receivers, name)
			changed = true
		}
	}

	var evs []runtime.Event
	if len(spec.Receivers) > 0 && c.deps.Events != nil {
		var err error
		if evs, err = c.deps.Events.EventsSince(oldest); err != nil {
			return runtime.Result{}, fmt.Errorf("read events: %w", err)
		}
	}

	details := Details{Receivers: []ReceiverStatus{}}
	var errs []error
	var requeue time.Duration
	for _, r := range spec.Receivers {
		rs := st.Receivers[r.Name]
		rst, ch, wait, err := c.deliver(ctx, r, rs, evs)
		changed = changed || ch
		if wait > 0 && (requeue == 0 || wait < requeue) {
			requeue = wait
		}
		details.Receivers = append(details.Receivers, rst)
		if err != nil {
			errs = append(errs, fmt.Errorf("receiver %s: %w", r.Name, err))
		}
	}
	if changed {
		c.save(st)
	}
	c.deps.Status.SetDetails(details)

	err := errors.Join(errs...)
	ready := runtime.Condition{Type: runtime.ConditionReady, Status: runtime.ConditionTrue, Reason: "Delivered",
		Message: fmt.Sprintf("%d receiver(s) up to date", len(spec.Receivers))}
	switch {
	case len(spec.Receivers) == 0:
		ready.Reason, ready.Message = "NoReceivers", "no receivers: add one with `hearthctl apply` (kind Receiver)"
	case err != nil:
		ready = runtime.Condition{Type: runtime.ConditionReady, Status: runtime.ConditionFalse, Reason: "SendFailed", Message: err.Error()}
	case c.deps.DryRun:
		ready.Reason, ready.Message = "DryRun", "dry run: events are matched but not sent"
	}
	c.deps.Status.SetCondition(ready)
	return runtime.Result{RequeueAfter: requeue}, retryable(err)
}

func hasReceiver(s Spec, name string) bool {
	for _, r := range s.Receivers {
		if r.Name == name {
			return true
		}
	}
	return false
}

// retryable keeps a server's retry hint in a joined error.
func retryable(err error) error {
	if err == nil {
		return nil
	}
	var ra interface{ RetryAfter() time.Duration }
	if errors.As(err, &ra) && ra.RetryAfter() > 0 {
		return &sendError{msg: err.Error(), retryAfter: ra.RetryAfter()}
	}
	return err
}

// pick returns the events r should get, after rs.Cursor, oldest first, and
// the newest event time seen.
func (c *controller) pick(r Receiver, rs *receiverState, evs []runtime.Event) ([]runtime.Event, time.Time) {
	m := r.Match
	cursor := rs.Cursor
	var out []runtime.Event
	open := maps.Clone(rs.Open)
	if open == nil {
		open = map[string]bool{}
	}
	for _, e := range evs {
		if !e.Time.After(rs.Cursor) {
			continue
		}
		cursor = maxTime(cursor, e.Time)
		if e.Controller == Name || matchAny(m.ExcludeReasons, e.Reason) {
			continue // never its own events (no loops)
		}
		note := isNotification(e)
		if !note && len(m.Controllers) > 0 && !matchAny(m.Controllers, e.Controller) {
			continue
		}
		switch {
		case note: // `hearthctl notify`: every receiver, every time
		case isRecovery(e) && !m.NoResolved && closeOpen(open, e):
		case matchAny(m.Reasons, e.Reason):
		case matchAny(m.Kinds, string(e.Kind)):
		default:
			continue
		}
		key := e.Controller + "/" + e.Reason
		if last, ok := rs.LastSent[key]; ok && e.Time.Sub(last) < r.RepeatInterval && !isRecovery(e) && !note {
			continue
		}
		if e.Kind == runtime.EventWarning && !note {
			open[openKey(e)] = true
		}
		out = append(out, e)
	}
	return out, cursor
}

// closeOpen closes the open warnings recovery e ends; it reports whether
// there was one (a recovery is sent only when its warning was).
func closeOpen(open map[string]bool, e runtime.Event) bool {
	found := false
	for k := range open {
		if closes(e, k) {
			delete(open, k)
			found = true
		}
	}
	return found
}

// throttle returns how long rs must wait before its next message.
func throttle(r Receiver, rs *receiverState, now time.Time) time.Duration {
	rs.Recent = slices.DeleteFunc(rs.Recent, func(t time.Time) bool { return now.Sub(t) >= time.Hour })
	var wait time.Duration
	if n := len(rs.Recent); n > 0 {
		wait = rs.Recent[n-1].Add(r.MinInterval).Sub(now)
	}
	if len(rs.Recent) >= r.MaxPerHour {
		wait = max(wait, rs.Recent[len(rs.Recent)-r.MaxPerHour].Add(time.Hour).Sub(now))
	}
	return max(wait, 0)
}

func maxTime(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// deliver sends what r has pending as one message, unless the receiver must
// wait (batching, hourly cap): then it returns how long. On success it
// advances the cursor.
func (c *controller) deliver(ctx context.Context, r Receiver, rs *receiverState, evs []runtime.Event) (ReceiverStatus, bool, time.Duration, error) {
	st := ReceiverStatus{Name: r.Name, Type: "webhook", Sent: rs.Sent}
	if r.Telegram != nil {
		st.Type = "telegram"
	}
	for _, t := range rs.LastSent {
		if st.LastSent == nil || t.After(*st.LastSent) {
			tt := t
			st.LastSent = &tt
		}
	}
	todo, cursor := c.pick(r, rs, evs)
	if c.deps.DryRun {
		st.Pending = len(todo)
		st.Ready = true
		return st, false, 0, nil
	}
	now := c.now()
	if len(todo) > 0 {
		if wait := throttle(r, rs, now); wait > 0 {
			next := now.Add(wait)
			st.Pending, st.NextSend, st.Ready, st.Sent = len(todo), &next, true, rs.Sent
			return st, false, wait, nil
		}
		if err := c.send(ctx, r, todo); err != nil {
			st.Pending, st.LastError = len(todo), err.Error()
			c.deps.Log.Warn("notification not sent", "receiver", r.Name, "events", len(todo), "err", err)
			return st, false, 0, err
		}
		rs.Recent = append(rs.Recent, now)
		c.deps.Log.Info("notification sent", "receiver", r.Name, "events", len(todo))
	}
	changed := !cursor.Equal(rs.Cursor) || len(todo) > 0
	rs.Cursor = cursor
	if rs.LastSent == nil {
		rs.LastSent = map[string]time.Time{}
	}
	if rs.Open == nil {
		rs.Open = map[string]bool{}
	}
	for _, e := range todo {
		rs.LastSent[e.Controller+"/"+e.Reason] = e.Time
		switch {
		case isNotification(e):
		case e.Kind == runtime.EventWarning:
			rs.Open[openKey(e)] = true
		case isRecovery(e):
			closeOpen(rs.Open, e)
		}
		t := e.Time
		st.LastSent = &t
	}
	// Forget repeat marks older than a day.
	for k, t := range rs.LastSent {
		if c.now().Sub(t) > 24*time.Hour {
			delete(rs.LastSent, k)
		}
	}
	rs.Sent += len(todo)
	st.Sent, st.Ready = rs.Sent, true
	return st, changed, 0, nil
}

func (c *controller) secret(name string) (string, error) {
	if c.deps.Secrets == nil {
		return "", errors.New("no secrets available")
	}
	b, err := c.deps.Secrets.Get(name)
	if errors.Is(err, secrets.ErrNotFound) {
		return "", fmt.Errorf("secret %s is not stored (hearthctl auth telegram, or auth secret %s)", name, name)
	}
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(b)), nil
}

func (c *controller) send(ctx context.Context, r Receiver, evs []runtime.Event) error {
	switch {
	case r.Telegram != nil:
		tok, err := c.secret(r.Telegram.BotTokenSecretRef)
		if err != nil {
			return err
		}
		tc := telegram.Client{Token: tok, HTTP: c.http}
		// Always one message: a backlog becomes a digest.
		return tc.SendMessage(ctx, r.Telegram.ChatID, telegramText(c.node(), evs), r.Telegram.TopicID, 0)
	case r.Webhook != nil:
		u := r.Webhook.URL
		if r.Webhook.URLSecretRef != "" {
			var err error
			if u, err = c.secret(r.Webhook.URLSecretRef); err != nil {
				return err
			}
			if err := checkURL(u); err != nil {
				return fmt.Errorf("webhook URL in secret %s: %w", r.Webhook.URLSecretRef, err)
			}
		}
		return postWebhook(ctx, c.http, u, c.node(), evs)
	}
	return nil
}

func (c *controller) load() *state {
	st := &state{Receivers: map[string]*receiverState{}}
	if c.deps.StateDir == "" {
		return st
	}
	b, err := os.ReadFile(filepath.Join(c.deps.StateDir, stateFile))
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			c.deps.Log.Warn("ignoring unreadable notifier state", "err", err)
		}
		return st
	}
	if err := jsonc.Unmarshal(b, st); err != nil || st.Receivers == nil {
		c.deps.Log.Warn("ignoring unreadable notifier state", "err", err)
		return &state{Receivers: map[string]*receiverState{}}
	}
	return st
}

func (c *controller) save(st *state) {
	if c.deps.StateDir == "" || c.deps.DryRun {
		return
	}
	b, err := jsonc.Marshal(st, stateHeader)
	if err == nil {
		err = safefs.WriteFileAtomic(filepath.Join(c.deps.StateDir, stateFile), b, 0o600, nil)
	}
	if err != nil {
		c.deps.Log.Warn("saving notifier state failed", "err", err)
	}
}
