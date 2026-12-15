package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/cristiansteib/hearthctl/internal/jsonc"
	"github.com/cristiansteib/hearthctl/internal/safefs"
)

const (
	eventRingSize = 200
	// failedThreshold is the number of consecutive failures after which a
	// controller's phase becomes Failed instead of Degraded.
	failedThreshold = 5

	reasonReconcileError     = "ReconcileError"
	reasonReconcileSucceeded = "ReconcileSucceeded"
	reasonInvalidSpec        = "InvalidSpec"
	reasonSpecValid          = "SpecValid"
)

// ---- event ring ----

type eventRing struct {
	mu   sync.Mutex
	buf  []Event // len <= size; once full, a circle whose oldest entry is at head
	head int
	size int
	// onAdd, if set, is called after an event is added (outside the lock).
	onAdd func(Event)
}

func newEventRing(size int) *eventRing { return &eventRing{size: size} }

func (r *eventRing) add(e Event) {
	r.mu.Lock()
	if len(r.buf) < r.size {
		r.buf = append(r.buf, e)
	} else {
		r.buf[r.head] = e
		r.head = (r.head + 1) % r.size
	}
	r.mu.Unlock()
	if r.onAdd != nil {
		r.onAdd(e)
	}
}

// since returns the events recorded after t, oldest first.
func (r *eventRing) since(t time.Time) []Event {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := []Event{}
	for i := range r.buf {
		if e := r.at(i); e.Time.After(t) {
			out = append(out, e)
		}
	}
	return out
}

// at returns the i-th oldest event; r.mu must be held.
func (r *eventRing) at(i int) Event { return r.buf[(r.head+i)%len(r.buf)] }

// list returns events newest first, optionally filtered; limit <= 0 = all.
func (r *eventRing) list(controller string, limit int) []Event {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := []Event{}
	for i := len(r.buf) - 1; i >= 0; i-- {
		e := r.at(i)
		if controller != "" && e.Controller != controller {
			continue
		}
		out = append(out, e)
		if limit > 0 && len(out) == limit {
			break
		}
	}
	return out
}

// all returns every event, oldest first.
func (r *eventRing) all() []Event {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]Event, len(r.buf))
	for i := range out {
		out[i] = r.at(i)
	}
	return out
}

