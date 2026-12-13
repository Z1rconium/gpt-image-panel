package imagejobs

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/diagnostics"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/imagecost"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/utils"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/upstream"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/provider"
	ijstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/imagejobs"
)

func (e *unitExecution) writeRemoteCheckpoint(ctx context.Context, state map[string]any) error {
	wrote, err := e.svc.store.WriteImageJobUnitRemote(ctx, e.unitID, e.claimToken, state, true)
	if err != nil {
		return err
	}
	if !wrote {
		e.session.MarkLeaseLost()
		return ErrUnitLeaseLost
	}
	e.remote = state
	return nil
}

func (e *unitExecution) shouldCancelRemote(ctx context.Context) bool {
	row, err := e.svc.store.GetImageJobUnit(ctx, e.unitID)
	return err == nil && row != nil && row.Status == "cancelled"
}

func (e *unitExecution) completeUnitFromCheckpoint(ctx context.Context, state map[string]any) error {
	comp, _ := state["completion"].(map[string]any)
	result, _ := comp["result"].(map[string]any)
	if result == nil {
		result = map[string]any{"images": []any{}}
	}
	timings := make(map[string]float64)
	if rawT, ok := comp["stage_timings"].(map[string]any); ok {
		for k, v := range rawT {
			if f, ok := v.(float64); ok {
				timings[k] = f
			}
		}
	}
	dur, _ := comp["duration"].(string)
	compAt, _ := comp["completed_at"].(string)
	if compAt == "" {
		compAt = utils.UTCNow(time.Now().UTC())
	}
	var usage *imagecost.NormalizedUsage
	if rawU, ok := comp["usage"].(map[string]any); ok && rawU != nil {
		if b, merr := json.Marshal(rawU); merr == nil {
			var u imagecost.NormalizedUsage
			if json.Unmarshal(b, &u) == nil {
				usage = &u
			}
		}
	}
	var cost *imagecost.CostEstimate
	if rawC, ok := comp["cost"].(map[string]any); ok && rawC != nil {
		if b, merr := json.Marshal(rawC); merr == nil {
			var est imagecost.CostEstimate
			if json.Unmarshal(b, &est) == nil {
				cost = &est
			}
		}
	}

	e.svc.incMetric("image_jobs."+e.operation+".recovered_completion", 1)

	row, err := e.svc.store.CompleteImageJobUnit(
		ctx,
		e.unitID,
		e.claimToken,
		result,
		timings,
		dur,
		compAt,
		usage,
		cost,
	)
	if err != nil {
		return err
	}
	if row == nil {
		e.session.MarkLeaseLost()
		return ErrUnitLeaseLost
	}
	// A4: success counts only once the terminal write actually landed.
	e.svc.incMetric("image_jobs."+e.operation+".succeeded", 1)
	return nil
}

func (e *unitExecution) interruptUnknownSubmit(ctx context.Context, state map[string]any) {
	recorded := diagnostics.New(0)
	recorded.SetCode("submit_unknown")
	recFields := map[string]any{
		"attempts":       e.unit.Attempts,
		"recovery_count": e.unit.RecoveryCount,
	}
	if phase, ok := state["phase"].(string); ok && phase != "" {
		recFields["phase"] = phase
	}
	if subAt, ok := state["submitted_at"].(string); ok && subAt != "" {
		recFields["submitted_at"] = subAt
	}
	recorded.SetRecovery(recFields)
	recorded.RecordEvent("submit", "A provider submit may have been sent but its result was not recorded", "", "", nil, nil)
	e.svc.incMetric("image_jobs.unit_submit_unknown", 1)

	e.failUnit(ctx, unitOutcome{
		status:       "interrupted",
		stage:        "interrupted",
		message:      "Provider submit result is unknown; start a new generation to retry",
		errorText:    "Provider submit result is unknown: the worker stopped before recording the remote task, so no automatic resubmission was attempted",
		stageTimings: map[string]float64{},
		completedAt:  utils.UTCNow(time.Now().UTC()),
		diagnostics:  recorded.Payload(),
	})
}

func (e *unitExecution) recover(ctx context.Context) (bool, error) {
	if e.remote != nil && e.remotePhase == "results_ready" {
		if err := e.completeUnitFromCheckpoint(ctx, e.remote); err != nil {
			return false, err
		}
		return true, nil
	}
	if e.asyncProvider {
		switch e.remotePhase {
		case "submitting":
			hasIdempotencyKey := false
			if resolved, rerr := provider.ResolveProviderConfig(e.providerConfig); rerr == nil {
				idemKey, _ := e.remote["idempotency_key"].(string)
				hasIdempotencyKey = resolved.Submit.IdempotencyHeader != "" && strings.TrimSpace(idemKey) != ""
			}
			if !hasIdempotencyKey {
				e.interruptUnknownSubmit(ctx, e.remote)
				return true, nil
			}
		case "submitted":
			// Resume polling/result using AsyncRemote in ExecutionHooks.
		case "":
			if e.unit.Attempts > 1 {
				e.interruptUnknownSubmit(ctx, nil)
				return true, nil
			}
		}
	}
	return false, nil
}

