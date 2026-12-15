package runtime

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

// The daemon is the API server: every change it records (an event, a
// controller's status) is published on its bus. Controllers that declare
// Registration.Watches are enqueued from it, and API clients follow it with
// GET /v1/watch (`hearthctl get <kind> --watch`).

// Change types.
const (
	ChangeAdded    = "Added"
	ChangeModified = "Modified"
)

// KindController is the kind of a controller status change.
const KindController = "Controller"

// Change is one object change. Object is the Event itself for KindEvent;
// for KindController it is nil (read the status by Name).
type Change struct {
	Type       string    `json:"type"`
	Kind       string    `json:"kind"`
	Name       string    `json:"name"`
	Controller string    `json:"controller,omitempty"` // who caused it
	Time       time.Time `json:"time"`
	Object     any       `json:"object,omitempty"`
}

// bus fans changes out to subscribers. Subscribers are called synchronously
// and must not block.
type bus struct {
	mu   sync.RWMutex
	next int
	subs map[int]func(Change)
}

func newBus() *bus { return &bus{subs: map[int]func(Change){}} }

// subscribe registers f and returns the function that removes it.
func (b *bus) subscribe(f func(Change)) func() {
	b.mu.Lock()
	defer b.mu.Unlock()
	id := b.next
	b.next++
	b.subs[id] = f
	return func() {
		b.mu.Lock()
		delete(b.subs, id)
		b.mu.Unlock()
	}
}

func (b *bus) publish(c Change) {
	if c.Time.IsZero() {
		c.Time = time.Now()
	}
	b.mu.RLock()
	fs := make([]func(Change), 0, len(b.subs))
	for _, f := range b.subs {
		fs = append(fs, f)
	}
	b.mu.RUnlock()
	for _, f := range fs {
		f(c)
	}
}

// Watch follows every change the daemon records until stop is called. The
// channel is buffered; a subscriber that falls more than 256 changes behind
// gets the channel closed (it should list again and re-watch).
func (m *Manager) Watch() (<-chan Change, func()) {
	ch := make(chan Change, 256)
	var once sync.Once
	var mu sync.Mutex
	closed := false
	var unsub func()
	end := func() {
		once.Do(func() {
			unsub()
			mu.Lock()
			closed = true
			close(ch)
			mu.Unlock()
		})
	}
	unsub = m.book.bus.subscribe(func(c Change) {
		mu.Lock()
		if closed {
			mu.Unlock()
			return
		}
		select {
		case ch <- c:
			mu.Unlock()
		default:
			mu.Unlock()
			go end() // too slow: drop the subscriber
		}
	})
	return ch, end
}

// EventsSince returns events recorded after t, oldest first.
func (m *Manager) EventsSince(t time.Time) ([]Event, error) {
	return m.book.events.since(t), nil
}

// watchSource enqueues the controller on every change of a watched kind
// caused by another controller.
func (m *Manager) watchSource(name string, kinds []string, enqueue func(Request)) func() {
	return m.book.bus.subscribe(func(c Change) {
		if c.Controller == name {
			return // its own changes never wake it (no feedback loops)
		}
		for _, k := range kinds {
			if k == c.Kind {
				enqueue(Request{Key: DefaultKey, Reason: "watch"})
				return
			}
		}
	})
}

// Notifications: messages from people and scripts (`hearthctl notify`) are
// events of the source NotifySource with reason ReasonNotification. The
// notifier sends every one to every receiver, never rate-limited.
const (
	NotifySource       = "hearthctl"
	ReasonNotification = "Notification"
	// MaxNotificationBytes bounds a notification message.
	MaxNotificationBytes = 3500
)

// ErrInvalidNotification is a notification with a bad kind or message.
var ErrInvalidNotification = errors.New("invalid notification")

// Notify records a notification event (it wakes the controllers that watch
// events, the notifier among them) and returns it.
func (m *Manager) Notify(kind EventKind, message string) (Event, error) {
	if kind != EventNormal && kind != EventWarning {
		return Event{}, fmt.Errorf("%w: kind must be Normal or Warning", ErrInvalidNotification)
	}
	if strings.TrimSpace(message) == "" || len(message) > MaxNotificationBytes {
		return Event{}, fmt.Errorf("%w: the message must be 1 to %d bytes", ErrInvalidNotification, MaxNotificationBytes)
	}
	e := Event{Time: time.Now(), Controller: NotifySource, Kind: kind, Reason: ReasonNotification, Message: message}
	m.book.events.add(e)
	m.log.Info("notification", "kind", kind, "bytes", len(message))
	return e, nil
}

// ReasonStarted is the daemon's Normal event when it starts (after a boot,
// an update or a crash): receivers send it by default.
const ReasonStarted = "Started"

// ReasonNotIsolated warns that controller processes could not be isolated
// from the data key at start.
const ReasonNotIsolated = "NotIsolated"

// startedMessage says which version started and, when known, how long the
// daemon was down.
func startedMessage(version string, lastAlive, now time.Time) string {
	if version == "" {
		version = "dev"
	}
	msg := "hearthctl " + version + " started"
	if !lastAlive.IsZero() && now.Sub(lastAlive) > time.Minute {
		msg += fmt.Sprintf(" (down about %s, since %s)", now.Sub(lastAlive).Round(time.Minute), lastAlive.Local().Format("2006-01-02 15:04"))
	}
	return msg
}
