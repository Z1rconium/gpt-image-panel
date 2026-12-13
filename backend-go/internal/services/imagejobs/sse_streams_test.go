package imagejobs

import (
	"context"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/observability"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/generation"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/ssefeed"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/coordination"
	ijstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/imagejobs"
)

// countingSSEWriter accepts frames instantly and counts them.
type countingSSEWriter struct {
	mu     sync.Mutex
	frames int
}

func (w *countingSSEWriter) Header() http.Header { return http.Header{} }
func (w *countingSSEWriter) WriteHeader(int)     {}
func (w *countingSSEWriter) Flush()              {}

func (w *countingSSEWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	w.frames++
	w.mu.Unlock()
	return len(p), nil
}

func (w *countingSSEWriter) count() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.frames
}

// stalledSSEWriter blocks its first write until released and then fails it,
// emulating a client that stopped reading until the write deadline fires.
type stalledSSEWriter struct {
	started      atomic.Bool
	release      chan struct{}
	deadlineSets atomic.Int32
}

func (w *stalledSSEWriter) Header() http.Header { return http.Header{} }
func (w *stalledSSEWriter) WriteHeader(int)     {}
func (w *stalledSSEWriter) Flush()              {}

func (w *stalledSSEWriter) SetWriteDeadline(time.Time) error {
	w.deadlineSets.Add(1)
	return nil
}

func (w *stalledSSEWriter) Write(p []byte) (int, error) {
	if w.started.CompareAndSwap(false, true) {
		<-w.release
	}
	return 0, os.ErrDeadlineExceeded
}

