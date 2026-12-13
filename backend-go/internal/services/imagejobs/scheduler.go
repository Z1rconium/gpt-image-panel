package imagejobs

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/utils"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/claimloop"
	ijstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/imagejobs"
)

const (
	imageDispatcherHeartbeatInterval = 5 * time.Second
	imageDispatcherMaxIdleBackoff    = 2 * time.Second
)

// RunImageUnitDispatcher runs the SQLite-leased image unit worker dispatcher until ctx is cancelled.
func (s *Service) RunImageUnitDispatcher(ctx context.Context, workerID string) error {
	if s.logger != nil {
		s.logger.Info("Image unit dispatcher started", slog.String("worker_id", workerID))
	}

	var mu sync.Mutex
	var lastHeartbeatAt time.Time
	lastActiveUnits := -1
	var lastExhaustedCheckAt time.Time

	heartbeatIfNeeded := func(hbCtx context.Context, activeUnits int, force bool) {
		mu.Lock()
		due := force || activeUnits != lastActiveUnits || lastHeartbeatAt.IsZero() || time.Since(lastHeartbeatAt) >= imageDispatcherHeartbeatInterval
		if due {
			lastActiveUnits = activeUnits
			lastHeartbeatAt = time.Now()
		}
		mu.Unlock()
		if !due || s.coord == nil {
			return
		}
		if err := s.coord.TouchWorkerHeartbeat(hbCtx, workerID, activeUnits, time.Now().UTC()); err != nil && hbCtx.Err() == nil && s.logger != nil {
			s.logger.Warn("Worker heartbeat update failed", slog.String("worker_id", workerID), slog.String("error", err.Error()))
		}
	}

	expireExhaustedIfNeeded := func(exCtx context.Context) {
		cfg := s.cfgStore.Load()
		leaseSec := 120.0
		maxAttempts := 2
		if cfg != nil {
			if cfg.ImageJobUnitLeaseSeconds > 0 {
				leaseSec = float64(cfg.ImageJobUnitLeaseSeconds)
			}
			if cfg.ImageJobUnitMaxAttempts > 0 {
				maxAttempts = cfg.ImageJobUnitMaxAttempts
			}
		}
		interval := max(5*time.Second, time.Duration(leaseSec/2.0*float64(time.Second)))
		mu.Lock()
		due := lastExhaustedCheckAt.IsZero() || time.Since(lastExhaustedCheckAt) >= interval
		if due {
			lastExhaustedCheckAt = time.Now()
		}
		mu.Unlock()
		if !due {
			return
		}
		expired, err := s.store.ExpireExhaustedImageJobUnits(exCtx, utils.UTCNow(time.Now().UTC()), maxAttempts, ijstore.ImageJobUnitMaxRecoveries)
		if err != nil {
			if exCtx.Err() == nil && s.logger != nil {
				s.logger.Warn("Expire exhausted image units failed", slog.String("error", err.Error()))
			}
			return
		}
		seenParents := make(map[string]bool)
		for _, unit := range expired {
			if unit.ParentJobID == "" || seenParents[unit.ParentJobID] {
				continue
			}
			seenParents[unit.ParentJobID] = true
			if s.logger != nil {
				s.logger.Warn("Image unit exhausted its attempts and was interrupted",
					slog.String("unit_id", unit.UnitID),
					slog.String("parent_job_id", unit.ParentJobID),
					slog.String("worker_id", workerID),
				)
			}
			_, _ = s.AggregateParentImageJob(exCtx, unit.ParentJobID, true)
		}
	}

	// Re-read the poll interval each cycle so hot reloads apply without
	// restarting the dispatcher loop.
	pollIntervalFn := func() time.Duration {
		cfg := s.cfgStore.Load()
		if cfg != nil && cfg.ImageJobUnitPollIntervalSeconds > 0 {
			return time.Duration(cfg.ImageJobUnitPollIntervalSeconds * float64(time.Second))
		}
		return 350 * time.Millisecond
	}

	return claimloop.Run(ctx, claimloop.Config[ijstore.UnitRecord]{
		Name: "image_unit",
		RunningLimit: func() int {
			c := s.cfgStore.Load()
			if c == nil {
				return 1
			}
			return c.PerWorkerGenerateLimit()
		},
		IdleIntervalFn: pollIntervalFn,
		MaxBackoff:     imageDispatcherMaxIdleBackoff,
		KickCh:         s.kickCh,
		// Keep idle cycles read-only: the precheck decides whether a claim write
		// transaction is worth opening at all.
		PrecheckFn: func(pctx context.Context) (bool, error) {
			c := s.cfgStore.Load()
			maxAttempts := 2
			var runningLimit *int
			if c != nil {
				if c.ImageJobUnitMaxAttempts > 0 {
					maxAttempts = c.ImageJobUnitMaxAttempts
				}
				if c.MaxActiveGenerateJobs > 0 {
					v := c.MaxActiveGenerateJobs
					runningLimit = &v
				}
			}
			hasWork, err := s.store.HasClaimableImageJobUnit(
				pctx,
				utils.UTCNow(time.Now().UTC()),
				maxAttempts,
				runningLimit,
				ijstore.ImageJobUnitMaxRecoveries,
			)
			if err != nil {
				s.incMetric("image_jobs.claim_precheck_skipped", 1)
				return true, err // Fail open
			}
			return hasWork, nil
		},
		// One write transaction claims the whole free slot budget instead of one
		// write transaction per unit.
		BatchClaimFn: func(bctx context.Context, slots int) ([]*ijstore.UnitRecord, error) {
			c := s.cfgStore.Load()
			maxAttempts := 2
			runningLimit := 10
			if c != nil {
				if c.ImageJobUnitMaxAttempts > 0 {
					maxAttempts = c.ImageJobUnitMaxAttempts
				}
				if c.MaxActiveGenerateJobs > 0 {
					runningLimit = c.MaxActiveGenerateJobs
				}
			}
			return s.store.ClaimImageJobUnits(
				bctx,
				workerID,
				newClaimTokenHex(),
				ImageUnitLeaseExpiresAt(c),
				utils.UTCNow(time.Now().UTC()),
				slots,
				runningLimit,
				maxAttempts,
				ijstore.ImageJobUnitMaxRecoveries,
			)
		},
		RunFn: func(rctx context.Context, unit *ijstore.UnitRecord) error {
			return s.RunClaimedImageUnit(rctx, unit, workerID)
		},
		OnClaimMiss: func() {
			s.incMetric("image_jobs.claim_miss", 1)
		},
		BeforeCycle: func(bctx context.Context, activeCount int) error {
			heartbeatIfNeeded(bctx, activeCount, false)
			expireExhaustedIfNeeded(bctx)
			return nil
		},
		AfterClaims: func(actx context.Context, activeCount, claimedCount int) error {
			if claimedCount > 0 {
				heartbeatIfNeeded(actx, activeCount, true)
			}
			return nil
		},
		SleepIntervalFn: func(activeCount int, idleDelay time.Duration) time.Duration {
			if activeCount <= 0 {
				return idleDelay
			}
			mu.Lock()
			elapsed := time.Since(lastHeartbeatAt)
			mu.Unlock()
			nextHB := imageDispatcherHeartbeatInterval - elapsed
			if nextHB <= 0 {
				return idleDelay
			}
			return min(idleDelay, nextHB)
		},
		Logger: s.logger,
	})
}
