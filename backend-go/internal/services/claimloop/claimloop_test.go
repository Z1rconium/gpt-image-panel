package claimloop

import (
	"context"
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
