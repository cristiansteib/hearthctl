package runtime

import (
	"context"
	"math"
	"math/rand/v2"
	"sync"
	"time"
)

// queueConfig tunes a workQueue. Zero values are not defaulted; use
// defaultQueueConfig.
type queueConfig struct {
	BaseBackoff time.Duration // first retry delay after an error
	MaxBackoff  time.Duration
	Factor      float64
	Jitter      float64       // ±fraction applied to each backoff (0.2 = ±20%)
	MinInterval time.Duration // minimum spacing between two starts of the same key
}

func defaultQueueConfig() queueConfig {
	return queueConfig{
		BaseBackoff: 5 * time.Second,
		MaxBackoff:  10 * time.Minute,
		Factor:      2,
		Jitter:      0.2,
		MinInterval: time.Second,
	}
}

// workQueue is a per-controller deduplicating, rate-limited, delaying queue,
// loosely modelled on client-go's workqueue:
//
//   - a key is in at most one of: ready, processing(+dirty), and independently
//     may have one delayed timer (the earliest wins);
//   - a key is never handed out while it is being processed; adds during
//     processing mark it dirty and it is re-queued on Done;
//   - Get cancels the key's delayed timer: whoever processes a key is expected
//     to schedule its next run (the manager always does), so stale timers never
//     cause extra reconciles;
//   - Backoff/Forget implement per-key exponential backoff; plain Add respects
//     an active backoff, AddNow (manual trigger) bypasses it.
type workQueue struct {
	cfg queueConfig

	mu         sync.Mutex
	ready      []string
	items      map[string]Request // payload for ready keys
	processing map[string]bool
	dirty      map[string]dirtyEntry
	delayed    map[string]*delayedEntry
	failures   map[string]int
	notBefore  map[string]time.Time
	lastStart  map[string]time.Time
	gets       uint64 // number of items handed out by Get
	shutdown   bool
	signal     chan struct{}
}

type dirtyEntry struct {
	req    Request
	forced bool
}

type delayedEntry struct {
	req   Request
	at    time.Time
	timer *time.Timer
}

func newWorkQueue(cfg queueConfig) *workQueue {
	return &workQueue{
		cfg:        cfg,
		items:      map[string]Request{},
		processing: map[string]bool{},
		dirty:      map[string]dirtyEntry{},
		delayed:    map[string]*delayedEntry{},
		failures:   map[string]int{},
		notBefore:  map[string]time.Time{},
		lastStart:  map[string]time.Time{},
		signal:     make(chan struct{}, 1),
	}
}

// Add enqueues req as soon as backoff and rate limit allow.
func (q *workQueue) Add(req Request) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.add(req, false)
}

// AddNow enqueues req ignoring any active error backoff (rate limit still
// applies). It returns the Get sequence number at the time of the add: the
// reconcile that serves this request is guaranteed to have a sequence > it.
func (q *workQueue) AddNow(req Request) uint64 {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.add(req, true)
	return q.gets
}

// AddIfIdle enqueues req only if the key is not ready, processing or delayed.
// Used by the resync safety net so it never doubles a scheduled requeue.
func (q *workQueue) AddIfIdle(req Request) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if _, ok := q.items[req.Key]; ok || q.processing[req.Key] || q.delayed[req.Key] != nil {
		return
	}
	q.add(req, false)
}

// AddAfter enqueues req after d. If the key already has an earlier delayed
// entry, that one is kept.
func (q *workQueue) AddAfter(req Request, d time.Duration) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.shutdown {
		return
	}
	at := time.Now().Add(d)
	if rl := q.lastStart[req.Key].Add(q.cfg.MinInterval); rl.After(at) {
		at = rl
	}
	q.schedule(req, at)
}

// Get blocks until a key is ready or ctx is done / the queue is shut down.
// The returned seq is a monotonically increasing hand-out number.
func (q *workQueue) Get(ctx context.Context) (req Request, seq uint64, ok bool) {
	for {
		q.mu.Lock()
		if q.shutdown {
			q.mu.Unlock()
			return Request{}, 0, false
		}
		if len(q.ready) > 0 {
			key := q.ready[0]
			q.ready = q.ready[1:]
			req = q.items[key]
			delete(q.items, key)
			q.processing[key] = true
			q.lastStart[key] = time.Now()
			if d := q.delayed[key]; d != nil {
				d.timer.Stop()
				delete(q.delayed, key)
			}
			q.gets++
			seq = q.gets
			if len(q.ready) > 0 {
				q.wake()
			}
			q.mu.Unlock()
			return req, seq, true
		}
		q.mu.Unlock()
		select {
		case <-ctx.Done():
			return Request{}, 0, false
		case <-q.signal:
		}
	}
}

