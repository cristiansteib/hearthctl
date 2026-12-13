package runtime

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"time"
)

// Sources the manager adds to every controller:
//
//   - resync: periodic level-triggered safety net (see resyncSource);
//   - manual: Manager.Trigger enqueues directly via workQueue.AddNow so it can
//     bypass error backoff and track completion for --wait;
//   - config: a changed spec is handed to the worker, which calls Configure and
//     reconciles right away (also enqueued directly via AddNow).
//
// manual and config are not Source goroutines on purpose: they are synchronous
// with the API/reload call, so they cannot be lost while a source restarts.

// resyncSource enqueues DefaultKey every interval. The manager also requeues
// after every reconcile, so its enqueue func is workQueue.AddIfIdle: it only
// fires if a key somehow has nothing scheduled. interval is re-read every
// period, so spec changes to the resync interval take effect.
type resyncSource struct {
	interval func() time.Duration
}

func (resyncSource) Name() string { return "resync" }

func (s resyncSource) Start(ctx context.Context, enqueue func(Request)) error {
	t := time.NewTimer(s.interval())
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
			enqueue(Request{Key: DefaultKey, Reason: "resync"})
			t.Reset(s.interval())
		}
	}
}

// errSourceExited is reported when a source returns nil before cancellation.
var errSourceExited = errors.New("source exited unexpectedly")

// supervise runs fn until ctx is cancelled, restarting it with exponential
// backoff when it fails, returns early or panics. The backoff resets when a
// run lasted longer than max.
func supervise(ctx context.Context, log *slog.Logger, what string, base, max time.Duration, fn func(context.Context) error) {
	delay := base
	for {
		started := time.Now()
		err := safeCall(log, what, func() error { return fn(ctx) })
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			err = errSourceExited
		}
		if time.Since(started) > max {
			delay = base
		}
		log.Warn("restarting after failure", "source", what, "err", err, "in", delay)
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		delay = min(delay*2, max)
	}
}

// safeCall runs fn, converting a panic into an error (logged with stack).
func safeCall(log *slog.Logger, what string, fn func() error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			log.Error("panic recovered", "in", what, "panic", r, "stack", string(debug.Stack()))
			err = fmt.Errorf("panic in %s: %v", what, r)
		}
	}()
	return fn()
}
