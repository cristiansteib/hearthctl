package runtime

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cristiansteib/hearthctl/internal/secrets"
)

const watcherName = "zz-watcher"

// watcherCtrl is an on-demand controller that watches events and reads the
// secret its spec names: it reports what it could read and from which pid.
type watcherCtrl struct {
	deps Deps
	spec struct {
		Secret string `yaml:"secret"`
	}
}

func init() {
	Register(Registration{
		Name: watcherName, Description: "test watcher", Process: ProcessOnDemand, IdleExit: 150 * time.Millisecond,
		Watches: []string{KindEvent},
		Factory: func(d Deps) Controller { return &watcherCtrl{deps: d} },
		Secrets: func(decode func(any) error) ([]string, error) {
			var s struct {
				Secret string `yaml:"secret"`
			}
			err := decode(&s)
			return []string{s.Secret}, err
		},
	})
}

func (*watcherCtrl) Name() string                  { return watcherName }
func (*watcherCtrl) Description() string           { return "test watcher" }
func (*watcherCtrl) Sources() []Source             { return nil }
func (*watcherCtrl) ResyncInterval() time.Duration { return time.Hour }
func (w *watcherCtrl) Configure(decode func(any) error) error {
	return decode(&w.spec)
}

func (w *watcherCtrl) Reconcile(context.Context, Request) (Result, error) {
	d := map[string]any{"pid": os.Getpid()}
	if v, err := w.deps.Secrets.Get(w.spec.Secret); err == nil {
		d["secret"] = string(v)
	} else {
		d["secret"] = "error: " + err.Error()
	}
	if _, err := w.deps.Secrets.Get("other"); err != nil {
		d["other"] = err.Error()
	} else {
		d["other"] = "LEAKED"
	}
	evs, err := w.deps.Events.EventsSince(time.Time{})
	if err != nil {
		return Result{}, err
	}
	n := 0
	for _, e := range evs {
		if e.Controller == fakeName {
			n++
		}
	}
	d["events"] = n
	w.deps.Status.SetDetails(d)
	return Result{}, nil
}

type mapStore struct {
	mu sync.Mutex
	m  map[string]string
}

func (s *mapStore) Get(n string) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if v, ok := s.m[n]; ok {
		return []byte(v), nil
	}
	return nil, secrets.ErrNotFound
}
func (s *mapStore) Put(n string, v []byte) error {
	s.mu.Lock()
	s.m[n] = string(v)
	s.mu.Unlock()
	return nil
}
func (s *mapStore) Delete(string) error               { return nil }
func (s *mapStore) Stat(string) (secrets.Info, error) { return secrets.Info{}, nil }
func (s *mapStore) List() ([]secrets.Info, error)     { return nil, nil }

func TestOnDemandWatcherWithScopedSecrets(t *testing.T) {
	store := &mapStore{m: map[string]string{"mine": "s3cret", "other": "cloudflare"}}
	cfg := fakeCfg(true, "{value: a}") + "  " + watcherName + ":\n    enabled: true\n    spec: {secret: mine}\n"
	e := startManagerOpts(t, cfg, store, testSpawn)
	type det struct {
		PID    int    `json:"pid"`
		Secret string `json:"secret"`
		Other  string `json:"other"`
		Events int    `json:"events"`
	}
	get := func() (det, ControllerStatus) {
		s, _ := e.m.Status(watcherName)
		var d det
		_ = json.Unmarshal(s.Details, &d)
		return d, s
	}
	eventually(t, "first reconcile in a child", func() bool { d, _ := get(); return d.PID != 0 })
	d, _ := get()
	if d.PID == os.Getpid() {
		t.Fatal("ran in the daemon")
	}
	if d.Secret != "s3cret" {
		t.Fatalf("referenced secret: %q", d.Secret)
	}
	if !strings.Contains(d.Other, "not referenced") {
		t.Fatalf("unreferenced secret: %q", d.Other)
	}
	first := d.PID

	// Idle: the process ends, and that is not a restart.
	eventually(t, "idle exit", func() bool {
		_, s := get()
		return s.Process != nil && s.Process.PID == 0
	})
	if _, s := get(); s.Process.Restarts != 0 || hasEventFor(e, watcherName, "ProcessExited") {
		t.Fatalf("idle exit counted as a crash: %+v", s.Process)
	}

	// An event of another controller wakes it in a new process.
	e.m.book.core(fakeName, "").Event(EventWarning, "Something", "happened")
	eventually(t, "woken by the event", func() bool { d, _ := get(); return d.Events >= 1 && d.PID != first })

	// Its own events never wake it.
	before, _ := get()
	e.m.book.core(watcherName, "").Event(EventNormal, "Own", "event")
	time.Sleep(300 * time.Millisecond)
	if after, _ := get(); after.PID != before.PID && after.Events == before.Events {
		t.Fatal("woken by its own event")
	}
}

func hasEventFor(e *testEnv, ctrl, reason string) bool {
	for _, ev := range e.m.Events(ctrl, 0) {
		if ev.Reason == reason {
			return true
		}
	}
	return false
}

func TestWatchFeed(t *testing.T) {
	e := startManager(t, fakeCfg(true, "{value: a}"))
	ch, stop := e.m.Watch()
	defer stop()
	e.m.book.core(fakeName, "").Event(EventWarning, "X", "y")
	deadline := time.After(3 * time.Second)
	for {
		select {
		case c := <-ch:
			if c.Kind == KindEvent && c.Controller == fakeName {
				if ev, ok := c.Object.(Event); !ok || ev.Reason != "X" {
					t.Fatalf("object %+v", c.Object)
				}
				return
			}
		case <-deadline:
			t.Fatal("no event change")
		}
	}
}
