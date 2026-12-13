package ssefeed

import (
	"context"
	"errors"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// waitForEvent drains non-matching frames until one matches or the deadline hits.
func waitForEvent(t *testing.T, ch chan Event, timeout time.Duration, match func(Event) bool) Event {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case ev := <-ch:
			if match(ev) {
				return ev
			}
		case <-deadline:
			t.Fatal("timed out waiting for matching SSE event")
		}
	}
}

func jobIDOf(ev Event) string {
	data, ok := ev.Data.(map[string]any)
	if !ok {
		return ""
	}
	id, _ := data["job_id"].(string)
	return id
}

// TestKeyedFeedDetailReadFailureRetriesPerKey covers the detail-read failure
// repro: after the edge versions were read successfully, a failed readEvent
// used to replace the processed versions wholesale, so a key whose edge version
// never changed again (typically a terminal job) was never retried. The fixed
// feed keeps the previous processed value per key, retries the same version
// after a bounded backoff, and other keys keep flowing meanwhile.
func TestKeyedFeedDetailReadFailureRetriesPerKey(t *testing.T) {
	t.Parallel()
	cfgStore, _, m, cleanup := openSSETestDB(t, nil)
	defer cleanup()

	var failJob1 atomic.Int32
	feed := NewKeyedFeed(
		"test",
		cfgStore,
		m,
		nil,
		"",
		15*time.Millisecond,
		func(ctx context.Context, keys []string) (map[string]string, error) {
			// The edge version stays fixed: the repro had a terminal job whose
			// edge version never changed again after the failed detail read.
			out := make(map[string]string, len(keys))
			for _, k := range keys {
				out[k] = "edge-v1"
			}
			return out, nil
		},
		func(ctx context.Context, key string) (Event, error) {
			if key == "job-1" && failJob1.Add(1) <= 2 {
				return Event{}, errors.New("detail read failed")
			}
			return Event{Event: "job", Data: map[string]any{"job_id": key, "status": "success"}}, nil
		},
	)
	// Bounded per-key backoff for the test: the retried terminal state must
	// arrive within two valid retry opportunities.
	feed.keyRetryBase = 5 * time.Millisecond
	feed.keyRetryMax = 10 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch1, unsub1 := feed.Subscribe(ctx, "job-1")
	defer unsub1()
	ch2, unsub2 := feed.Subscribe(ctx, "job-2")
	defer unsub2()

	// The healthy key must not be blocked by job-1's failing detail reads.
	ev2 := waitForEvent(t, ch2, 3*time.Second, func(ev Event) bool {
		return !ev.Missing && jobIDOf(ev) == "job-2"
	})
	if status, _ := ev2.Data.(map[string]any)["status"].(string); status != "success" {
		t.Fatalf("unexpected job-2 status: %v", ev2.Data)
	}

	// The failed key retries the same (fixed) edge version and delivers the
	// terminal state.
	ev1 := waitForEvent(t, ch1, 5*time.Second, func(ev Event) bool {
		return !ev.Missing && jobIDOf(ev) == "job-1"
	})
	if status, _ := ev1.Data.(map[string]any)["status"].(string); status != "success" {
		t.Fatalf("unexpected job-1 status: %v", ev1.Data)
	}
	if got := failJob1.Load(); got < 2 {
		t.Fatalf("expected at least two failed attempts before the retry, got %d", got)
	}
}

// atomicStr is a small mutex-guarded string for test-side edge mutation.
type atomicStr struct {
	mu sync.Mutex
	v  string
}

func (s *atomicStr) Set(v string) { s.mu.Lock(); s.v = v; s.mu.Unlock() }

func (s *atomicStr) Get() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.v
}

