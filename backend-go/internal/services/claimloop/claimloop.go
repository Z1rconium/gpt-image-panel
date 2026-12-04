package claimloop

import (
	"context"
	"log/slog"
	"sync"
	"time"
)

// Config configures a generic leased claim-loop dispatcher.
type Config[T any] struct {
	Name              string
	RunningLimit      func() int
	IdleInterval      time.Duration
	MaxBackoff        time.Duration
	KickCh            <-chan struct{}
	PrecheckFn        func(ctx context.Context) (bool, error)
	ClaimFn           func(ctx context.Context) (*T, error)
	RunFn             func(ctx context.Context, item *T) error
	OnPrecheckSkipped func()
	OnClaimMiss       func()
	BeforeCycle       func(ctx context.Context, activeCount int) error
	AfterClaims       func(ctx context.Context, activeCount, claimedCount int) error
	SleepIntervalFn   func(activeCount int, idleDelay time.Duration) time.Duration
	Logger            *slog.Logger
}

// Run runs the claim -> execute -> adaptive idle-backoff loop until ctx is cancelled,
// draining all active spawned item tasks before returning.
func Run[T any](ctx context.Context, cfg Config[T]) error {
	idleBase := max(10*time.Millisecond, cfg.IdleInterval)
	maxBackoff := max(idleBase, cfg.MaxBackoff)
	idleDelay := idleBase
	forceClaim := false

	doneCh := make(chan struct{}, 64)
	var mu sync.Mutex
	activeCount := 0
	var wg sync.WaitGroup

	getLimit := func() int {
		if cfg.RunningLimit != nil {
			if n := cfg.RunningLimit(); n > 0 {
				return n
			}
		}
		return 1
	}

	getActive := func() int {
		mu.Lock()
		n := activeCount
		mu.Unlock()
		return n
	}

	defer wg.Wait()

	for {
		if ctx.Err() != nil {
			return nil
		}

		if cfg.BeforeCycle != nil {
			if berr := cfg.BeforeCycle(ctx, getActive()); berr != nil && ctx.Err() == nil && cfg.Logger != nil {
				cfg.Logger.Warn("Claim-loop before-cycle error", slog.String("dispatcher", cfg.Name), slog.String("error", berr.Error()))
			}
		}

		limit := getLimit()
		claimed := 0
		for getActive() < limit {
			if ctx.Err() != nil {
				return nil
			}
			// After a successful claim in this burst the queue is demonstrably
			// non-empty, so the precheck read is skipped and the claim itself is
			// allowed to miss: N units used to cost N COUNT+CTE prechecks.
			if !forceClaim && cfg.PrecheckFn != nil && claimed == 0 {
				// Fail-open precheck: any error treats work as possibly claimable.
				hasWork, perr := cfg.PrecheckFn(ctx)
				if perr == nil && !hasWork {
					if cfg.OnPrecheckSkipped != nil {
						cfg.OnPrecheckSkipped()
					}
					break
				}
			}
			forceClaim = false

			item, err := cfg.ClaimFn(ctx)
			if err != nil {
				if ctx.Err() != nil {
					return nil
				}
				if cfg.Logger != nil {
					cfg.Logger.Warn("Claim-loop claim error", slog.String("dispatcher", cfg.Name), slog.String("error", err.Error()))
				}
				break
			}
			if item == nil {
				break
			}

			mu.Lock()
			activeCount++
			mu.Unlock()
			claimed++

			wg.Add(1)
			go func(val *T) {
				defer wg.Done()
				defer func() {
					mu.Lock()
					activeCount--
					mu.Unlock()
					select {
					case doneCh <- struct{}{}:
					default:
					}
				}()
				if err := cfg.RunFn(ctx, val); err != nil && ctx.Err() == nil && cfg.Logger != nil {
					cfg.Logger.Warn("Claim-loop task failed", slog.String("dispatcher", cfg.Name), slog.String("error", err.Error()))
				}
			}(item)
		}

		if cfg.AfterClaims != nil && claimed > 0 {
			if aerr := cfg.AfterClaims(ctx, getActive(), claimed); aerr != nil && ctx.Err() == nil && cfg.Logger != nil {
				cfg.Logger.Warn("Claim-loop after-claims error", slog.String("dispatcher", cfg.Name), slog.String("error", aerr.Error()))
			}
		}

		if claimed > 0 {
			idleDelay = idleBase
		} else if getActive() < limit {
			if cfg.OnClaimMiss != nil {
				cfg.OnClaimMiss()
			}
			idleDelay = min(maxBackoff, max(idleBase, idleDelay*2))
		}

		sleepFor := idleDelay
		if cfg.SleepIntervalFn != nil {
			sleepFor = max(10*time.Millisecond, cfg.SleepIntervalFn(getActive(), idleDelay))
		}
		timer := time.NewTimer(sleepFor)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-cfg.KickCh:
			timer.Stop()
			idleDelay = idleBase
			forceClaim = true
		case <-doneCh:
			timer.Stop()
		case <-timer.C:
		}
	}
}