// Done marks key as no longer processing; re-adds it if it was dirtied.
func (q *workQueue) Done(key string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	delete(q.processing, key)
	if d, ok := q.dirty[key]; ok {
		delete(q.dirty, key)
		q.add(d.req, d.forced)
	}
}

// Backoff records a failure for key and returns the delay before the next
// attempt (exponential, capped, jittered). Plain Adds are held until then.
func (q *workQueue) Backoff(key string) time.Duration {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.failures[key]++
	n := q.failures[key]
	d := float64(q.cfg.BaseBackoff) * math.Pow(q.cfg.Factor, float64(n-1))
	if d > float64(q.cfg.MaxBackoff) || math.IsInf(d, 0) {
		d = float64(q.cfg.MaxBackoff)
	}
	if q.cfg.Jitter > 0 {
		d *= 1 + q.cfg.Jitter*(2*rand.Float64()-1)
	}
	delay := time.Duration(d)
	q.notBefore[key] = time.Now().Add(delay)
	return delay
}

// Forget resets the backoff state of key.
func (q *workQueue) Forget(key string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	delete(q.failures, key)
	delete(q.notBefore, key)
}

// Failures returns the current consecutive failure count for key.
func (q *workQueue) Failures(key string) int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.failures[key]
}

// Len returns the number of ready keys.
func (q *workQueue) Len() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.ready)
}

// ShutDown stops all timers and makes Get return false.
func (q *workQueue) ShutDown() {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.shutdown {
		return
	}
	q.shutdown = true
	for k, d := range q.delayed {
		d.timer.Stop()
		delete(q.delayed, k)
	}
	close(q.signal)
}

// add must be called with q.mu held.
func (q *workQueue) add(req Request, forced bool) {
	if q.shutdown {
		return
	}
	if q.processing[req.Key] {
		d, ok := q.dirty[req.Key]
		if !ok {
			d.req = req
		} else {
			d.req.Reason = strongerReason(d.req.Reason, req.Reason)
		}
		d.forced = d.forced || forced
		q.dirty[req.Key] = d
		return
	}
	now := time.Now()
	at := now
	if nb := q.notBefore[req.Key]; !forced && nb.After(at) {
		at = nb
	}
	if rl := q.lastStart[req.Key].Add(q.cfg.MinInterval); rl.After(at) {
		at = rl
	}
	if at.After(now) {
		q.schedule(req, at)
		return
	}
	q.makeReady(req)
}

func (q *workQueue) makeReady(req Request) {
	if old, ok := q.items[req.Key]; ok {
		// Dedupe, but never lose a manual/config request to a weaker one.
		old.Reason = strongerReason(old.Reason, req.Reason)
		q.items[req.Key] = old
		return
	}
	q.items[req.Key] = req
	q.ready = append(q.ready, req.Key)
	q.wake()
}

// schedule sets a delayed entry for req at `at`, keeping an earlier one.
func (q *workQueue) schedule(req Request, at time.Time) {
	if old, ok := q.items[req.Key]; ok {
		old.Reason = strongerReason(old.Reason, req.Reason)
		q.items[req.Key] = old
		return // already ready; it will run sooner
	}
	if d := q.delayed[req.Key]; d != nil {
		req.Reason = strongerReason(req.Reason, d.req.Reason)
		if !d.at.After(at) {
			d.req.Reason = req.Reason
			return
		}
		d.timer.Stop()
	}
	e := &delayedEntry{req: req, at: at}
	e.timer = time.AfterFunc(time.Until(at), func() { q.fire(e) })
	q.delayed[req.Key] = e
}

func (q *workQueue) fire(e *delayedEntry) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.delayed[e.req.Key] != e {
		return // replaced or cancelled
	}
	delete(q.delayed, e.req.Key)
	// The delay was deliberate (requeue/backoff), so don't re-apply backoff.
	q.add(e.req, true)
}

func (q *workQueue) wake() {
	select {
	case q.signal <- struct{}{}:
	default:
	}
}

// strongerReason picks which of two coalesced requests' reasons survives.
// Controllers may verify more when a human asked ("manual") or the spec
// changed ("config"), so those must not be lost to a periodic resync.
func strongerReason(a, b string) string {
	rank := func(r string) int {
		switch r {
		case "manual":
			return 2
		case "config":
			return 1
		}
		return 0
	}
	if rank(b) > rank(a) {
		return b
	}
	return a
}
