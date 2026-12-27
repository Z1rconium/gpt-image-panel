package assistant

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	coreerrors "github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/errors"
)

func TestSlotRenewalErrorOrRejectionCancelsFn(t *testing.T) {
	tests := []struct {
		name string
		ok   bool
		err  error
	}{
		{name: "renewal error", ok: true, err: errors.New("renewal failed")},
		{name: "renewal rejected", ok: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, _, _, _, _, _, svc := seedAssistantTestEnv(t, 1)
			limiter := svc.slots

			// Replace only the ticker and renewal call. Acquisition and release
			// still exercise the real SQLite coordination store.
			tick := make(chan time.Time)
			limiter.renewTick = tick
			var renewCalls atomic.Int32
			limiter.renewFn = func(context.Context, string, string, time.Time, time.Time) (bool, error) {
				renewCalls.Add(1)
				return tt.ok, tt.err
			}

			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)
			started := make(chan struct{})
			fnCanceled := make(chan struct{})
			result := make(chan error, 1)
			go func() {
				result <- limiter.WithSlot(ctx, 10, func(slotCtx context.Context) error {
					close(started)
					<-slotCtx.Done()
					close(fnCanceled)
					return slotCtx.Err()
				})
			}()

			// On a failure, cancel the parent and collect the goroutine before
			// the test cleanup drains the limiter and closes its database.
			stop := func() {
				cancel()
				select {
				case <-result:
				case <-time.After(2 * time.Second):
				}
			}

			select {
			case <-started:
			case <-time.After(2 * time.Second):
				stop()
				t.Fatal("timed out waiting for slot function to start")
			}

			select {
			case tick <- time.Time{}:
			case <-time.After(2 * time.Second):
				stop()
				t.Fatal("timed out triggering slot renewal")
			}

			var err error
			select {
			case err = <-result:
			case <-time.After(2 * time.Second):
				stop()
				t.Fatal("timed out waiting for renewal loss to cancel slot function")
			}
			limiter.Drain()

			var domErr *coreerrors.DomainError
			if !errors.As(err, &domErr) || domErr.Status != http.StatusServiceUnavailable {
				t.Fatalf("expected lease-lost 503, got %v", err)
			}
			select {
			case <-fnCanceled:
			default:
				t.Fatal("slot function returned without observing context cancellation")
			}
			if got := renewCalls.Load(); got != 1 {
				t.Fatalf("expected renewal loop to stop after one failure, got %d calls", got)
			}
			if got := svc.metrics.Snapshot().Counters["assistant.slot_lease_lost"]; got != 1 {
				t.Fatalf("expected one lease-lost metric, got %d", got)
			}
		})
	}
}
