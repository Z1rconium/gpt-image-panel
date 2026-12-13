package imagejobs

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/utils"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/upstream"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/leaserenewal"
)

const imageUnitLeaseRenewRetry = 5 * time.Second

// ErrUnitLeaseLost signals that this worker's claim_token no longer owns the unit.
var ErrUnitLeaseLost = errors.New("image unit lease lost")

// ImageUnitLeaseExpiresAt returns the UTC ISO timestamp for a fresh unit lease.
func ImageUnitLeaseExpiresAt(cfg *config.Config) string {
	leaseSec := 120
	if cfg != nil && cfg.ImageJobUnitLeaseSeconds > 0 {
		leaseSec = cfg.ImageJobUnitLeaseSeconds
	}
	return utils.UTCNow(time.Now().UTC().Add(time.Duration(max(1, leaseSec)) * time.Second))
}

// ImageUnitLeaseRenewInterval returns the lease renewal interval, safely < lease/2.
func ImageUnitLeaseRenewInterval(cfg *config.Config) time.Duration {
	leaseSec := 120.0
	renewSec := 40.0
	if cfg != nil {
		if cfg.ImageJobUnitLeaseSeconds > 0 {
			leaseSec = float64(cfg.ImageJobUnitLeaseSeconds)
		}
		renewSec = cfg.ImageJobUnitLeaseRenewSeconds
	}
	if renewSec <= 0 || renewSec >= leaseSec/2.0 {
		renewSec = leaseSec / 4.0
	}
	d := time.Duration(renewSec * float64(time.Second))
	if d < 100*time.Millisecond {
		return 100 * time.Millisecond
	}
	return d
}

type progressUpdate struct {
	stage   string
	message string
}

// ImageUnitSession owns lease fencing, renewal, upstream cancellation, and coalesced progress writes.
type ImageUnitSession struct {
	svc         *Service
	unitID      string
	parentJobID string
	operation   string
	claimToken  string
	workerID    string
	leaseDur    time.Duration

	leaseMu  sync.Mutex
	deadline time.Time

	leaseLost atomic.Bool

	lifeMu     sync.Mutex
	lifeCtx    context.Context
	lifeCancel context.CancelFunc
	lifeDone   chan struct{}

	upstreamMu     sync.Mutex
	upstreamCancel context.CancelFunc

	progressMu      sync.Mutex
	progressPending *progressUpdate
	progressRunning bool
	progressDone    chan struct{}
	progressFlush   chan struct{}
	lastPersistAt   time.Time
	lastAggregateAt time.Time
}

// NewImageUnitSession initializes a fencing session for one claimed unit.
func NewImageUnitSession(svc *Service, unitID, parentJobID, operation, claimToken, workerID string) *ImageUnitSession {
	leaseSec := 120
	if svc != nil && svc.cfgStore != nil {
		if cfg := svc.cfgStore.Load(); cfg != nil && cfg.ImageJobUnitLeaseSeconds > 0 {
			leaseSec = cfg.ImageJobUnitLeaseSeconds
		}
	}
	leaseDur := time.Duration(leaseSec) * time.Second
	return &ImageUnitSession{
		svc:           svc,
		unitID:        unitID,
		parentJobID:   parentJobID,
		operation:     operation,
		claimToken:    claimToken,
		workerID:      workerID,
		leaseDur:      leaseDur,
		deadline:      time.Now().Add(leaseDur),
		progressFlush: make(chan struct{}, 1),
	}
}

// NoteLeaseExtended advances the local deadline anchored BEFORE the SQLite write began.
func (s *ImageUnitSession) NoteLeaseExtended(anchor time.Time) {
	if anchor.IsZero() {
		anchor = time.Now()
	}
	s.leaseMu.Lock()
	next := anchor.Add(s.leaseDur)
	if next.After(s.deadline) {
		s.deadline = next
	}
	s.leaseMu.Unlock()
}

