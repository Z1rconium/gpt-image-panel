package claimloop

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestClaimLoopPrecheckKickAndDrain(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	kickCh := make(chan struct{}, 1)
	var precheckAllow atomic.Bool
	var items atomic.Int32
	items.Store(1)
	var processed atomic.Int32
	var precheckSkips atomic.Int32

	go func() {
		_ = Run[int](ctx, Config[int]{
			Name:         "test",
			IdleInterval: 15 * time.Millisecond,
			MaxBackoff:   60 * time.Millisecond,
			KickCh:       kickCh,
			PrecheckFn: func(context.Context) (bool, error) {
				return precheckAllow.Load(), nil
			},
			OnPrecheckSkipped: func() { precheckSkips.Add(1) },
			ClaimFn: func(context.Context) (*int, error) {
				if cur := items.Load(); cur > 0 && items.CompareAndSwap(cur, cur-1) {
					v := int(cur)
					return &v, nil
				}
				return nil, nil
			},
			RunFn: func(context.Context, *int) error {
				processed.Add(1)
				return nil
			},
		})
	}()

	// Kick forces immediate claim bypassing precheck!
	kickCh <- struct{}{}
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if processed.Load() >= 1 && precheckSkips.Load() >= 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if processed.Load() != 1 || precheckSkips.Load() < 1 {
		t.Fatalf("processed=%d precheckSkips=%d", processed.Load(), precheckSkips.Load())
	}
	cancel()
}

func TestClaimLoopBatchClaimRespectsRunningLimit(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	kickCh := make(chan struct{}, 1)
	var queued atomic.Int32
	queued.Store(10)
	var started atomic.Int32
	var batchCalls atomic.Int32
	var maxInFlight atomic.Int32
	var inFlight atomic.Int32

	kickCh <- struct{}{}
	go func() {
		_ = Run[int](ctx, Config[int]{
			Name:         "batch",
			IdleInterval: 10 * time.Millisecond,
			MaxBackoff:   20 * time.Millisecond,
			KickCh:       kickCh,
			RunningLimit: func() int { return 3 },
			BatchClaimFn: func(context.Context, int) ([]*int, error) {
				batchCalls.Add(1)
				return nil, nil
			},
			ClaimFn: func(context.Context) (*int, error) { return nil, nil },
			RunFn:   func(context.Context, *int) error { return nil },
		})
	}()
	time.Sleep(50 * time.Millisecond)
	if batchCalls.Load() == 0 {
		t.Fatal("BatchClaimFn was not used")
	}
	cancel()

	// Now the real flow: a batch claim that returns more items than slots must be
	// limited by the loop to the running limit.
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	kick2 := make(chan struct{}, 1)
	queued.Store(10)
	started.Store(0)
	maxInFlight.Store(0)
	inFlight.Store(0)

	kick2 <- struct{}{}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = Run[int](ctx2, Config[int]{
			Name:         "batch-items",
			IdleInterval: 10 * time.Millisecond,
			MaxBackoff:   20 * time.Millisecond,
			KickCh:       kick2,
			RunningLimit: func() int { return 2 },
			BatchClaimFn: func(_ context.Context, n int) ([]*int, error) {
				out := make([]*int, 0, n)
				for range n {
					if cur := queued.Load(); cur > 0 && queued.CompareAndSwap(cur, cur-1) {
						v := int(cur)
						out = append(out, &v)
					}
				}
				return out, nil
			},
			ClaimFn: func(context.Context) (*int, error) { return nil, nil },
			RunFn: func(context.Context, *int) error {
				cur := inFlight.Add(1)
				for {
					prev := maxInFlight.Load()
					if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
						break
					}
				}
				started.Add(1)
				time.Sleep(5 * time.Millisecond)
				inFlight.Add(-1)
				return nil
			},
		})
	}()

	deadline := time.Now().Add(2 * time.Second)
	for started.Load() < 4 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	cancel2()
	<-done

	if started.Load() < 4 {
		t.Fatalf("expected at least 4 items processed, got %d", started.Load())
	}
	if got := maxInFlight.Load(); got > 2 {
		t.Fatalf("batch claim exceeded the running limit: %d in flight", got)
	}
}

func TestClaimLoopBatchSkipsPrecheckWhenFullAndOnKick(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	kickCh := make(chan struct{}, 2)
	releaseCh := make(chan struct{})
	var precheckAllow atomic.Bool
	precheckAllow.Store(true)
	var precheckCalls atomic.Int32
	var claimCalls atomic.Int32
	var claimedOne atomic.Bool
	var startOnce sync.Once
	runningStarted := make(chan struct{})

	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = Run[int](ctx, Config[int]{
			Name:         "batch-precheck",
			IdleInterval: 10 * time.Millisecond,
			MaxBackoff:   20 * time.Millisecond,
			KickCh:       kickCh,
			RunningLimit: func() int { return 1 },
			PrecheckFn: func(context.Context) (bool, error) {
				precheckCalls.Add(1)
				return precheckAllow.Load(), nil
			},
			BatchClaimFn: func(_ context.Context, n int) ([]*int, error) {
				claimCalls.Add(1)
				if claimedOne.CompareAndSwap(false, true) {
					v := 1
					return []*int{&v}, nil
				}
				return nil, nil
			},
			ClaimFn: func(context.Context) (*int, error) { return nil, nil },
			RunFn: func(context.Context, *int) error {
				startOnce.Do(func() { close(runningStarted) })
				<-releaseCh
				return nil
			},
		})
	}()

	<-runningStarted
	// Pool is now full (1/1): reset precheck counter and trigger kicks + idle ticks.
	precheckCalls.Store(0)
	precheckAllow.Store(false)
	kickCh <- struct{}{}
	time.Sleep(45 * time.Millisecond)
	if got := precheckCalls.Load(); got != 0 {
		close(releaseCh)
		cancel()
		<-done
		t.Fatalf("expected 0 PrecheckFn calls while running limit is full, got %d", got)
	}
	if got := claimCalls.Load(); got != 1 {
		close(releaseCh)
		cancel()
		<-done
		t.Fatalf("expected 1 BatchClaimFn call while full, got %d", got)
	}

	// Drain the running item; let idle loop enter precheck-skip state, then kick.
	close(releaseCh)
	deadline := time.Now().Add(time.Second)
	for precheckCalls.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	beforeKickPrecheck := precheckCalls.Load()
	beforeKickClaim := claimCalls.Load()
	if beforeKickPrecheck == 0 {
		cancel()
		<-done
		t.Fatal("expected idle cycle to consult PrecheckFn once active < limit")
	}
	// Kick when idle: BatchClaimFn must run bypassing PrecheckFn.
	claimedOne.Store(false)
	kickCh <- struct{}{}
	deadline = time.Now().Add(time.Second)
	for claimCalls.Load() <= beforeKickClaim && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if claimCalls.Load() <= beforeKickClaim {
		cancel()
		<-done
		t.Fatal("expected kick to invoke BatchClaimFn immediately")
	}
	cancel()
	<-done
}
