package galleryjobs

import (
	"context"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/utils"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/ssefeed"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/coordination"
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

// TestStreamJobSSEKeepsSlotRenewedUnderContinuousFrames reproduces the lease
// starvation repro against the real gallery stream loop: sub-second job frames
// keep the loop busy so the idle heartbeat never fires, and the SSE slot lease
// (60s, renewal due every 30s) must still be renewed by absolute-deadline
// checks on the activity path.
func TestStreamJobSSEKeepsSlotRenewedUnderContinuousFrames(t *testing.T) {
	t.Parallel()
	harnessSvc, cfgStore, _, coord, gal, setStore := newTestJobsHarness(t)

	// Rebuild the service with a fake-clock limiter so 70s of lease time pass
	// without sleeps.
	var baseMs atomic.Int64
	origin := time.Now().UTC().Add(-time.Hour)
	nowFn := func() time.Time { return origin.Add(time.Duration(baseMs.Load()) * time.Millisecond) }
	lim := ssefeed.NewLimiter(
		cfgStore,
		coord,
		harnessSvc.metrics,
		ssefeed.WithLimiterClock(nowFn),
	)
	svc := NewService(cfgStore, coord, gal, setStore, harnessSvc.metrics, nil, WithSSELimiter(lim))

	desc := JobKinds[KindSync]
	now := time.Now().UTC()
	job, err := coord.CreateGalleryJob(context.Background(), &coordination.GalleryJob{
		JobID:     "sync-busy-sse",
		Kind:      KindSync,
		Status:    "running",
		Progress:  10,
		CreatedAt: utils.UTCNow(now),
		UpdatedAt: utils.UTCNow(now),
	}, now)
	if err != nil {
		t.Fatalf("create sync job: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	w := &countingSSEWriter{}
	done := make(chan error, 1)
	go func() { done <- svc.StreamJobSSE(ctx, KindSync, job.JobID, "198.51.100.40", w) }()

	deadline := time.Now().Add(3 * time.Second)
	for w.count() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("stream produced no initial frame")
		}
		time.Sleep(10 * time.Millisecond)
	}

	feed := svc.feeds[KindSync]
	const frames = 700 // 700 x 100ms = 70s simulated, more than twice the lease
	// Pace the publishes below the stream's per-frame cost so the bounded
	// subscriber channel never fills and no frame is dropped; the poller's
	// one-shot detail event for the unchanged job may add a couple of frames.
	for i := 0; i < frames; i++ {
		baseMs.Add(100)
		feed.Publish(job.JobID, ssefeed.Event{Event: desc.EventName, Data: BuildPayloadForKind(KindSync, job)})
		time.Sleep(2 * time.Millisecond)
	}
	deadline = time.Now().Add(10 * time.Second)
	for w.count() < frames+1 {
		select {
		case err := <-done:
			t.Fatalf("stream ended early after %d frames: %v", w.count(), err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("stream consumed only %d/%d frames", w.count()-1, frames)
		}
		time.Sleep(10 * time.Millisecond)
	}

	select {
	case err := <-done:
		t.Fatalf("stream stopped during continuous frames: %v", err)
	default:
	}
	if cnt, err := coord.CountActiveSSESlots(context.Background(), "198.51.100.40", nowFn()); err != nil || cnt != 1 {
		t.Fatalf("slot not renewed across 70s of frames: cnt=%d err=%v", cnt, err)
	}
	if refreshed := harnessSvc.metrics.Snapshot().Counters["sse.refreshed"]; refreshed < 1 {
		t.Fatal("expected the slot lease to renew during the busy frames")
	}
}