// Deadline returns the current locally known lease expiry deadline.
func (s *ImageUnitSession) Deadline() time.Time {
	s.leaseMu.Lock()
	d := s.deadline
	s.leaseMu.Unlock()
	return d
}

// IsLeaseLost reports whether lease ownership has been lost.
func (s *ImageUnitSession) IsLeaseLost() bool {
	return s.leaseLost.Load()
}

// RaiseIfLeaseLost returns ErrUnitLeaseLost if the lease is marked lost.
func (s *ImageUnitSession) RaiseIfLeaseLost() error {
	if s.leaseLost.Load() {
		return ErrUnitLeaseLost
	}
	return nil
}

// MarkLeaseLost transitions the session into lease-lost state once: it
// cancels the lifecycle context so cancellable sub-operations stop promptly,
// and aborts any active upstream call.
func (s *ImageUnitSession) MarkLeaseLost() {
	if s.leaseLost.CompareAndSwap(false, true) {
		s.svc.incMetric("image_jobs.lease_lost", 1)
		s.lifeMu.Lock()
		cancel := s.lifeCancel
		s.lifeMu.Unlock()
		if cancel != nil {
			cancel()
		}
		s.AbortUpstream()
	}
}

// AbortUpstream cancels any in-flight upstream request context.
func (s *ImageUnitSession) AbortUpstream() {
	s.upstreamMu.Lock()
	cancel := s.upstreamCancel
	s.upstreamCancel = nil
	s.upstreamMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// StartLeaseMaintenance starts the background lease renewal loop covering the
// whole unit execution lifecycle — recovery, upstream call, post-processing,
// and the final commit — instead of only the upstream call window (P1-1).
// Losing the lease cancels the returned lifecycle context, so cancellable
// sub-operations stop promptly. Idempotent: later calls return the same
// context without restarting renewal.
func (s *ImageUnitSession) StartLeaseMaintenance(parent context.Context) context.Context {
	s.lifeMu.Lock()
	defer s.lifeMu.Unlock()
	if s.lifeCtx != nil {
		return s.lifeCtx
	}
	ctx, cancel := context.WithCancel(parent)
	s.lifeCtx = ctx
	s.lifeCancel = cancel
	s.lifeDone = make(chan struct{})
	go func() {
		defer close(s.lifeDone)
		s.renewLeaseLoop(ctx)
	}()
	return ctx
}

// StopLeaseMaintenance stops the background renewal loop started by
// StartLeaseMaintenance and waits for it to exit. Call it once the unit
// execution is done so renewal stops before the claim is released.
func (s *ImageUnitSession) StopLeaseMaintenance() {
	s.lifeMu.Lock()
	cancel, done := s.lifeCancel, s.lifeDone
	s.lifeMu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
}

// LifecycleContext returns the lifecycle context created by
// StartLeaseMaintenance, or ctx when maintenance was never started. The
// context is cancelled as soon as the lease is lost, so every cancellable
// sub-operation should derive from it (P1-1).
func (s *ImageUnitSession) LifecycleContext(ctx context.Context) context.Context {
	s.lifeMu.Lock()
	defer s.lifeMu.Unlock()
	if s.lifeCtx != nil {
		return s.lifeCtx
	}
	return ctx
}

// RunUpstream runs call under the session's lifecycle lease fencing: the call
// context is a child of the lifecycle context, so it is cancelled immediately
// on lease loss, and the entries are discarded in favor of ErrUnitLeaseLost so
// a dead claim never publishes results (P1-1).
func (s *ImageUnitSession) RunUpstream(
	ctx context.Context,
	call func(callCtx context.Context) ([]upstream.RawImageArtifact, error),
) ([]upstream.RawImageArtifact, error) {
	upstreamCtx, cancelUpstream := context.WithCancel(s.LifecycleContext(ctx))
	s.upstreamMu.Lock()
	s.upstreamCancel = cancelUpstream
	s.upstreamMu.Unlock()
	defer func() {
		cancelUpstream()
		s.upstreamMu.Lock()
		s.upstreamCancel = nil
		s.upstreamMu.Unlock()
	}()

	entries, callErr := call(upstreamCtx)
	if s.IsLeaseLost() {
		return nil, ErrUnitLeaseLost
	}
	return entries, callErr
}

func (s *ImageUnitSession) renewLeaseLoop(ctx context.Context) {
	cfg := s.svc.cfgStore.Load()
	renewInterval := ImageUnitLeaseRenewInterval(cfg)
	retryInterval := min(renewInterval, imageUnitLeaseRenewRetry)
	var lastErrLog time.Time

	_ = leaserenewal.RenewUntilLost(ctx, leaserenewal.Config{
		Interval:           renewInterval,
		RetryInterval:      retryInterval,
		MinimumRetryBudget: retryInterval,
		Deadline:           s.Deadline,
		RenewFn: func(rctx context.Context) (bool, error) {
			started := time.Now()
			exp := ImageUnitLeaseExpiresAt(s.svc.cfgStore.Load())
			renewed, err := s.svc.store.RenewImageJobUnitLease(rctx, s.unitID, s.claimToken, exp)
			if err != nil {
				rem := time.Until(s.Deadline())
				if s.svc.logger != nil && (rem <= retryInterval || time.Since(lastErrLog) >= retryInterval) {
					lastErrLog = time.Now()
					if rem <= retryInterval {
						s.svc.logger.Error("Image unit lease renewal failed near expiry, abandoning unit",
							slog.String("unit_id", s.unitID),
							slog.String("parent_job_id", s.parentJobID),
							slog.String("worker_id", s.workerID),
							slog.Float64("remaining_s", rem.Seconds()),
							slog.String("error", err.Error()),
						)
					} else {
						s.svc.logger.Warn("Image unit lease renewal failed, will retry",
							slog.String("unit_id", s.unitID),
							slog.String("parent_job_id", s.parentJobID),
							slog.String("worker_id", s.workerID),
							slog.Float64("remaining_s", rem.Seconds()),
							slog.String("error", err.Error()),
						)
					}
				}
				if rem > retryInterval {
					s.svc.incMetric("image_jobs.lease_renew_retry", 1)
				}
				return false, err
			}
			if renewed {
				s.NoteLeaseExtended(started)
				s.svc.incMetric("image_jobs.lease_renewed", 1)
			}
			return renewed, nil
		},
		OnLost: func() {
			if s.svc.logger != nil {
				s.svc.logger.Warn("Image unit lease lost",
					slog.String("unit_id", s.unitID),
					slog.String("parent_job_id", s.parentJobID),
					slog.String("worker_id", s.workerID),
				)
			}
			// MarkLeaseLost cancels the lifecycle context, which cancels every
			// cancellable sub-operation derived from it.
			s.MarkLeaseLost()
		},
		KeepGoing: func() bool {
			return !s.IsLeaseLost()
		},
	})
}

// Progress updates in-memory parent progress right away and coalesces SQLite unit progress writes.
func (s *ImageUnitSession) Progress(stage, message string) {
	s.svc.SetGenerateJobProgress(s.parentJobID, stage, message, s.operation)
	if s.IsLeaseLost() {
		return
	}
	s.progressMu.Lock()
	s.progressPending = &progressUpdate{stage: stage, message: message}
	if !s.progressRunning {
		s.progressRunning = true
		done := make(chan struct{})
		s.progressDone = done
		go s.persistProgressLoop(done)
	}
	s.progressMu.Unlock()
}

func (s *ImageUnitSession) persistProgressLoop(done chan struct{}) {
	defer close(done)
	for {
		s.progressMu.Lock()
		pending := s.progressPending
		if pending == nil || s.IsLeaseLost() {
			s.progressPending = nil
			s.progressRunning = false
			s.progressMu.Unlock()
			return
		}
		lastPersist := s.lastPersistAt
		s.progressMu.Unlock()

		cfg := s.svc.cfgStore.Load()
		persistInterval := time.Second
		aggInterval := 5 * time.Second
		if cfg != nil {
			if cfg.ImageJobProgressPersistIntervalSecs > 0 {
				persistInterval = time.Duration(cfg.ImageJobProgressPersistIntervalSecs * float64(time.Second))
			}
			if cfg.ImageJobAggregateMinIntervalSecs > 0 {
				aggInterval = time.Duration(cfg.ImageJobAggregateMinIntervalSecs * float64(time.Second))
			}
		}

		if !lastPersist.IsZero() {
			if wait := persistInterval - time.Since(lastPersist); wait > 0 {
				t := time.NewTimer(wait)
				select {
				case <-t.C:
				case <-s.progressFlush:
					// Flush requested: skip the throttle and persist pending now.
					t.Stop()
				}
			}
		}

		s.progressMu.Lock()
		if s.IsLeaseLost() || s.progressPending == nil {
			s.progressPending = nil
			s.progressRunning = false
			s.progressMu.Unlock()
			return
		}
		item := *s.progressPending
		s.progressPending = nil
		s.progressMu.Unlock()

		writeCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		started := time.Now()
		exp := ImageUnitLeaseExpiresAt(cfg)
		updated, err := s.svc.store.UpdateImageJobUnitProgressBatched(writeCtx, s.unitID, s.claimToken, item.stage, item.message, &exp)
		cancel()

		if err != nil {
			if s.svc.logger != nil {
				s.svc.logger.Warn("Failed to persist image unit progress",
					slog.String("unit_id", s.unitID),
					slog.String("error", err.Error()),
				)
			}
			continue
		}
		if updated == nil {
			if s.svc.logger != nil {
				s.svc.logger.Warn("Image unit progress rejected, lease lost",
					slog.String("unit_id", s.unitID),
					slog.String("parent_job_id", s.parentJobID),
					slog.String("worker_id", s.workerID),
				)
			}
			s.MarkLeaseLost()
			continue
		}

		s.NoteLeaseExtended(started)
		now := time.Now()
		s.progressMu.Lock()
		s.lastPersistAt = now
		shouldAgg := s.lastAggregateAt.IsZero() || now.Sub(s.lastAggregateAt) >= aggInterval
		if shouldAgg {
			s.lastAggregateAt = now
		}
		s.progressMu.Unlock()

		if shouldAgg {
			aggCtx, cancelAgg := context.WithTimeout(context.Background(), 10*time.Second)
			_, _ = s.svc.AggregateParentImageJob(aggCtx, s.parentJobID, false)
			cancelAgg()
		}
	}
}

// FlushProgressUpdates waits until all queued progress writes finish, waking the
// persist loop early so it skips its throttle instead of blocking unit completion.
func (s *ImageUnitSession) FlushProgressUpdates(ctx context.Context) error {
	for {
		s.progressMu.Lock()
		running := s.progressRunning
		done := s.progressDone
		s.progressMu.Unlock()
		if !running || done == nil {
			return nil
		}
		select {
		case s.progressFlush <- struct{}{}:
		default:
		}
		select {
		case <-done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// FlushProgressBeforeTerminal drains queued progress writes before moving the unit out of running.
func (s *ImageUnitSession) FlushProgressBeforeTerminal(suppressCancelled bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := s.FlushProgressUpdates(ctx); err != nil {
		if errors.Is(err, context.Canceled) && suppressCancelled {
			return
		}
		if s.svc.logger != nil {
			s.svc.logger.Warn("Progress flush before terminal write ended with error",
				slog.String("unit_id", s.unitID),
				slog.String("error", err.Error()),
			)
		}
	}
}

// Close ensures upstream cancellation and queued progress flush before returning.
func (s *ImageUnitSession) Close() {
	s.AbortUpstream()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_ = s.FlushProgressUpdates(ctx)
}