func (r *eventRing) load(evs []Event) {
	if len(evs) > r.size {
		evs = evs[len(evs)-r.size:]
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.buf, r.head = slices.Clone(evs), 0
}

// ---- per-controller status core ----

// statusCore holds one controller's status. It implements StatusRecorder and
// backs both the manager's recorders and MemoryStatus. Phase is derived on
// snapshot, never stored.
type statusCore struct {
	mu       sync.Mutex
	st       ControllerStatus
	running  bool            // worker started (manager only)
	specErr  string          // last Configure error, "" when spec is valid
	stable   []byte          // Details without volatile fields (see StableDetailer); nil = same as Details
	touched  map[string]bool // condition types set by the controller during the current reconcile
	warned   bool            // the controller recorded a Warning event during the current reconcile
	events   *eventRing
	log      *slog.Logger
	onChange func()
}

func newStatusCore(name, desc string, events *eventRing, log *slog.Logger, onChange func()) *statusCore {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	if onChange == nil {
		onChange = func() {}
	}
	return &statusCore{
		st:       ControllerStatus{Name: name, Description: desc, Conditions: []Condition{}},
		touched:  map[string]bool{},
		events:   events,
		log:      log,
		onChange: onChange,
	}
}

func (c *statusCore) SetCondition(cond Condition) {
	c.mu.Lock()
	c.touched[cond.Type] = true
	changed := c.setConditionLocked(cond)
	c.mu.Unlock()
	if changed {
		c.onChange()
	}
}

// StableDetailer is optionally implemented by a value passed to SetDetails.
// StableDetails returns the same details without the fields that move on
// every reconcile (observation timestamps and the like): status.jsonc is only
// rewritten when the stable form, a condition, a counter or the events change,
// which keeps an idle daemon from writing to (SD-card) storage.
type StableDetailer interface{ StableDetails() any }

func (c *statusCore) SetDetails(v any) {
	b, err := json.Marshal(v)
	if err != nil {
		c.Event(EventWarning, "DetailsInvalid", "status details not JSON-marshalable: "+err.Error())
		return
	}
	stable := b
	if sd, ok := v.(StableDetailer); ok {
		if sb, err := json.Marshal(sd.StableDetails()); err == nil {
			stable = sb
		}
	}
	c.mu.Lock()
	changed := string(c.stableLocked()) != string(stable)
	c.st.Details, c.stable = b, stable
	c.mu.Unlock()
	if changed {
		c.onChange()
	}
}

func (c *statusCore) Event(kind EventKind, reason, message string) {
	c.mu.Lock()
	name := c.st.Name
	if kind == EventWarning {
		c.warned = true
	}
	c.mu.Unlock()
	c.events.add(Event{Time: time.Now(), Controller: name, Kind: kind, Reason: reason, Message: message})
	lvl := slog.LevelInfo
	if kind == EventWarning {
		lvl = slog.LevelWarn
	}
	c.log.Log(context.Background(), lvl, message, "event", reason, "kind", kind)
	c.onChange()
}

// setConditionLocked upserts by Type; LastTransitionTime only moves when
// Status changes. Reports whether anything changed.
func (c *statusCore) setConditionLocked(cond Condition) bool {
	for i, old := range c.st.Conditions {
		if old.Type != cond.Type {
			continue
		}
		if old.Status == cond.Status {
			cond.LastTransitionTime = old.LastTransitionTime
		} else if cond.LastTransitionTime.IsZero() {
			cond.LastTransitionTime = time.Now()
		}
		if old == cond {
			return false
		}
		c.st.Conditions[i] = cond
		return true
	}
	if cond.LastTransitionTime.IsZero() {
		cond.LastTransitionTime = time.Now()
	}
	c.st.Conditions = append(c.st.Conditions, cond)
	return true
}

func (c *statusCore) condLocked(typ string) *Condition {
	for i := range c.st.Conditions {
		if c.st.Conditions[i].Type == typ {
			return &c.st.Conditions[i]
		}
	}
	return nil
}

func (c *statusCore) stableLocked() []byte {
	if c.stable == nil {
		return c.st.Details
	}
	return c.stable
}

// persisted returns the status as stored in status.jsonc, and the same status
// without the fields that move on every reconcile: the form compared to decide
// whether a write is needed.
func (c *statusCore) persisted() (full, stable ControllerStatus) {
	full = c.snapshot()
	full.NextReconcileTime = nil
	stable = full
	stable.LastReconcileTime, stable.LastSuccessTime = nil, nil
	c.mu.Lock()
	stable.Details = c.stableLocked() // replaced on SetDetails, never mutated
	c.mu.Unlock()
	return full, stable
}

func (c *statusCore) snapshot() ControllerStatus {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.st
	s.Conditions = slices.Clone(c.st.Conditions)
	if s.Conditions == nil {
		s.Conditions = []Condition{}
	}
	s.Details = slices.Clone(c.st.Details)
	s.LastReconcileTime = cloneTime(s.LastReconcileTime)
	s.LastSuccessTime = cloneTime(s.LastSuccessTime)
	s.NextReconcileTime = cloneTime(s.NextReconcileTime)
	s.Phase = c.phaseLocked()
	return s
}

// phaseLocked derives Phase from the status (rules from DESIGN.md).
func (c *statusCore) phaseLocked() Phase {
	st := &c.st
	ready, degraded := c.condLocked(ConditionReady), c.condLocked(ConditionDegraded)
	switch {
	case !st.Enabled:
		return PhaseDisabled
	case c.specErr != "" && !c.running:
		return PhaseFailed
	case st.ConsecutiveFailures >= failedThreshold:
		return PhaseFailed
	case st.ConsecutiveFailures > 0, c.specErr != "":
		return PhaseDegraded
	case degraded != nil && degraded.Status == ConditionTrue:
		return PhaseDegraded
	case ready != nil && ready.Status == ConditionFalse:
		return PhaseDegraded
	case ready != nil && ready.Status == ConditionTrue:
		return PhaseReady
	case st.LastReconcileTime == nil:
		return PhaseStarting
	default:
		return PhaseReady
	}
}

// ---- manager-side bookkeeping ----

func (c *statusCore) setRuntime(enabled, running, dryRun bool) {
	c.mu.Lock()
	changed := c.st.Enabled != enabled || c.running != running || c.st.DryRun != dryRun
	c.st.Enabled, c.running, c.st.DryRun = enabled, running, dryRun
	if !running {
		c.st.NextReconcileTime = nil
	}
	c.mu.Unlock()
	if changed {
		c.onChange()
	}
}

// setSpecError records (err != nil) or clears a Configure failure.
func (c *statusCore) setSpecError(err error) {
	c.mu.Lock()
	prev := c.specErr
	if err != nil {
		c.specErr = err.Error()
		c.setConditionLocked(Condition{Type: ConditionDegraded, Status: ConditionTrue, Reason: reasonInvalidSpec, Message: c.specErr})
	} else {
		c.specErr = ""
		if d := c.condLocked(ConditionDegraded); d != nil && d.Reason == reasonInvalidSpec {
			c.setConditionLocked(Condition{Type: ConditionDegraded, Status: ConditionFalse, Reason: reasonSpecValid})
		}
	}
	now := c.specErr
	c.mu.Unlock()
	if now != prev {
		if now != "" {
			c.Event(EventWarning, reasonInvalidSpec, "spec rejected, keeping previous: "+now)
		} else {
			c.onChange()
		}
	}
}

func (c *statusCore) beginReconcile() {
	c.mu.Lock()
	clear(c.touched)
	c.warned = false
	c.mu.Unlock()
}

func (c *statusCore) recordSuccess(next time.Time) {
	now := time.Now()
	c.mu.Lock()
	recovered := c.st.ConsecutiveFailures > 0
	c.st.ConsecutiveFailures = 0
	c.st.LastError = ""
	c.st.LastReconcileTime, c.st.LastSuccessTime, c.st.NextReconcileTime = &now, &now, &next
	if !c.touched[ConditionReady] {
		c.setConditionLocked(Condition{Type: ConditionReady, Status: ConditionTrue, Reason: reasonReconcileSucceeded})
	}
	if d := c.condLocked(ConditionDegraded); !c.touched[ConditionDegraded] && d != nil &&
		d.Status == ConditionTrue && d.Reason == reasonReconcileError {
		c.setConditionLocked(Condition{Type: ConditionDegraded, Status: ConditionFalse, Reason: reasonReconcileSucceeded})
	}
	c.mu.Unlock()
	if recovered {
		c.Event(EventNormal, "Recovered", "reconcile succeeded again")
	} else {
		c.onChange()
	}
}

func (c *statusCore) recordFailure(err error, next time.Time) {
	now := time.Now()
	msg := err.Error()
	c.mu.Lock()
	c.st.ConsecutiveFailures++
	n := c.st.ConsecutiveFailures
	changedMsg := c.st.LastError != msg
	c.st.LastError = msg
	c.st.LastReconcileTime, c.st.NextReconcileTime = &now, &next
	warned := c.warned // controller already explained the failure with its own Warning event
	// Keep a Degraded condition the controller set itself this run (it has a
	// more specific reason); otherwise report the generic error.
	if !c.touched[ConditionDegraded] {
		c.setConditionLocked(Condition{Type: ConditionDegraded, Status: ConditionTrue, Reason: reasonReconcileError, Message: msg})
	}
	c.mu.Unlock()
	// Avoid flooding the ring under persistent failure: only on first failure,
	// on a new error, and when crossing into Failed.
	switch {
	case (n == 1 || changedMsg) && warned:
		c.onChange() // duplicate of the controller's own Warning: suppress ReconcileFailed
	case n == 1 || changedMsg:
		c.Event(EventWarning, "ReconcileFailed", msg)
	case n == failedThreshold:
		c.Event(EventWarning, "Failed", "reconcile failed "+strconv.Itoa(n)+" times in a row: "+msg)
	default:
		c.onChange()
	}
}

func cloneTime(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	v := *t
	return &v
}

// ---- MemoryStatus ----

// MemoryStatus is an in-memory StatusRecorder for in-process use (e.g.
// `hearthctl check`). Nothing is persisted.
type MemoryStatus struct {
	core   *statusCore
	events *eventRing
}

var _ StatusRecorder = (*MemoryStatus)(nil)

func NewMemoryStatus(name, description string) *MemoryStatus {
	ev := newEventRing(eventRingSize)
	c := newStatusCore(name, description, ev, nil, nil)
	c.st.Enabled, c.running = true, true
	return &MemoryStatus{core: c, events: ev}
}

func (s *MemoryStatus) SetCondition(c Condition) { s.core.SetCondition(c) }
func (s *MemoryStatus) SetDetails(v any)         { s.core.SetDetails(v) }
func (s *MemoryStatus) Event(kind EventKind, reason, message string) {
	s.core.Event(kind, reason, message)
}

// Snapshot returns a deep copy of the current status. Phase is derived from
// the conditions (Starting until the controller sets Ready).
func (s *MemoryStatus) Snapshot() ControllerStatus { return s.core.snapshot() }

// Events returns recorded events, newest first.
func (s *MemoryStatus) Events() []Event { return s.events.list("", 0) }

// NopStatus is a StatusRecorder that discards everything.
type NopStatus struct{}

var _ StatusRecorder = NopStatus{}

func (NopStatus) SetCondition(Condition)          {}
func (NopStatus) SetDetails(any)                  {}
func (NopStatus) Event(EventKind, string, string) {}

// ---- persistence ----

type statusFile struct {
	Controllers map[string]ControllerStatus `json:"controllers"`
	Events      []Event                     `json:"events"`
}

// statusHeader is the leading comment of status.jsonc.
const statusHeader = "hearthctl daemon status: controller conditions, details and recent events.\n" +
	"Written by the hearthctl daemon, which rewrites this file; edits are lost. Safe to delete."

// statusBook owns all controller status cores plus the shared event ring and
// persists them (debounced, atomic, JSONC) to <state>/status.jsonc.
type statusBook struct {
	path   string
	log    *slog.Logger
	events *eventRing
	bus    *bus
	dirty  chan struct{}

	mu    sync.Mutex
	cores map[string]*statusCore
	saved map[string]ControllerStatus // loaded from disk, applied on core creation

	wmu      sync.Mutex
	lastData []byte // last written file
	lastKey  []byte // its stable form (see flush)
}

func newStatusBook(path string, log *slog.Logger) *statusBook {
	b := &statusBook{
		path:   path,
		log:    log,
		events: newEventRing(eventRingSize),
		bus:    newBus(),
		dirty:  make(chan struct{}, 1),
		cores:  map[string]*statusCore{},
		saved:  map[string]ControllerStatus{},
	}
	b.events.onAdd = func(e Event) {
		b.bus.publish(Change{Type: ChangeAdded, Kind: KindEvent, Name: e.Controller + "." + strconv.FormatInt(e.Time.UnixNano(), 10),
			Controller: e.Controller, Time: e.Time, Object: e})
	}
	return b
}

func (b *statusBook) core(name, desc string) *statusCore {
	b.mu.Lock()
	defer b.mu.Unlock()
	if c, ok := b.cores[name]; ok {
		return c
	}
	c := newStatusCore(name, desc, b.events, b.log.With("controller", name), func() {
		b.markDirty()
		b.bus.publish(Change{Type: ChangeModified, Kind: KindController, Name: name, Controller: name})
	})
	if s, ok := b.saved[name]; ok {
		c.st.Conditions = s.Conditions
		if c.st.Conditions == nil {
			c.st.Conditions = []Condition{}
		}
		c.st.Details = s.Details
		c.st.LastReconcileTime = s.LastReconcileTime
		c.st.LastSuccessTime = s.LastSuccessTime
		c.st.LastError = s.LastError
		c.st.ConsecutiveFailures = s.ConsecutiveFailures
	}
	b.cores[name] = c
	return c
}

// load reads status.jsonc; must be called before cores are created.
func (b *statusBook) load() error {
	data, err := os.ReadFile(b.path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var f statusFile
	if err := jsonc.Unmarshal(data, &f); err != nil {
		return err
	}
	b.mu.Lock()
	if f.Controllers != nil {
		b.saved = f.Controllers
	}
	b.mu.Unlock()
	b.events.load(f.Events)
	return nil
}

func (b *statusBook) markDirty() {
	select {
	case b.dirty <- struct{}{}:
	default:
	}
}

// persist writes on change, at most once per debounce, and flushes on exit.
func (b *statusBook) persist(ctx context.Context, debounce time.Duration) {
	t := time.NewTimer(debounce)
	t.Stop()
	for {
		select {
		case <-ctx.Done():
			b.flushLogged(true)
			return
		case <-b.dirty:
		}
		t.Reset(debounce)
		select {
		case <-ctx.Done():
			t.Stop()
		case <-t.C:
		}
		b.flushLogged(ctx.Err() != nil)
	}
}

func (b *statusBook) flushLogged(final bool) {
	if err := b.flush(final); err != nil {
		b.log.Warn("persist status failed", "path", b.path, "err", err)
	}
}

// flush writes status.jsonc unless nothing worth keeping changed since the
// last write: the reconcile timestamps and volatile details (StableDetailer)
// alone do not cause a write, except on the final flush at shutdown.
func (b *statusBook) flush(final bool) error {
	b.mu.Lock()
	f := statusFile{Controllers: make(map[string]ControllerStatus, len(b.cores)), Events: b.events.all()}
	k := statusFile{Controllers: make(map[string]ControllerStatus, len(b.cores)), Events: f.Events}
	for name, c := range b.cores {
		f.Controllers[name], k.Controllers[name] = c.persisted()
	}
	b.mu.Unlock()
	data, err := jsonc.Marshal(f, statusHeader)
	if err != nil {
		return err
	}
	key, err := json.Marshal(k)
	if err != nil {
		return err
	}
	b.wmu.Lock()
	defer b.wmu.Unlock()
	if bytes.Equal(data, b.lastData) || (!final && bytes.Equal(key, b.lastKey)) {
		return nil
	}
	if err := safefs.WriteFileAtomic(b.path, data, 0o600, nil); err != nil {
		return err
	}
	b.lastData, b.lastKey = data, key
	return nil
}
