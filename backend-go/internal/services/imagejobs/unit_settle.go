package imagejobs

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/redaction"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/utils"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/upstream"
	ijstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/imagejobs"
)

func (e *unitExecution) complete(ctx context.Context, artifacts []upstream.RawImageArtifact) error {
	cfg := e.svc.cfgStore.Load()
	maxPixels := int64(100_000_000)
	maxFileBytes := int64(50 * 1024 * 1024)
	if cfg != nil {
		if cfg.MaxImagePixels > 0 {
			maxPixels = int64(cfg.MaxImagePixels)
		}
		if cfg.MaxFileSizeMB > 0 {
			maxFileBytes = int64(cfg.MaxFileSizeMB) * 1024 * 1024
		}
	}

	elapsed := time.Since(e.startedAt).Seconds()
	duration := fmt.Sprintf("%.2fs", elapsed)
	completedAt := utils.BeijingNow(time.Now())
	nVal := e.genReq.N
	if e.parent != nil && e.parent.N != nil && *e.parent.N > 0 {
		nVal = *e.parent.N
	}

	resultImages := make([]map[string]any, 0, len(artifacts))
	for i, art := range artifacts {
		item, err := e.settleArtifact(ctx, i, len(artifacts), art, duration, completedAt, nVal, maxFileBytes, maxPixels)
		if err != nil {
			return err
		}
		resultImages = append(resultImages, item)
	}
	if e.svc.kickThumbnail != nil {
		e.svc.kickThumbnail()
	}

	if err := e.session.FlushProgressUpdates(ctx); err != nil {
		return err
	}
	if err := e.session.RaiseIfLeaseLost(); err != nil {
		return err
	}

	timings := e.stageTimer.Snapshot()
	usage, cost := e.computeUsageAndCost(true)
	// A4: success was counted (and duration observed) before the cancel
	// check and the fenced terminal write, so a unit cancelled or
	// fence-rejected during settlement still counted as succeeded. Both now
	// happen only after the token-protected terminal write lands; cancel,
	// lease loss and failure keep their own counters.
	if usage == nil {
		e.svc.incMetric("image_job.usage_missing", 1)
	}
	if cost != nil && !cost.Complete {
		e.svc.incMetric("image_job.cost_unknown_rate", 1)
	}

	if e.parentWasCancelled(ctx) {
		e.failUnit(ctx, unitOutcome{
			status:       "cancelled",
			stage:        "cancelled",
			message:      "Generation job cancelled",
			errorText:    "Generation job cancelled",
			stageTimings: timings,
			duration:     duration,
			completedAt:  completedAt,
			usage:        usage,
			cost:         cost,
			diagnostics:  e.unitDiagnosticsPayload(),
		})
		return nil
	}

	// Stage results_ready before terminal completion so crash recovery never re-runs upstream.
	staged := make(map[string]any, len(e.remote)+2)
	for k, v := range e.remote {
		staged[k] = v
	}
	staged["phase"] = "results_ready"
	staged["completion"] = map[string]any{
		"result":        map[string]any{"images": resultImages},
		"stage_timings": timings,
		"duration":      duration,
		"completed_at":  completedAt,
		"usage":         usage,
		"cost":          cost,
	}
	if err := e.writeRemoteCheckpoint(ctx, staged); err != nil {
		return err
	}

	// P1-1: the unit terminal write re-checks the claim fence (token, lease
	// validity, parent not cancelled) in the same transaction, so a worker
	// that lost the unit cannot mark a result it no longer owns.
	commitStarted := time.Now()
	_, committed, err := e.svc.store.CommitUnitResultFenced(
		ctx,
		e.unitID,
		e.claimToken,
		nil,
		ijstore.UnitTerminal{
			Result:       map[string]any{"images": resultImages},
			StageTimings: timings,
			Duration:     duration,
			CompletedAt:  completedAt,
			Usage:        usage,
			Cost:         cost,
		},
	)
	e.stageTimer.ObserveSince("unit_commit", commitStarted)
	if err != nil {
		return err
	}
	if !committed {
		// The fence rejected the terminal write: the claim expired or the
		// parent was cancelled between the pre-checks and the commit.
		if e.parentWasCancelled(ctx) {
			e.failUnit(ctx, unitOutcome{
				status:       "cancelled",
				stage:        "cancelled",
				message:      "Generation job cancelled",
				errorText:    "Generation job cancelled",
				stageTimings: timings,
				duration:     duration,
				completedAt:  completedAt,
				usage:        usage,
				cost:         cost,
				diagnostics:  e.unitDiagnosticsPayload(),
			})
			return nil
		}
		e.session.MarkLeaseLost()
		return ErrUnitLeaseLost
	}
	// A4: the duration metric and the new commit-latency metric cover the
	// whole settle path — post-processing, saving and the fenced commit —
	// not just the time before settlement began.
	totalElapsed := time.Since(e.startedAt).Seconds()
	e.svc.incMetric("image_jobs."+e.operation+".succeeded", 1)
	if e.svc.metrics != nil {
		e.svc.metrics.ObserveMs("image_job.duration", totalElapsed*1000.0)
		e.svc.metrics.ObserveMs("image_job.commit_ms", float64(time.Since(commitStarted).Nanoseconds())/1e6)
		for stage, ms := range timings {
			e.svc.metrics.ObserveMs("image_job.stage."+stage, ms)
		}
	}
	return nil
}

