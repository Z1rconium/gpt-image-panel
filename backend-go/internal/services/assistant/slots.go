package assistant

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	coreerrors "github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/errors"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/observability"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/utils"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/coordination"
)

const assistantSlotPrefix = "ai_assistant_request"

// SlotLimiter coordinates local and SQLite-leased concurrency caps across AI Assistant requests.
type SlotLimiter struct {
	cfgStore *config.Store
	coord    *coordination.Store
	metrics  *observability.MetricsStore
	logger   *slog.Logger
	nowFn    func() time.Time
	// renewFn and renewTick are internal test hooks. Nil values preserve the
	// production coordination-store call and ticker behavior.
	renewFn   func(context.Context, string, string, time.Time, time.Time) (bool, error)
	renewTick <-chan time.Time
	mu        sync.Mutex
	inFlight  int
	cleanupWG sync.WaitGroup
}

// NewSlotLimiter constructs a SlotLimiter.
func NewSlotLimiter(
	cfgStore *config.Store,
	coord *coordination.Store,
	metrics *observability.MetricsStore,
	logger *slog.Logger,
	nowFn func() time.Time,
) *SlotLimiter {
	if logger == nil {
		logger = slog.Default()
	}
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	return &SlotLimiter{
		cfgStore: cfgStore,
		coord:    coord,
		metrics:  metrics,
		logger:   logger,
		nowFn:    nowFn,
	}
}

func (l *SlotLimiter) limit() int {
	n := 4
	if l.cfgStore != nil {
		if cfg := l.cfgStore.Load(); cfg != nil && cfg.AIAssistantMaxConcurrency > 0 {
			n = cfg.AIAssistantMaxConcurrency
		}
	}
	return max(1, n)
}

func (l *SlotLimiter) incMetric(name string, delta int64) {
	if l.metrics != nil && delta > 0 {
		l.metrics.Increment(name, delta)
	}
}

// WithSlot acquires both an in-process and SQLite-leased slot for timeoutSeconds, renewing until fn returns.
// fn must cooperatively stop and return when slotCtx is canceled; WithSlot cannot
// safely release the local or distributed slot until fn has returned.
func (l *SlotLimiter) WithSlot(ctx context.Context, timeoutSeconds int, fn func(slotCtx context.Context) error) error {
	maxSlots := l.limit()

	l.mu.Lock()
	if l.inFlight >= maxSlots {
		l.mu.Unlock()
		l.incMetric("assistant.slot_rejected.local", 1)
		return &coreerrors.DomainError{
			Status: http.StatusTooManyRequests,
			Detail: "AI Assistant concurrency limit reached; please retry shortly",
		}
	}
	l.inFlight++
	l.mu.Unlock()

	releaseLocal := func() {
		l.mu.Lock()
		if l.inFlight > 0 {
			l.inFlight--
		}
		l.mu.Unlock()
	}

	leaseSeconds := max(timeoutSeconds*3, 180) + 30
	leaseDur := time.Duration(leaseSeconds) * time.Second
	owner := fmt.Sprintf("assistant-slot:%s", utils.NewCorrelationID())

	var slotName string
	if l.coord != nil {
		now := l.nowFn().UTC()
		var err error
		slotName, err = l.coord.AcquireBackgroundSlot(ctx, assistantSlotPrefix, owner, maxSlots, now.Add(leaseDur), now)
		if err != nil {
			releaseLocal()
			return err
		}
		if slotName == "" {
			releaseLocal()
			l.incMetric("assistant.slot_rejected.leased", 1)
			return &coreerrors.DomainError{
				Status: http.StatusTooManyRequests,
				Detail: "AI Assistant concurrency limit reached; please retry shortly",
			}
		}
	}

	defer func() {
		releaseLocal()
		if slotName != "" && l.coord != nil {
			l.cleanupWG.Add(1)
			go func(name, own string) {
				defer l.cleanupWG.Done()
				cCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				_, _ = l.coord.ReleaseBackgroundSlot(cCtx, name, own, l.nowFn().UTC())
			}(slotName, owner)
		}
	}()

	slotCtx, cancelSlot := context.WithCancel(ctx)
	defer cancelSlot()

	var leaseLost atomic.Bool
	doneCh := make(chan struct{})
	if slotName != "" && l.coord != nil {
		renewEvery := max(time.Second, leaseDur/3)
		renewFn := l.renewFn
		if renewFn == nil {
			renewFn = l.coord.RenewBackgroundSlot
		}
		renewTick := l.renewTick
		l.cleanupWG.Add(1)
		go func() {
			defer l.cleanupWG.Done()
			ticker := time.NewTicker(renewEvery)
			defer ticker.Stop()
			tickC := ticker.C
			if renewTick != nil {
				tickC = renewTick
			}
			for {
				select {
				case <-doneCh:
					return
				case <-slotCtx.Done():
					return
				case <-tickC:
					rCtx, rCancel := context.WithTimeout(context.Background(), 5*time.Second)
					now := l.nowFn().UTC()
					ok, err := renewFn(rCtx, slotName, owner, now.Add(leaseDur), now)
					rCancel()
					// Retrying after an error could outlive the lease. Treat every
					// renewal error or rejection as immediate lease loss.
					if err != nil || !ok {
						leaseLost.Store(true)
						l.incMetric("assistant.slot_lease_lost", 1)
						cancelSlot()
						return
					}
				}
			}
		}()
	}

	err := fn(slotCtx)
	close(doneCh)
	if leaseLost.Load() {
		return &coreerrors.DomainError{
			Status: http.StatusServiceUnavailable,
			Detail: "AI Assistant concurrency slot was lost.",
		}
	}
	return err
}

// WithSlotWait waits up to maxWait for an AI Assistant concurrency slot when busy (429 -> poll).
func (l *SlotLimiter) WithSlotWait(ctx context.Context, timeoutSeconds int, maxWait time.Duration, fn func(slotCtx context.Context) error) error {
	deadline := time.Now().Add(maxWait)
	delay := 200 * time.Millisecond
	for {
		err := l.WithSlot(ctx, timeoutSeconds, fn)
		if err == nil {
			return nil
		}
		var domErr *coreerrors.DomainError
		if err != nil && errors.As(err, &domErr) && domErr.Status == http.StatusTooManyRequests && maxWait > 0 {
			rem := time.Until(deadline)
			if rem > 0 {
				wait := min(delay, rem)
				timer := time.NewTimer(wait)
				select {
				case <-ctx.Done():
					timer.Stop()
					return ctx.Err()
				case <-timer.C:
				}
				delay = min(time.Second, time.Duration(float64(delay)*1.5))
				continue
			}
		}
		return err
	}
}

// Drain waits for background slot release and renew goroutines to exit on shutdown.
func (l *SlotLimiter) Drain() {
	l.cleanupWG.Wait()
}