func (e *unitExecution) start(ctx context.Context) error {
	startStage := "starting_generation"
	startMessage := "Starting image generation"
	if e.operation == "edit" {
		startStage = "starting_edit"
		startMessage = "Starting image edit"
	}

	cfg := e.svc.cfgStore.Load()
	started := time.Now()
	exp := ImageUnitLeaseExpiresAt(cfg)
	updated, err := e.svc.store.UpdateImageJobUnitProgress(ctx, e.unitID, e.claimToken, startStage, startMessage, &exp)
	if err != nil {
		return err
	}
	if updated == nil {
		e.session.MarkLeaseLost()
		return ErrUnitLeaseLost
	}
	e.session.NoteLeaseExtended(started)

	op := e.operation
	now := utils.UTCNow(time.Now().UTC())
	_, err = e.svc.StoreGenerateJob(ctx, e.parentJobID, func(cur *ijstore.JobRecord) *ijstore.JobRecord {
		next := *cur
		next.Status = "running"
		next.Stage = &startStage
		next.Message = &startMessage
		next.Operation = &op
		if next.StartedAt == nil {
			next.StartedAt = &now
		}
		return &next
	}, false)
	if err != nil {
		return err
	}
	if e.parent != nil && e.parent.N != nil && *e.parent.N > 1 {
		_, _ = e.svc.AggregateParentImageJob(ctx, e.parentJobID, true)
	}
	e.svc.incMetric("image_jobs."+e.operation+".started", 1)
	return nil
}

// buildPreviewDataURL constructs a data: URL for one streamed partial frame in
// a single pre-sized buffer (prefix + base64 payload appended in place),
// instead of base64-encoding and then re-copying the result through Sprintf.

func (e *unitExecution) runUpstream(callCtx context.Context) ([]upstream.RawImageArtifact, error) {
	var (
		previewFn    upstream.PreviewFunc
		previewB64Fn upstream.PreviewB64Func
	)
	if e.genReq.Stream {
		e.svc.incMetric("image_job.streaming_requested", 1)
		previewSeq := 0
		unitIndex := e.unit.UnitIndex
		publish := func(partialIdx int, mimeType, dataURL string, callIdx int) {
			previewSeq++
			e.svc.PublishPreview(PreviewFrame{
				JobID:             e.parentJobID,
				UnitIndex:         unitIndex,
				CallIndex:         callIdx,
				PartialImageIndex: partialIdx,
				Sequence:          previewSeq,
				MimeType:          mimeType,
				DataURL:           dataURL,
			})
		}
		previewFn = func(partialIdx int, mimeType string, imgBytes []byte, callIdx int) {
			publish(partialIdx, mimeType, buildPreviewDataURL(mimeType, imgBytes), callIdx)
		}
		previewB64Fn = func(partialIdx int, mimeType, b64Payload string, callIdx int) {
			publish(partialIdx, mimeType, buildPreviewDataURLFromB64(mimeType, b64Payload), callIdx)
		}
	}

	var presetPtr *string
	if e.apiPresetName != "" {
		v := e.apiPresetName
		presetPtr = &v
	}

	if e.operation == "edit" {
		e.editImageSources = nil
		e.editMaskSource = nil
		e.editMarkupSource = nil
		e.editMaskCoverage = nil
		e.editMaskApplied = false
		e.editMarkupApplied = false
		for _, rawSrc := range e.unit.EditSources {
			src := EditSourceFromPayload(rawSrc)
			upSrc := upstream.ImageEditSource{
				TempPath:    src.TempPath,
				Filename:    src.Filename,
				ContentType: src.ContentType,
				ByteSize:    src.ByteSize,
				Width:       src.Width,
				Height:      src.Height,
			}
			switch src.Role {
			case "mask":
				cp := upSrc
				e.editMaskSource = &cp
				e.editMaskApplied = true
				e.editMaskCoverage = src.Coverage
			case "markup":
				cp := upSrc
				e.editMarkupSource = &cp
				e.editMarkupApplied = true
			default:
				e.editImageSources = append(e.editImageSources, upSrc)
			}
		}
		if len(e.editImageSources) == 0 {
			return nil, &upstream.UpstreamAPIError{Message: "At least one edit source image is required"}
		}
	}

	hooks := upstream.ExecutionHooks{
		Progress:    e.session.Progress,
		Preview:     previewFn,
		PreviewB64:  previewB64Fn,
		StageTimer:  e.stageTimer,
		UsageSink:   e.usageSink,
		Diagnostics: e.diagnostics,
	}
	if e.asyncProvider {
		hooks.AsyncRemote = e.remote
		hooks.Checkpoint = e.writeRemoteCheckpoint
		hooks.ShouldCancelRemote = e.shouldCancelRemote
	}

	if e.operation == "edit" {
		if e.asyncProvider {
			return e.svc.upstream.CallImageProviderEditAPI(
				callCtx,
				e.apiURL,
				e.apiKey,
				e.editReq,
				e.editImageSources,
				presetPtr,
				e.socks5Proxy,
				e.providerConfig,
				e.editMaskSource,
				e.editMarkupSource,
				e.editMaskCoverage,
				e.promptGuard,
				hooks,
			)
		}
		return e.svc.upstream.CallImageEditAPI(
			callCtx,
			e.apiURL,
			e.apiKey,
			e.editReq,
			e.editImageSources,
			presetPtr,
			e.socks5Proxy,
			e.genReq.Stream,
			e.genReq.PartialImages,
			e.editMaskSource,
			e.editMarkupSource,
			e.editMaskCoverage,
			e.promptGuard,
			hooks,
		)
	}

	return e.svc.upstream.CallImageGenerationAPI(
		callCtx,
		e.apiURL,
		e.apiKey,
		e.apiPath,
		e.genReq,
		presetPtr,
		e.socks5Proxy,
		e.genReq.Stream,
		e.genReq.PartialImages,
		e.promptGuard,
		e.providerConfig,
		hooks,
	)
}