func (e *unitExecution) cancel() {
	e.session.AbortUpstream()
	bgCtx, cancelBg := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelBg()

	duration := fmt.Sprintf("%.2fs", time.Since(e.startedAt).Seconds())
	timings := e.stageTimingsSnapshot()
	usage, cost := e.computeUsageAndCost(false)
	e.session.FlushProgressBeforeTerminal(true)

	if e.asyncProvider {
		// Leave checkpoint intact for lease-expiry recovery or already-marked DB cancellation.
		row, err := e.svc.store.GetImageJobUnit(bgCtx, e.unitID)
		if err == nil && row != nil && row.Status == "cancelled" {
			e.svc.incMetric("image_jobs."+e.operation+".cancelled", 1)
		} else {
			e.svc.incMetric("image_jobs.unit_recovery_pending", 1)
		}
		if e.svc.logger != nil {
			e.svc.logger.Warn("Mapped provider unit stopped without terminal write; recovery owns it",
				slog.String("unit_id", e.unitID),
				slog.String("parent_job_id", e.parentJobID),
				slog.String("worker_id", e.workerID),
			)
		}
		return
	}

	e.svc.incMetric("image_jobs."+e.operation+".cancelled", 1)
	e.failUnit(bgCtx, unitOutcome{
		status:       "cancelled",
		stage:        "cancelled",
		message:      "Generation job cancelled",
		errorText:    "Generation job cancelled",
		stageTimings: timings,
		duration:     duration,
		completedAt:  utils.UTCNow(time.Now().UTC()),
		usage:        usage,
		cost:         cost,
	})
}

func (e *unitExecution) fail(ctx context.Context, err error) {
	bgCtx := ctx
	var cancelBg context.CancelFunc
	if ctx.Err() != nil {
		bgCtx, cancelBg = context.WithTimeout(context.Background(), 10*time.Second)
		defer cancelBg()
	}

	errMsg := redaction.RedactSensitiveText(err.Error(), e.apiKey, e.socks5Proxy)
	status := "error"
	if upstream.AsUpstreamError(err) {
		status = "upstream_error"
	}
	elapsed := time.Since(e.startedAt).Seconds()
	duration := fmt.Sprintf("%.2fs", elapsed)
	timings := e.stageTimingsSnapshot()
	usage, cost := e.computeUsageAndCost(false)

	cancelled := e.parentWasCancelled(bgCtx)
	if !cancelled {
		e.svc.incMetric("image_jobs."+e.operation+".failed", 1)
		if e.svc.metrics != nil {
			e.svc.metrics.ObserveMs("image_job.duration", elapsed*1000.0)
			for stage, ms := range timings {
				e.svc.metrics.ObserveMs("image_job.stage."+stage, ms)
			}
		}
		if e.svc.logger != nil {
			e.svc.logger.Error("Image unit failed",
				slog.String("unit_id", e.unitID),
				slog.String("parent_job_id", e.parentJobID),
				slog.String("worker_id", e.workerID),
				slog.String("status", status),
				slog.String("error", errMsg),
			)
		}
	}

	e.session.FlushProgressBeforeTerminal(false)
	if e.session.IsLeaseLost() {
		e.logLeaseLost()
		return
	}

	if cancelled {
		e.failUnit(bgCtx, unitOutcome{
			status:       "cancelled",
			stage:        "cancelled",
			message:      "Generation job cancelled",
			errorText:    "Generation job cancelled",
			stageTimings: timings,
			duration:     duration,
			completedAt:  utils.UTCNow(time.Now().UTC()),
			usage:        usage,
			cost:         cost,
			diagnostics:  e.unitDiagnosticsPayload(),
		})
		return
	}

	failStage := "generation_failed"
	if e.operation == "edit" {
		failStage = "edit_failed"
	}
	e.failUnit(bgCtx, unitOutcome{
		status:       status,
		stage:        failStage,
		message:      errMsg,
		errorText:    errMsg,
		stageTimings: timings,
		duration:     duration,
		completedAt:  utils.UTCNow(time.Now().UTC()),
		usage:        usage,
		cost:         cost,
		diagnostics:  e.unitDiagnosticsPayload(),
	})
}

func (e *unitExecution) failUnit(ctx context.Context, outcome unitOutcome) {
	if _, err := e.svc.store.FailImageJobUnit(
		ctx,
		e.unitID,
		e.claimToken,
		outcome.status,
		outcome.stage,
		outcome.message,
		outcome.errorText,
		outcome.stageTimings,
		outcome.duration,
		outcome.completedAt,
		outcome.usage,
		outcome.cost,
		outcome.diagnostics,
	); err != nil && e.svc.logger != nil {
		e.svc.logger.Warn("FailImageJobUnit error",
			slog.String("unit_id", e.unitID),
			slog.String("error", err.Error()),
		)
	}
}

func (e *unitExecution) cleanup() {
	e.session.Close()
	bgCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if e.session.IsLeaseLost() {
		if row, err := e.svc.store.GetGenerateJob(bgCtx, e.parentJobID); err == nil && row != nil {
			e.svc.PublishGenerateJobRow(bgCtx, row, false)
		}
		return
	}
	// Free finished unit previews immediately rather than waiting for the last sibling unit.
	e.svc.ClearUnitPreviews(e.parentJobID, e.unit.UnitIndex)
	// Throttle intermediate parent aggregation while sibling units are still active:
	// finishing bursts stay O(1), while non-streaming multi-unit jobs still surface
	// completed images promptly instead of blocking behind a slow sibling HTTP call.
	if active, err := e.svc.store.HasActiveImageJobUnits(bgCtx, e.parentJobID); err == nil && active {
		if !e.svc.markIntermediateAggregateIfDue(e.parentJobID, time.Second) {
			return
		}
	}
	if _, err := e.svc.AggregateParentImageJob(bgCtx, e.parentJobID, true); err != nil && e.svc.logger != nil {
		e.svc.logger.Warn("Failed to aggregate parent image job",
			slog.String("parent_job_id", e.parentJobID),
			slog.String("error", err.Error()),
		)
	}
}