// TestKeyedFeedBatchDetailReadsAndMissingSemantics checks the batched
// detail-read path: keys changed in the same round are fetched in one call,
// a failed batch keeps every key's processed version and retries, and an
// absent entry still publishes the Missing close frame.
func TestKeyedFeedBatchDetailReadsAndMissingSemantics(t *testing.T) {
	t.Parallel()
	cfgStore, _, m, cleanup := openSSETestDB(t, nil)
	defer cleanup()

	edge1 := atomicStr{}
	edge2 := atomicStr{}
	edge1.Set("edge-v1")
	edge2.Set("edge-v1")
	omitJob2 := atomic.Bool{}
	failFirstBatch := atomic.Bool{}
	failFirstBatch.Store(true)

	var batchMu sync.Mutex
	var batchCalls [][]string

	feed := NewKeyedFeed(
		"test",
		cfgStore,
		m,
		nil,
		"",
		15*time.Millisecond,
		func(ctx context.Context, keys []string) (map[string]string, error) {
			out := make(map[string]string, len(keys))
			for _, k := range keys {
				if k == "job-2" {
					out[k] = edge2.Get()
				} else {
					out[k] = edge1.Get()
				}
			}
			return out, nil
		},
		func(ctx context.Context, key string) (Event, error) {
			return Event{}, errors.New("per-key read must not be used while batching is wired")
		},
		WithBatchReadEvents(func(ctx context.Context, keys []string) (map[string]Event, error) {
			batchMu.Lock()
			cp := append([]string(nil), keys...)
			sort.Strings(cp)
			batchCalls = append(batchCalls, cp)
			batchMu.Unlock()
			if failFirstBatch.Swap(false) {
				return nil, errors.New("batch detail read failed")
			}
			out := make(map[string]Event, len(keys))
			for _, k := range keys {
				if k == "job-2" && omitJob2.Load() {
					continue // absent entry -> Missing close frame
				}
				out[k] = Event{Event: "job", Data: map[string]any{"job_id": k, "status": "success"}}
			}
			return out, nil
		}),
	)
	feed.keyRetryBase = 5 * time.Millisecond
	feed.keyRetryMax = 10 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch1, unsub1 := feed.Subscribe(ctx, "job-1")
	defer unsub1()
	ch2, unsub2 := feed.Subscribe(ctx, "job-2")
	defer unsub2()

	waitForEvent(t, ch1, 5*time.Second, func(ev Event) bool {
		return !ev.Missing && jobIDOf(ev) == "job-1"
	})
	waitForEvent(t, ch2, 5*time.Second, func(ev Event) bool {
		return !ev.Missing && jobIDOf(ev) == "job-2"
	})

	batchMu.Lock()
	merged := false
	for _, call := range batchCalls {
		if len(call) == 2 {
			merged = true
		}
	}
	batchMu.Unlock()
	if !merged {
		t.Fatalf("expected one batched call covering both changed keys, got %v", batchCalls)
	}

	// job-2's edge version changes but the batch result omits it: the
	// subscriber must receive the Missing close frame (missing-entry
	// semantics preserved), and job-1 stays silent.
	omitJob2.Store(true)
	edge2.Set("edge-v2")
	waitForEvent(t, ch2, 5*time.Second, func(ev Event) bool { return ev.Missing })
}

// TestKeyedFeedLastUnsubscribeNewSubscribeRaceBarrier forces the poller-exit
// interleave: the new subscribe lands while the poller holds f.mu inside its
// final exit check. The poller must clear the running flag in that same
// critical section, so the subscribe starts a fresh poller instead of waiting
// on the dying one forever.
func TestKeyedFeedLastUnsubscribeNewSubscribeRaceBarrier(t *testing.T) {
	t.Parallel()
	cfgStore, _, m, cleanup := openSSETestDB(t, nil)
	defer cleanup()

	var round atomic.Int64
	feed := NewKeyedFeed(
		"test",
		cfgStore,
		m,
		nil,
		"",
		10*time.Millisecond,
		func(ctx context.Context, keys []string) (map[string]string, error) {
			// Ever-changing edges keep the poller hot (base interval) so the
			// barrier fires promptly after the last unsubscribe.
			out := make(map[string]string, len(keys))
			for _, k := range keys {
				out[k] = "edge-" + strconv.FormatInt(round.Add(1), 10)
			}
			return out, nil
		},
		func(ctx context.Context, key string) (Event, error) {
			return Event{Event: "job", Data: "terminal-state"}, nil
		},
	)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var armed atomic.Bool
	fired := make(chan struct{}, 1)
	type subResult struct {
		ch    chan Event
		unsub func()
	}
	subDone := make(chan subResult, 1)

	feed.pollerExitHook = func() {
		// Invoked with f.mu held at the poller's exit check. Fire once after
		// the last unsubscribe and park the new subscribe on f.mu to force
		// the interleave the old deferred clear lost.
		if !armed.Swap(false) {
			return
		}
		go func() {
			ch, unsub := feed.Subscribe(ctx, "job-1")
			subDone <- subResult{ch: ch, unsub: unsub}
		}()
		// Give the spawned Subscribe time to block on f.mu before returning.
		time.Sleep(200 * time.Millisecond)
		fired <- struct{}{}
	}

	chA, unsubA := feed.Subscribe(ctx, "job-1")
	waitForEvent(t, chA, 3*time.Second, func(ev Event) bool { return !ev.Missing })

	armed.Store(true)
	unsubA() // last unsubscribe; the poller's next exit check hits the barrier

	<-fired
	sub := <-subDone

	waitForEvent(t, sub.ch, 5*time.Second, func(e Event) bool {
		return !e.Missing && e.Data == "terminal-state"
	})

	// Both pollers must have exited cleanly once every subscriber is gone.
	sub.unsub()
	done := make(chan struct{})
	go func() { feed.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("pollers did not exit")
	}
}
