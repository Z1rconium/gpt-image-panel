package leaserenewal

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

func TestRenewUntilLostAbandonsOnFalseAndTransientDeadline(t *testing.T) {
	t.Parallel()

	var lost atomic.Bool
	var calls atomic.Int32
	err := RenewUntilLost(context.Background(), Config{
		Interval: 10 * time.Millisecond,
		RenewFn: func(context.Context) (bool, error) {
			return calls.Add(1) < 2, nil
		},
		OnLost: func() { lost.Store(true) },
	})
	if err != nil || !lost.Load() {
		t.Fatalf("expected OnLost after false return, got err=%v lost=%v", err, lost.Load())
	}

	var lost2 atomic.Bool
	deadline := time.Now().Add(30 * time.Millisecond)
	_ = RenewUntilLost(context.Background(), Config{
		Interval:           10 * time.Millisecond,
		RetryInterval:      10 * time.Millisecond,
		MinimumRetryBudget: 15 * time.Millisecond,
		Deadline:           func() time.Time { return deadline },
		RenewFn: func(context.Context) (bool, error) {
			return false, errors.New("db busy")
		},
		OnLost: func() { lost2.Store(true) },
	})
	if !lost2.Load() {
		t.Fatal("expected OnLost after retry budget exhausted")
	}
}
