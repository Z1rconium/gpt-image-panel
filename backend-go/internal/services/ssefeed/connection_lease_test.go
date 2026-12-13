package ssefeed

import (
	"context"
	"errors"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeClock anchors a simulated clock far in the past so real wall time can
// never interfere with the simulated lease timeline.
type fakeClock struct {
	base time.Time
	ms   atomic.Int64
}

func newFakeClock() *fakeClock {
	return &fakeClock{base: time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) Now() time.Time {
	return c.base.Add(time.Duration(c.ms.Load()) * time.Millisecond)
}

func (c *fakeClock) AdvanceMs(ms int64) { c.ms.Add(ms) }

// TestConnectionLeaseRenewedDuringContinuousFrames reproduces the lease
// starvation scenario: 70s of sub-second frames (more than twice the default
// 60s slot lease, renewal due every 30s) with no idle heartbeat. The renewal
// deadline is checked each round on activity, so the slot must stay alive.
func TestConnectionLeaseRenewedDuringContinuousFrames(t *testing.T) {
	t.Parallel()
	cfgStore, coord, m, cleanup := openSSETestDB(t, nil)
	defer cleanup()

	clk := newFakeClock()
	lim := NewLimiter(cfgStore, coord, m, WithLimiterClock(clk.Now))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	conn, err := OpenConnection(ctx, lim, "198.51.100.5")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)

	const frames = 700 // 700 x 100ms = 70s simulated
	for i := 0; i < frames; i++ {
		clk.AdvanceMs(100)
		conn.MarkSent()
		if !conn.EnsureLease(ctx) {
			t.Fatalf("lease check stopped at frame %d (simulated %s after start)",
				i, clk.Now().Sub(conn.startedAt))
		}
	}

	cnt, err := coord.CountActiveSSESlots(ctx, "198.51.100.5", clk.Now())
	if err != nil || cnt != 1 {
		t.Fatalf("slot not alive after 70s of continuous frames: cnt=%d err=%v", cnt, err)
	}
	// The idle heartbeat must not stop the stream either (connection TTL is
	// the whole-connection cap, far from reached here).
	if res := conn.Heartbeat(ctx); res != "continue" {
		t.Fatalf("idle heartbeat after continuous frames = %q, want continue", res)
	}
	if refreshed := m.Snapshot().Counters["sse.refreshed"]; refreshed < 2 {
		t.Fatalf("expected at least two lease renewals across 70s (30s cadence), got %d", refreshed)
	}
}

// TestConnectionBusyRefreshRetryRateLimited checks the busy-retry gate: after
// a refresh attempt came back busy, further attempts wait out a bounded window
// instead of hammering the SQLite write lock once per frame.
func TestConnectionBusyRefreshRetryRateLimited(t *testing.T) {
	t.Parallel()
	cfgStore, coord, m, cleanup := openSSETestDB(t, nil)
	defer cleanup()

	clk := newFakeClock()
	lim := NewLimiter(cfgStore, coord, m, WithLimiterClock(clk.Now))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	conn, err := OpenConnection(ctx, lim, "198.51.100.6")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)

	// Push the renewal deadline past its due time, then pretend the last
	// attempt hit the busy write lock.
	clk.AdvanceMs(31_000)
	conn.mu.Lock()
	conn.busyNotBefore = clk.Now().Add(time.Hour)
	conn.mu.Unlock()
	before := m.Snapshot().Counters["sse.refreshed"]
	if !conn.EnsureLease(ctx) {
		t.Fatal("rate-limited busy retry must not stop the stream")
	}
	if got := m.Snapshot().Counters["sse.refreshed"]; got != before {
		t.Fatalf("refresh attempted inside the busy rate-limit window: %d -> %d", before, got)
	}

	// Once the window passes, the refresh goes through again.
	conn.mu.Lock()
	conn.busyNotBefore = time.Time{}
	conn.mu.Unlock()
	if !conn.EnsureLease(ctx) {
		t.Fatal("refresh after the busy window must succeed")
	}
	if got := m.Snapshot().Counters["sse.refreshed"]; got != before+1 {
		t.Fatalf("expected exactly one renewal after the busy window, got %d (was %d)", got, before)
	}
}

