package claimloop

import (
	"context"
	"log/slog"
	"sync"
	"time"
)

// Config configures a generic leased claim-loop dispatcher.
type Config[T any] struct {
	Name         string
	RunningLimit func() int
	IdleInterval time.Duration
	// IdleIntervalFn optionally re-reads the idle interval every cycle so
	// hot-reloaded settings apply without restarting the loop; when set it
	// takes precedence over IdleInterval.
	IdleIntervalFn func() time.Duration
	MaxBackoff     time.Duration
	KickCh         <-chan struct{}
	PrecheckFn     func(ctx context.Context) (bool, error)
	ClaimFn        func(ctx context.Context) (*T, error)
	// BatchClaimFn optionally claims up to n items in one storage round-trip.
	// When set it replaces ClaimFn and the per-item precheck: claiming a burst
	// used to cost n precheck reads plus n write transactions.
	BatchClaimFn      func(ctx context.Context, n int) ([]*T, error)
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
	idleBase := func() time.Duration {
		if cfg.IdleIntervalFn != nil {
			if d := cfg.IdleIntervalFn(); d > 0 {
				return max(10*time.Millisecond, d)
			}
		}
		return max(10*time.Millisecond, cfg.IdleInterval)
	}
	maxBackoff := func() time.Duration { return max(idleBase(), cfg.MaxBackoff) }
	idleDelay := idleBase()
	forceClaim := false

	getLimit := func() int {
		if cfg.RunningLimit != nil {
			if n := cfg.RunningLimit(); n > 0 {
				return n
			}
		}
		return 1
	}

	// Size the done channel so every in-flight task can queue a completion
	// signal; a full buffer would drop wakes and stretch the idle backoff.
	doneCh := make(chan struct{}, max(64, getLimit()))
	var mu sync.Mutex
	activeCount := 0
	var wg sync.WaitGroup

	getActive := func() int {
		mu.Lock()
		n := activeCount
		mu.Unlock()
		return n
	}

	// waitIdle blocks until the next cycle, a kick, a task completion, or ctx
	// cancellation; it reports whether the loop must stop.
	waitIdle := func(sleepFor time.Duration) bool {
		timer := time.NewTimer(sleepFor)
		select {
		case <-ctx.Done():
			timer.Stop()
			return true
		case <-cfg.KickCh:
			timer.Stop()
			idleDelay = idleBase()
			forceClaim = true
		case <-doneCh:
			timer.Stop()
		case <-timer.C:
		}
		return false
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

		if cfg.BatchClaimFn != nil {
			if getActive() < limit {
				skipClaim := false
				if !forceClaim && cfg.PrecheckFn != nil {
					// Fail-open precheck: any error treats work as possibly claimable.
					hasWork, perr := cfg.PrecheckFn(ctx)
					if perr == nil && !hasWork {
						if cfg.OnPrecheckSkipped != nil {
							cfg.OnPrecheckSkipped()
						}
						skipClaim = true
					}
				}
				if !skipClaim {
					batchClaimed, err := claimBatch(ctx, cfg, limit, &activeCount, &mu, &wg, doneCh)
					if err != nil {
						if ctx.Err() != nil {
							return nil
						}
						if cfg.Logger != nil {
							cfg.Logger.Warn("Claim-loop batch claim error", slog.String("dispatcher", cfg.Name), slog.String("error", err.Error()))
						}
					} else if batchClaimed == 0 && getActive() < limit && cfg.OnClaimMiss != nil {
						cfg.OnClaimMiss()
					}
					claimed = batchClaimed
				}
			}
			forceClaim = false
			if cfg.AfterClaims != nil && claimed > 0 {
				if aerr := cfg.AfterClaims(ctx, getActive(), claimed); aerr != nil && ctx.Err() == nil && cfg.Logger != nil {
					cfg.Logger.Warn("Claim-loop after-claims error", slog.String("dispatcher", cfg.Name), slog.String("error", aerr.Error()))
				}
			}
			if claimed > 0 {
				idleDelay = idleBase()
			} else if getActive() < limit {
				idleDelay = min(maxBackoff(), max(idleBase(), idleDelay*2))
			}
			sleepFor := idleDelay
			if cfg.SleepIntervalFn != nil {
				sleepFor = max(10*time.Millisecond, cfg.SleepIntervalFn(getActive(), idleDelay))
			}
			if waitIdle(sleepFor) {
				return nil
			}
			continue
		}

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
			idleDelay = idleBase()
		} else if getActive() < limit {
			if cfg.OnClaimMiss != nil {
				cfg.OnClaimMiss()
			}
			idleDelay = min(maxBackoff(), max(idleBase(), idleDelay*2))
		}

		sleepFor := idleDelay
		if cfg.SleepIntervalFn != nil {
			sleepFor = max(10*time.Millisecond, cfg.SleepIntervalFn(getActive(), idleDelay))
		}
		if waitIdle(sleepFor) {
			return nil
		}
	}
}

// claimBatch claims up to the remaining concurrency budget in one storage call
// and starts one task per claimed item.
func claimBatch[T any](
	ctx context.Context,
	cfg Config[T],
	limit int,
	activeCount *int,
	mu *sync.Mutex,
	wg *sync.WaitGroup,
	doneCh chan struct{},
) (int, error) {
	mu.Lock()
	slots := limit - *activeCount
	mu.Unlock()
	if slots < 1 {
		return 0, nil
	}
	items, err := cfg.BatchClaimFn(ctx, slots)
	if err != nil {
		return 0, err
	}
	started := 0
	for _, item := range items {
		if item == nil {
			continue
		}
		mu.Lock()
		*activeCount++
		mu.Unlock()
		started++

		val := item
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() {
				mu.Lock()
				*activeCount--
				mu.Unlock()
				select {
				case doneCh <- struct{}{}:
				default:
				}
			}()
			if err := cfg.RunFn(ctx, val); err != nil && ctx.Err() == nil && cfg.Logger != nil {
				cfg.Logger.Warn("Claim-loop task failed", slog.String("dispatcher", cfg.Name), slog.String("error", err.Error()))
			}
		}()
	}
	return started, nil
}
