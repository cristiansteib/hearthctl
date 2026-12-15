package runtime

import (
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