// TestConnectionIdleTTLOnlyKeepsAgentSemantics pins the Agent stream's
// distinct semantics while lease renewal on activity is shared: the TTL anchor
// stays last-activity (idle-based), while the slot lease renews by absolute
// deadline regardless of activity timing.
func TestConnectionIdleTTLOnlyKeepsAgentSemantics(t *testing.T) {
	t.Parallel()
	cfgStore, coord, m, cleanup := openSSETestDB(t, nil)
	defer cleanup()

	cfg := cfgStore.Load().Clone()
	cfg.SSEConnectionTTLSeconds = 20 // lease 20s, renewal due every 10s
	cfgStore.Swap(cfg)

	clk := newFakeClock()
	lim := NewLimiter(cfgStore, coord, m, WithLimiterClock(clk.Now))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	conn, err := OpenConnection(ctx, lim, "198.51.100.7", WithIdleTTLOnly(true))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)

	// 18s of activity frames: crosses one renewal deadline (10s) while the
	// activity-anchored TTL stays far from expired.
	for i := 0; i < 180; i++ {
		clk.AdvanceMs(100)
		conn.MarkSent()
		if !conn.EnsureLease(ctx) {
			t.Fatalf("agent stream lease stopped at frame %d", i)
		}
	}
	clk.AdvanceMs(3_000)
	if res := conn.Heartbeat(ctx); res != "continue" {
		t.Fatalf("activity-anchored idle TTL expired after 3s idle: %q", res)
	}
	if refreshed := m.Snapshot().Counters["sse.refreshed"]; refreshed < 1 {
		t.Fatal("expected the lease to renew during the activity frames")
	}

	// Without further activity the idle TTL expires (distinct from the
	// absolute whole-connection TTL).
	clk.AdvanceMs(18_000)
	if res := conn.Heartbeat(ctx); res != "stop" {
		t.Fatalf("idle TTL did not expire without activity: %q", res)
	}
}

// deadlineRecorder emulates the net poller: Write blocks until released or the
// stored write deadline fires, so FrameWriter's real deadline behavior is
// exercised without a socket.
type deadlineRecorder struct {
	mu       sync.Mutex
	deadline time.Time
	sets     int
	writes   int
	release  chan struct{}
}

func (w *deadlineRecorder) Header() http.Header { return http.Header{} }
func (w *deadlineRecorder) WriteHeader(int)     {}
func (w *deadlineRecorder) Flush()              {}

func (w *deadlineRecorder) SetWriteDeadline(t time.Time) error {
	w.mu.Lock()
	w.deadline = t
	w.sets++
	w.mu.Unlock()
	return nil
}

func (w *deadlineRecorder) Write(p []byte) (int, error) {
	w.mu.Lock()
	dl := w.deadline
	w.writes++
	w.mu.Unlock()
	var timer <-chan time.Time
	if !dl.IsZero() {
		t := time.NewTimer(time.Until(dl))
		defer t.Stop()
		timer = t.C
	}
	select {
	case <-timer:
		return 0, os.ErrDeadlineExceeded
	case <-w.release:
		return len(p), nil
	}
}

func (w *deadlineRecorder) lastDeadline() time.Time {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.deadline
}

func TestFrameWriterPerFrameDeadline(t *testing.T) {
	t.Parallel()

	t.Run("clears deadline after a healthy frame", func(t *testing.T) {
		w := &deadlineRecorder{release: make(chan struct{})}
		fw := &FrameWriter{w: w, rc: http.NewResponseController(w), timeout: 2 * time.Second}
		done := make(chan error, 1)
		go func() { done <- fw.WriteFrame([]byte("frame-1")) }()
		time.Sleep(20 * time.Millisecond) // let the write park on release
		close(w.release)
		if err := <-done; err != nil {
			t.Fatalf("healthy frame write failed: %v", err)
		}
		if dl := w.lastDeadline(); !dl.IsZero() {
			t.Fatalf("write deadline not cleared after the frame: %v", dl)
		}
	})

	t.Run("aborts a wedged client at the deadline", func(t *testing.T) {
		w := &deadlineRecorder{release: make(chan struct{})}
		fw := &FrameWriter{w: w, rc: http.NewResponseController(w), timeout: 40 * time.Millisecond}
		done := make(chan error, 1)
		go func() { done <- fw.WriteFrame([]byte("frame-1")) }()
		select {
		case err := <-done:
			if !errors.Is(err, os.ErrDeadlineExceeded) {
				t.Fatalf("expected deadline error, got %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("wedged write was not aborted by the frame deadline")
		}
	})
}
