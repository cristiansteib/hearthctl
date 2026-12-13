package runtime

import (
	"context"
	"testing"
	"time"
)

func testQueue() *workQueue {
	return newWorkQueue(queueConfig{BaseBackoff: 20 * time.Millisecond, MaxBackoff: 100 * time.Millisecond, Factor: 2})
}

func getWithin(t *testing.T, q *workQueue, d time.Duration) (Request, bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	r, _, ok := q.Get(ctx)
	return r, ok
}

func TestQueueDedupe(t *testing.T) {
	q := testQueue()
	q.Add(Request{Key: "a", Reason: "first"})
	q.Add(Request{Key: "a", Reason: "second"})
	q.Add(Request{Key: "b"})
	if q.Len() != 2 {
		t.Fatalf("len = %d, want 2", q.Len())
	}
	r, _ := getWithin(t, q, time.Second)
	if r.Key != "a" || r.Reason != "first" {
		t.Fatalf("got %+v", r)
	}
}

func TestQueueNoConcurrentSameKey(t *testing.T) {
	q := testQueue()
	q.Add(Request{Key: "a"})
	r, _ := getWithin(t, q, time.Second)
	q.Add(Request{Key: "a"}) // while processing -> dirty
	if _, ok := getWithin(t, q, 50*time.Millisecond); ok {
		t.Fatal("key handed out while still processing")
	}
	q.Done(r.Key)
	if r, ok := getWithin(t, q, time.Second); !ok || r.Key != "a" {
		t.Fatal("dirty key not re-queued after Done")
	}
}

func TestQueueAddAfter(t *testing.T) {
	q := testQueue()
	q.AddAfter(Request{Key: "a"}, 80*time.Millisecond)
	q.AddAfter(Request{Key: "a"}, 10*time.Second) // later one must not replace earlier
	if _, ok := getWithin(t, q, 30*time.Millisecond); ok {
		t.Fatal("delayed item available too early")
	}
	if _, ok := getWithin(t, q, time.Second); !ok {
		t.Fatal("delayed item never became ready")
	}
}

func TestQueueGetCancelsStaleTimer(t *testing.T) {
	q := testQueue()
	q.AddAfter(Request{Key: "a"}, 60*time.Millisecond)
	q.Add(Request{Key: "a"})
	r, _ := getWithin(t, q, time.Second)
	q.Done(r.Key)
	if _, ok := getWithin(t, q, 120*time.Millisecond); ok {
		t.Fatal("stale delayed entry fired after key was processed")
	}
}

func TestQueueBackoffGrowthAndReset(t *testing.T) {
	q := testQueue()
	want := []time.Duration{20, 40, 80, 100, 100}
	for i, w := range want {
		if d := q.Backoff("a"); d != w*time.Millisecond {
			t.Fatalf("backoff #%d = %v, want %v", i+1, d, w*time.Millisecond)
		}
	}
	// Plain Add is held by the active backoff, AddNow bypasses it.
	q.Add(Request{Key: "a"})
	if _, ok := getWithin(t, q, 30*time.Millisecond); ok {
		t.Fatal("Add bypassed backoff")
	}
	q.AddNow(Request{Key: "a"})
	if _, ok := getWithin(t, q, 30*time.Millisecond); !ok {
		t.Fatal("AddNow did not bypass backoff")
	}
	q.Forget("a")
	if q.Failures("a") != 0 {
		t.Fatal("Forget did not reset failures")
	}
	if d := q.Backoff("a"); d != 20*time.Millisecond {
		t.Fatalf("after reset backoff = %v", d)
	}
}

func TestQueueJitterBounds(t *testing.T) {
	q := newWorkQueue(queueConfig{BaseBackoff: 100 * time.Millisecond, MaxBackoff: time.Second, Factor: 2, Jitter: 0.2})
	for range 50 {
		q.Forget("a")
		if d := q.Backoff("a"); d < 80*time.Millisecond || d > 120*time.Millisecond {
			t.Fatalf("jittered backoff %v out of ±20%%", d)
		}
	}
}

func TestQueueMinInterval(t *testing.T) {
	q := newWorkQueue(queueConfig{BaseBackoff: time.Millisecond, MaxBackoff: time.Millisecond, Factor: 2, MinInterval: 80 * time.Millisecond})
	q.Add(Request{Key: "a"})
	r, _ := getWithin(t, q, time.Second)
	q.Done(r.Key)
	q.AddNow(Request{Key: "a"})
	if _, ok := getWithin(t, q, 30*time.Millisecond); ok {
		t.Fatal("rate limit not applied")
	}
	if _, ok := getWithin(t, q, time.Second); !ok {
		t.Fatal("rate-limited item never ran")
	}
}

func TestQueueShutDown(t *testing.T) {
	q := testQueue()
	done := make(chan bool)
	go func() { _, _, ok := q.Get(context.Background()); done <- ok }()
	time.Sleep(10 * time.Millisecond)
	q.ShutDown()
	q.ShutDown() // idempotent
	if <-done {
		t.Fatal("Get returned ok after ShutDown")
	}
}
