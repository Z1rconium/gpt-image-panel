package leaserenewal

import (
	"context"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/coordination"
)

// Config configures RenewUntilLost.
type Config struct {
	Interval           time.Duration
	RetryInterval      time.Duration
	MinimumRetryBudget time.Duration
	Deadline           func() time.Time
	RenewTimeout       func() time.Duration
	RenewFn            func(ctx context.Context) (bool, error)
	OnLost             func()
	KeepGoing          func() bool
}

// RenewUntilLost renews a lease on a cadence until ownership is lost, deadline budget expires, or ctx is cancelled.
func RenewUntilLost(ctx context.Context, cfg Config) error {
	delay := max(50*time.Millisecond, cfg.Interval)
	for {
		sleepFor := delay
		if cfg.Deadline != nil {
			rem := time.Until(cfg.Deadline())
			if rem < 0 {
				rem = 0
			}
			sleepFor = min(delay, rem)
		}
		timer := time.NewTimer(sleepFor)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}

		if cfg.KeepGoing != nil && !cfg.KeepGoing() {
			return nil
		}

		callCtx := ctx
		var cancel context.CancelFunc
		if cfg.RenewTimeout != nil {
			if t := cfg.RenewTimeout(); t > 0 {
				callCtx, cancel = context.WithTimeout(ctx, t)
			}
		}
		renewed, err := cfg.RenewFn(callCtx)
		if cancel != nil {
			cancel()
		}
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			if cfg.RetryInterval <= 0 {
				return err
			}
			if cfg.Deadline != nil {
				rem := time.Until(cfg.Deadline())
				if rem <= cfg.MinimumRetryBudget {
					if cfg.OnLost != nil {
						cfg.OnLost()
					}
					return nil
				}
			}
			delay = cfg.RetryInterval
			continue
		}
		if !renewed {
			if cfg.OnLost != nil {
				cfg.OnLost()
			}
			return nil
		}
		delay = max(50*time.Millisecond, cfg.Interval)
	}
}

// SleepWhileRenewingBackgroundLease sleeps for delay while periodically renewing a singleton background_leases row.
func SleepWhileRenewingBackgroundLease(
	ctx context.Context,
	coord *coordination.Store,
	name, owner string,
	leaseDuration, delay time.Duration,
) (bool, error) {
	if delay <= 0 {
		return true, nil
	}
	deadline := time.Now().Add(delay)
	halfLease := max(time.Second, leaseDuration/2)
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return true, nil
		}
		step := min(remaining, halfLease)
		timer := time.NewTimer(step)
		select {
		case <-ctx.Done():
			timer.Stop()
			return false, ctx.Err()
		case <-timer.C:
		}
		now := time.Now().UTC()
		renewed, err := coord.AcquireBackgroundLease(ctx, name, owner, now.Add(leaseDuration), now, nil)
		if err != nil || !renewed {
			return false, err
		}
	}
}