func waitForWriterFrames(t *testing.T, w *countingSSEWriter, want int, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for w.count() < want {
		if time.Now().After(deadline) {
			t.Fatalf("stream writer produced %d/%d frames", w.count(), want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestGenerateJobFeedBatchReadEventSemantics pins the batched detail-read
// wiring end to end: the job feed's poller resolves changed keys through the
// GetGenerateJobsByIDs batch path, keeps terminal states intact, and closes
// subscribers of vanished rows with a Missing frame.
func TestGenerateJobFeedBatchReadEventSemantics(t *testing.T) {
	t.Parallel()
	svc, _, _, _ := newTestImageJobsService(t, nil)

	ctx := context.Background()
	now := time.Now().UTC().Format("2006-01-02T15:04:05Z")
	op := "generation"
	n := 1
	for id, status := range map[string]string{
		"j-batch-running": "running",
		"j-batch-done":    "success",
	} {
		if _, _, err := svc.store.UpsertGenerateJobGuarded(ctx, &ijstore.JobRecord{
			JobID: id, Status: status, Operation: &op, N: &n, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatalf("upsert %s: %v", id, err)
		}
	}

	jf, _ := svc.ensureSSEFeeds()
	if jf == nil {
		t.Fatal("job feed not wired")
	}
	chDone, unsubDone := jf.Subscribe(ctx, "j-batch-done")
	defer unsubDone()
	chRunning, unsubRunning := jf.Subscribe(ctx, "j-batch-running")
	defer unsubRunning()
	chMissing, unsubMissing := jf.Subscribe(ctx, "j-batch-missing")
	defer unsubMissing()

	// The poller resolves each changed key through the batch path: terminal
	// states stay intact and the vanished row closes its subscriber with a
	// Missing frame (missing-entry semantics preserved).
	waitForJobEvent(t, chDone, "j-batch-done", "success", 5*time.Second)
	waitForJobEvent(t, chRunning, "j-batch-running", "running", 5*time.Second)
	waitForMissingEvent(t, chMissing, 5*time.Second)
}

func waitForJobEvent(t *testing.T, ch chan ssefeed.Event, jobID, wantStatus string, timeout time.Duration) {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case ev := <-ch:
			if ev.Missing {
				continue
			}
			st, ok := ev.Data.(generation.GenerateJobStatus)
			if !ok || st.JobID != jobID || st.Status != wantStatus {
				continue
			}
			return
		case <-deadline:
			t.Fatalf("timed out waiting for %s (%s) event", jobID, wantStatus)
		}
	}
}

func waitForMissingEvent(t *testing.T, ch chan ssefeed.Event, timeout time.Duration) {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case ev := <-ch:
			if ev.Missing {
				return
			}
		case <-deadline:
			t.Fatal("timed out waiting for missing frame")
		}
	}
}

// TestStreamGenerateJobsKeepsSlotRenewedUnderContinuousFrames reproduces the
// lease starvation repro against the real stream loop: sub-second frames keep
// the loop busy so the idle heartbeat never fires, and the slot lease (60s,
// renewal due every 30s) must still be renewed by absolute-deadline checks on
// the activity path.
func TestStreamGenerateJobsKeepsSlotRenewedUnderContinuousFrames(t *testing.T) {
	t.Parallel()
	svc, database, cfgStore, _ := newTestImageJobsService(t, nil)

	// Swap in a fake-clock limiter so 70s of lease time pass without sleeps.
	var baseMs atomic.Int64
	origin := time.Now().UTC().Add(-time.Hour)
	nowFn := func() time.Time { return origin.Add(time.Duration(baseMs.Load()) * time.Millisecond) }
	lim := ssefeed.NewLimiter(
		cfgStore,
		coordination.NewStore(database),
		observability.NewMetricsStore(64),
		ssefeed.WithLimiterClock(nowFn),
	)
	svc.sseLimiter = lim

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	w := &countingSSEWriter{}
	done := make(chan error, 1)
	go func() { done <- svc.StreamGenerateJobs(ctx, "198.51.100.30", w) }()

	waitForWriterFrames(t, w, 1, 3*time.Second)

	_, lf := svc.ensureSSEFeeds()
	status := generation.GenerateJobStatus{
		GenerateJobResponse: generation.GenerateJobResponse{JobID: "busy-job", Status: "running"},
	}
	const frames = 700 // 700 x 100ms = 70s simulated, more than twice the lease
	// Pace the publishes below the stream's per-frame cost so the bounded
	// subscriber channel never fills and no frame is dropped; the list
	// poller's digest-duplicate "jobs" frames are skipped by the stream.
	for i := 0; i < frames; i++ {
		baseMs.Add(100)
		lf.Publish("all", ssefeed.Event{Event: "job", Data: status})
		time.Sleep(2 * time.Millisecond)
	}
	waitForWriterFrames(t, w, frames+1, 10*time.Second)

	select {
	case err := <-done:
		t.Fatalf("stream stopped during continuous frames: %v", err)
	default:
	}
	coord := coordination.NewStore(database)
	if cnt, err := coord.CountActiveSSESlots(context.Background(), "198.51.100.30", nowFn()); err != nil || cnt != 1 {
		t.Fatalf("slot not renewed across 70s of frames: cnt=%d err=%v", cnt, err)
	}
}

// TestStreamGenerateJobsSlowClientDoesNotBreakOthersAndIsReaped checks the
// slow-client path: a wedged frame write must not stall the healthy
// subscriber, and once the write fails the wedged stream tears down and
// releases its SSE slot.
func TestStreamGenerateJobsSlowClientDoesNotBreakOthersAndIsReaped(t *testing.T) {
	t.Parallel()
	svc, database, cfgStore, _ := newTestImageJobsService(t, nil)
	// The test harness leaves the SSE limiter unset (app wiring provides it);
	// both streams need real slots to acquire and release.
	svc.sseLimiter = ssefeed.NewLimiter(
		cfgStore,
		coordination.NewStore(database),
		observability.NewMetricsStore(64),
	)

	good := &countingSSEWriter{}
	bad := &stalledSSEWriter{release: make(chan struct{})}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	doneGood := make(chan error, 1)
	go func() { doneGood <- svc.StreamGenerateJobs(ctx, "203.0.113.20", good) }()
	waitForWriterFrames(t, good, 1, 3*time.Second)

	doneBad := make(chan error, 1)
	go func() { doneBad <- svc.StreamGenerateJobs(ctx, "203.0.113.21", bad) }()

	deadline := time.Now().Add(3 * time.Second)
	for !bad.started.Load() {
		if time.Now().After(deadline) {
			t.Fatal("slow client never reached its first frame write")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// While the slow client is wedged inside its write, the healthy subscriber
	// on the same feed keeps receiving frames.
	_, lf := svc.ensureSSEFeeds()
	status := generation.GenerateJobStatus{
		GenerateJobResponse: generation.GenerateJobResponse{JobID: "j-slow", Status: "running"},
	}
	for i := 0; i < 5; i++ {
		lf.Publish("all", ssefeed.Event{Event: "job", Data: status})
	}
	waitForWriterFrames(t, good, 6, 5*time.Second)
	if bad.deadlineSets.Load() == 0 {
		t.Fatal("frame write deadline was never installed for the slow client")
	}

	// Release the wedged write: it fails, the slow stream tears down and its
	// slot is released while the healthy stream's slot stays alive.
	close(bad.release)
	coord := coordination.NewStore(database)
	deadline = time.Now().Add(5 * time.Second)
	for {
		cnt, err := coord.CountActiveSSESlots(context.Background(), "203.0.113.21", time.Now().UTC())
		if err == nil && cnt == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("slow client slot never reaped: cnt=%d err=%v", cnt, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if cnt, err := coord.CountActiveSSESlots(context.Background(), "203.0.113.20", time.Now().UTC()); err != nil || cnt != 1 {
		t.Fatalf("healthy stream slot lost: cnt=%d err=%v", cnt, err)
	}

	cancel()
	select {
	case err := <-doneBad:
		if err != nil {
			t.Fatalf("slow stream returned error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("slow stream did not return after write failure")
	}
	select {
	case <-doneGood:
	case <-time.After(5 * time.Second):
		t.Fatal("healthy stream did not stop after cancel")
	}
}
