package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/agentrefs"
	coreerrors "github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/errors"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/redaction"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/agentclient"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/generation"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/imagejobs"
	agentstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/agent"
	ijstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/imagejobs"
	settingsstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/settings"
)

const (
	ImagePollMinInterval = 500 * time.Millisecond
	ImagePollMaxInterval = 2 * time.Second
	MaxRefsPerImage      = 8
	MaxInvalidToolCalls  = 2
)

var refTagReplaceRe = regexp.MustCompile(`<ref\s+id="(round-\d+-(?:image|input)-\d+)"\s*/>`)

func itemErrorMap(itemID, message string) map[string]any {
	return map[string]any{"id": itemID, "status": "error", "error": message}
}

func extractJobImageID(view *generation.GenerateJobStatus) string {
	if view == nil {
		return ""
	}
	if len(view.Images) > 0 && view.Images[0].ImageID != "" {
		return view.Images[0].ImageID
	}
	if view.ImageID != nil && *view.ImageID != "" {
		return *view.ImageID
	}
	return ""
}

type imageJobCancellationService interface {
	ResolveGenerateJobView(ctx context.Context, jobID string) (*generation.GenerateJobStatus, error)
	CancelJob(ctx context.Context, jobID string) error
}

// ToolExecutor manages Agent tool authorization, `generate_image_batch` execution, and job cancellation cleanup.
type ToolExecutor struct {
	run              *RunContext
	cancellationJobs imageJobCancellationService
	mu               sync.Mutex
	imagesCreated    int
	invalidStreak    int
	batchBlocks      map[string]map[string]any
}

// NewToolExecutor constructs a ToolExecutor bound to run.
func NewToolExecutor(run *RunContext) *ToolExecutor {
	te := &ToolExecutor{
		run:         run,
		batchBlocks: make(map[string]map[string]any),
	}
	if run != nil {
		te.cancellationJobs = run.imageJobs
	}
	return te
}

// ImageToolsAllowed returns the frozen per-turn `capabilities.image_tools` flag (default true).
func (te *ToolExecutor) ImageToolsAllowed() bool {
	snap := te.run.turn.ExecutionSnapshot
	if snap == nil {
		return true
	}
	caps, ok := snap["capabilities"].(map[string]any)
	if !ok {
		return true
	}
	if allow, ok := caps["image_tools"].(bool); ok {
		return allow
	}
	return true
}

// BeginCall emits a `batch_params` block in `streaming` state when `generate_image_batch` starts.
func (te *ToolExecutor) BeginCall(ctx context.Context, ev agentclient.ToolCallStarted) error {
	if ev.Name != ToolGenerateImageBatch {
		return nil
	}
	blk := map[string]any{
		"id":      te.run.events.NextBlockID("p"),
		"type":    "batch_params",
		"call_id": ev.CallID,
		"status":  "streaming",
		"items":   []map[string]any{},
	}
	te.mu.Lock()
	te.batchBlocks[ev.CallID] = blk
	te.mu.Unlock()
	return te.run.events.UpsertBlock(ctx, blk)
}

// ExecuteCall validates arguments and dispatches one tool call, returning serialized JSON output and created image rows.
func (te *ToolExecutor) ExecuteCall(ctx context.Context, call agentclient.ToolCallComplete) (string, []agentstore.ImageRecord, error) {
	if !te.ImageToolsAllowed() {
		b, _ := json.Marshal(map[string]any{"error": "Image tools are not enabled for this turn."})
		return string(b), nil, nil
	}
	te.mu.Lock()
	blk := te.batchBlocks[call.CallID]
	te.mu.Unlock()

	cfg := te.run.cfg
	parsed, err := ParseToolArguments(cfg, call.Name, call.ArgumentsJSON)
	if err != nil {
		te.mu.Lock()
		te.invalidStreak++
		streak := te.invalidStreak
		te.mu.Unlock()
		if blk != nil {
			updated := cloneBlock(blk)
			updated["status"] = "invalid"
			te.mu.Lock()
			te.batchBlocks[call.CallID] = updated
			te.mu.Unlock()
			if uerr := te.run.events.UpsertBlock(ctx, updated); uerr != nil {
				return "", nil, uerr
			}
		}
		if streak >= MaxInvalidToolCalls {
			return "", nil, &TurnFailed{Message: "The model sent invalid tool arguments repeatedly."}
		}
		b, _ := json.Marshal(map[string]any{"error": err.Error()})
		return string(b), nil, nil
	}

	te.mu.Lock()
	te.invalidStreak = 0
	te.mu.Unlock()

	if _, isCont := parsed.(ContinueRequest); isCont {
		b, _ := json.Marshal(map[string]any{"ok": true})
		return string(b), nil, nil
	}

	batchImgs := parsed.([]BatchImage)
	if blk == nil {
		blk = map[string]any{
			"id":      te.run.events.NextBlockID("p"),
			"type":    "batch_params",
			"call_id": call.CallID,
			"status":  "ready",
			"items":   []map[string]any{},
		}
	} else {
		blk = cloneBlock(blk)
		blk["status"] = "ready"
	}
	itemsPayload := make([]map[string]any, 0, len(batchImgs))
	for _, img := range batchImgs {
		itemsPayload = append(itemsPayload, map[string]any{"id": img.ID, "prompt": img.Prompt})
	}
	blk["items"] = itemsPayload
	te.mu.Lock()
	te.batchBlocks[call.CallID] = blk
	te.mu.Unlock()
	if err := te.run.events.UpsertBlock(ctx, blk); err != nil {
		return "", nil, err
	}
	return te.runBatch(ctx, call.CallID, batchImgs)
}

type batchImagePlan struct {
	img     BatchImage
	row     agentstore.ImageRecord
	refRows []agentstore.ImageRecord
	block   map[string]any
}

type batchImageOutcome struct {
	result  map[string]any
	settled *agentstore.ImageRecord
	err     error
}

func (te *ToolExecutor) runBatch(ctx context.Context, callID string, images []BatchImage) (string, []agentstore.ImageRecord, error) {
	maxPerTurn := 12
	if te.run.cfg != nil && te.run.cfg.AgentMaxImagesPerTurn > 0 {
		maxPerTurn = te.run.cfg.AgentMaxImagesPerTurn
	}
	te.mu.Lock()
	remaining := maxPerTurn - te.imagesCreated
	te.mu.Unlock()
	if len(images) > remaining {
		msg := fmt.Sprintf("Only %d more image(s) can be created in this turn. Explain this to the user instead of generating more.", max(0, remaining))
		b, _ := json.Marshal(map[string]any{"error": msg})
		return string(b), nil, nil
	}

	results := make(map[string]map[string]any, len(images))
	var plans []batchImagePlan
	var pathSet map[string]bool

	for _, img := range images {
		if err := te.run.checkCancel(ctx); err != nil {
			return "", nil, err
		}
		labels := agentrefs.ExtractRefTags(img.Prompt)
		if len(labels) > MaxRefsPerImage {
			results[img.ID] = itemErrorMap(img.ID, fmt.Sprintf("At most %d references per image.", MaxRefsPerImage))
			continue
		}
		var refRows []agentstore.ImageRecord
		var problem string
		for _, label := range labels {
			row, err := te.run.store.GetImageByLabel(ctx, te.run.conversationID, label)
			if err != nil {
				return "", nil, err
			}
			if pathSet == nil {
				tid := te.run.turnID
				pIDs, pErr := te.run.store.PathTurnIDs(ctx, te.run.conversationID, &tid)
				if pErr != nil {
					return "", nil, pErr
				}
				pathSet = make(map[string]bool, len(pIDs))
				for _, id := range pIDs {
					pathSet[id] = true
				}
			}
			if row != nil && !pathSet[row.TurnID] {
				row = nil
			}
			if row == nil || row.Status != "succeeded" || row.ImageID == nil || *row.ImageID == "" {
				problem = fmt.Sprintf(
					"Reference %s is not available: it is unknown, deleted, or not created yet. If it depends on an image from this same call, generate that image first, then call continue_generation.",
					label,
				)
				break
			}
			refRows = append(refRows, *row)
		}
		if problem != "" {
			results[img.ID] = itemErrorMap(img.ID, problem)
			continue
		}

		mode := "generate"
		if len(refRows) > 0 {
			mode = "edit"
		}
		inserted, err := te.run.store.InsertPendingOutputImage(
			ctx,
			te.run.conversationID, te.run.turnID, te.run.messageID, te.run.roundNo,
			img.ID, img.Prompt, mode, te.run.ownerForWrite(),
		)
		if err != nil {
			te.run.handleStoreErr(err)
			return "", nil, err
		}
		te.mu.Lock()
		te.imagesCreated++
		te.mu.Unlock()

		srcRefs := make([]string, len(refRows))
		for i, rr := range refRows {
			srcRefs[i] = rr.RefLabel
		}
		blk := map[string]any{
			"id":            te.run.events.NextBlockID("i"),
			"type":          "image_task",
			"path_round_no": te.run.pathRoundNo,
			"call_id":       callID,
			"item_id":       img.ID,
			"ref_label":     inserted.RefLabel,
			"round_no":      inserted.RoundNo,
			"image_index":   inserted.ImageIndex,
			"job_id":        nil,
			"prompt":        img.Prompt,
			"mode":          mode,
			"source_refs":   srcRefs,
			"status":        "pending",
			"stage":         "queued",
			"error":         nil,
			"image_id":      nil,
			"filename":      nil,
		}
		if err := te.run.events.UpsertBlock(ctx, blk); err != nil {
			return "", nil, err
		}
		plans = append(plans, batchImagePlan{img: img, row: *inserted, refRows: refRows, block: blk})
	}

	outcomes := make([]batchImageOutcome, len(plans))
	var wg sync.WaitGroup
	for i, plan := range plans {
		wg.Add(1)
		go func(idx int, p batchImagePlan) {
			defer wg.Done()
			res, settled, err := te.runImage(ctx, p.img, p.row, p.refRows, p.block)
			outcomes[idx] = batchImageOutcome{result: res, settled: settled, err: err}
		}(i, plan)
	}
	wg.Wait()

	for _, out := range outcomes {
		if out.err != nil {
			var tc *TurnCancelled
			if errors.As(out.err, &tc) || errors.Is(out.err, context.Canceled) {
				return "", nil, out.err
			}
		}
	}

	var succeeded []agentstore.ImageRecord
	for i, plan := range plans {
		out := outcomes[i]
		if out.err != nil {
			if te.run.logger != nil {
				te.run.logger.Error("Agent image task crashed", slog.String("error", out.err.Error()))
			}
			results[plan.img.ID] = itemErrorMap(plan.img.ID, "The image task failed unexpectedly.")
			continue
		}
		results[plan.img.ID] = out.result
		if out.settled != nil && out.settled.Status == "succeeded" {
			succeeded = append(succeeded, *out.settled)
		}
	}

	ordered := make([]map[string]any, 0, len(images))
	for _, img := range images {
		ordered = append(ordered, results[img.ID])
	}
	rawOut, _ := json.Marshal(ordered)
	return string(rawOut), succeeded, nil
}

func sendPromptForImageJob(prompt string, labels []string) string {
	pos := make(map[string]int, len(labels))
	for i, label := range labels {
		pos[label] = i + 1
	}
	replaced := refTagReplaceRe.ReplaceAllStringFunc(prompt, func(match string) string {
		sub := refTagReplaceRe.FindStringSubmatch(match)
		n := 1
		if len(sub) >= 2 {
			if p, ok := pos[sub[1]]; ok {
				n = p
			}
		}
		return fmt.Sprintf("[image %d]", n)
	})
	return strings.TrimSpace(agentrefs.StripRefTags(replaced))
}

func (te *ToolExecutor) runImage(
	ctx context.Context,
	img BatchImage,
	row agentstore.ImageRecord,
	refRows []agentstore.ImageRecord,
	block map[string]any,
) (map[string]any, *agentstore.ImageRecord, error) {
	imgParams := te.run.turn.ImageParams
	sizeStr, _ := imgParams["size"].(string)
	if sizeStr == "" {
		sizeStr = "auto"
	}
	qualStr, _ := imgParams["quality"].(string)
	if qualStr == "" {
		qualStr = "auto"
	}
	fmtStr, _ := imgParams["output_format"].(string)
	if fmtStr == "" {
		fmtStr = "png"
	}

	labels := make([]string, len(refRows))
	for i, rr := range refRows {
		labels[i] = rr.RefLabel
	}
	sendPrompt := sendPromptForImageJob(img.Prompt, labels)

	var presetPtr *string
	var snapshotRec *settingsstore.PresetRecord
	if imgBinding, ok := te.run.turn.ExecutionSnapshot["image"].(map[string]any); ok && imgBinding != nil {
		if pid, ok := imgBinding["preset_id"].(string); ok && pid != "" {
			pCopy := pid
			presetPtr = &pCopy
			rawSnap, hasSnap := imgBinding["preset"].(map[string]any)
			if !hasSnap || rawSnap == nil {
				return te.failImage(ctx, img, row, block, "This older turn has no image preset configuration snapshot. Start a new turn to create images.")
			}
			snapshotRec = imagejobs.PresetSnapshotFromMap(rawSnap)
		}
	}

	baseGenReq := generation.GenerateRequest{
		Prompt:       sendPrompt,
		Size:         sizeStr,
		Quality:      qualStr,
		OutputFormat: fmtStr,
		APIPresetID:  presetPtr,
	}

	var staged []imagejobs.EditImageSource
	cleanupSources := func() {
		if len(staged) > 0 {
			imagejobs.CleanupEditSources(staged)
			staged = nil
		}
	}

	var secretVals []string
	if te.run.cfg != nil {
		secretVals = te.run.cfg.ActiveSecretValues()
	}

	if err := te.run.checkCancel(ctx); err != nil {
		return nil, nil, err
	}

	var jobResp generation.GenerateJobResponse
	if len(refRows) > 0 {
		editReq, verr := generation.NormalizeEditRequest(&generation.EditRequest{GenerateRequest: baseGenReq}, "")
		if verr != nil {
			return te.failImage(ctx, img, row, block, redaction.RedactSensitiveText(verr.Error(), secretVals...))
		}
		reservation, rerr := te.run.imageJobs.AcquireEditUploadReservation(ctx, 0)
		if rerr != nil {
			return te.handleQueueError(ctx, img, row, block, rerr, secretVals)
		}
		// Every pre-handoff return releases capacity after its staged files have
		// been cleaned. A successful enqueue deletes the row atomically, making
		// this deferred release a no-op.
		defer reservation.Release()
		for _, rr := range refRows {
			gid := ""
			if rr.ImageID != nil {
				gid = *rr.ImageID
			}
			src, serr := te.run.imageJobs.ReadGalleryEditSource(ctx, gid, nil, reservation)
			if serr != nil {
				cleanupSources()
				return te.handleQueueError(ctx, img, row, block, serr, secretVals)
			}
			staged = append(staged, src)
		}
		if err := te.run.checkCancel(ctx); err != nil {
			cleanupSources()
			return nil, nil, err
		}
		enqueueCtx, cancelEnq := context.WithTimeout(context.Background(), 15*time.Second)
		inputs := &imagejobs.EditInputs{Sources: staged, UploadReservation: reservation}
		resp, qerr := te.run.imageJobs.QueueAgentEdit(enqueueCtx, editReq, inputs, snapshotRec, te.run.turnID, te.run.conversationID, te.run.linkImageJob(row.ID))
		cancelEnq()
		if qerr != nil {
			cleanupSources()
			reservation.Release()
			return te.handleQueueError(ctx, img, row, block, qerr, secretVals)
		}
		// The formal job now owns both the files and the reservation row.
		reservation.Release()
		staged = nil
		jobResp = resp
	} else {
		genReq, verr := generation.NormalizeGenerateRequest(&baseGenReq, "")
		if verr != nil {
			return te.failImage(ctx, img, row, block, redaction.RedactSensitiveText(verr.Error(), secretVals...))
		}
		enqueueCtx, cancelEnq := context.WithTimeout(context.Background(), 15*time.Second)
		resp, qerr := te.run.imageJobs.QueueAgentGeneration(enqueueCtx, genReq, snapshotRec, te.run.turnID, te.run.conversationID, te.run.linkImageJob(row.ID))
		cancelEnq()
		if qerr != nil {
			return te.handleQueueError(ctx, img, row, block, qerr, secretVals)
		}
		jobResp = resp
	}

	if err := te.run.checkCancel(ctx); err != nil {
		// finalize always runs for a non-completed turn and performs the
		// authoritative cancellation/re-read through CancelPendingImages.
		return nil, nil, err
	}

	blk := cloneBlock(block)
	blk["job_id"] = jobResp.JobID
	if err := te.run.events.UpsertBlock(ctx, blk); err != nil {
		return nil, nil, err
	}

	res, settled, view, err := te.awaitImageJob(ctx, jobResp.JobID, blk, img, row, secretVals)
	if err != nil {
		return nil, nil, err
	}
	if view == nil {
		return res, settled, nil
	}
	return te.settleImageJob(ctx, img, row, blk, view, secretVals)
}

func (te *ToolExecutor) handleQueueError(
	ctx context.Context,
	img BatchImage,
	row agentstore.ImageRecord,
	block map[string]any,
	qerr error,
	secretVals []string,
) (map[string]any, *agentstore.ImageRecord, error) {
	var domErr *coreerrors.DomainError
	if errors.As(qerr, &domErr) {
		detail := domErr.Detail
		if detail == "" {
			detail = domErr.Error()
		}
		return te.failImage(ctx, img, row, block, redaction.RedactSensitiveText(detail, secretVals...))
	}
	if te.run.logger != nil {
		te.run.logger.Error("Agent could not queue an image job", slog.String("error", qerr.Error()))
	}
	return te.failImage(ctx, img, row, block, "The image job could not be queued.")
}

func (te *ToolExecutor) awaitImageJob(
	ctx context.Context,
	jobID string,
	block map[string]any,
	img BatchImage,
	row agentstore.ImageRecord,
	secretVals []string,
) (map[string]any, *agentstore.ImageRecord, *generation.GenerateJobStatus, error) {
	timeoutSec := 900
	if te.run.cfg != nil && te.run.cfg.AgentImageJobTimeoutSeconds > 0 {
		timeoutSec = te.run.cfg.AgentImageJobTimeoutSeconds
	}
	deadline := time.Now().Add(time.Duration(timeoutSec) * time.Second)
	delay := ImagePollMinInterval
	lastStage, _ := block["stage"].(string)

	// Wait on job events instead of polling per image: batch generation used
	// to run one polling goroutine per image (12 images x 4 turns could hold
	// dozens of goroutines re-reading the same SQLite rows), while the keyed
	// feed wakes every waiter with one in-process publish. The timed backoff
	// below stays as the fallback for missed events (e.g. cross-instance
	// transitions observed only through the feed poller).
	wakeCh, unsubscribe := te.run.imageJobs.SubscribeJobEvents(ctx, jobID)
	defer unsubscribe()

	for {
		if err := te.run.checkCancel(ctx); err != nil {
			return nil, nil, nil, err
		}
		view, err := te.run.imageJobs.ResolveGenerateJobView(ctx, jobID)
		if err != nil {
			return nil, nil, nil, err
		}
		if view == nil {
			res, settled, ferr := te.failImage(ctx, img, row, block, "The image job disappeared.")
			return res, settled, nil, ferr
		}
		stage := view.Status
		if view.Stage != nil && *view.Stage != "" {
			stage = *view.Stage
		}
		if stage == "" {
			stage = "queued"
		}
		if stage != lastStage {
			lastStage = stage
			block["stage"] = stage
			if uerr := te.run.events.UpsertBlock(ctx, block); uerr != nil {
				return nil, nil, nil, uerr
			}
		}
		if !ijstore.ActiveStatuses[view.Status] {
			return nil, nil, view, nil
		}
		if time.Now().After(deadline) || time.Now().Equal(deadline) {
			block["status"] = "pending"
			block["error"] = nil
			if uerr := te.run.events.UpsertBlock(ctx, block); uerr != nil {
				return nil, nil, nil, uerr
			}
			return map[string]any{
				"id":     img.ID,
				"status": "still_running",
				"note":   "Waiting ended; the image job is still running and will appear in the gallery.",
			}, nil, nil, nil
		}

		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, nil, nil, te.run.checkCancel(ctx)
		case <-te.run.cancelCh:
			timer.Stop()
			return nil, nil, nil, &TurnCancelled{}
		case <-wakeCh:
			timer.Stop()
			// Coalesce any queued burst into one confirmation read.
			for {
				select {
				case <-wakeCh:
					continue
				default:
				}
				break
			}
		case <-timer.C:
		}
		delay = min(ImagePollMaxInterval, time.Duration(float64(delay)*1.5))
	}
}

func (te *ToolExecutor) settleImageJob(
	ctx context.Context,
	img BatchImage,
	row agentstore.ImageRecord,
	block map[string]any,
	view *generation.GenerateJobStatus,
	secretVals []string,
) (map[string]any, *agentstore.ImageRecord, error) {
	imageID := extractJobImageID(view)
	if (view.Status == "success" || view.Status == "partial_failure") && imageID != "" {
		settled, err := te.run.store.SettleImage(ctx, row.ID, "succeeded", &imageID, nil, te.run.ownerForWrite())
		if err != nil {
			te.run.handleStoreErr(err)
			return nil, nil, err
		}
		upd := cloneBlock(block)
		upd["status"] = "succeeded"
		upd["stage"] = "completed"
		upd["error"] = nil
		if settled != nil {
			upd["image_id"] = settled.ImageID
			upd["filename"] = settled.Filename
		}
		if uerr := te.run.events.UpsertBlock(ctx, upd); uerr != nil {
			return nil, nil, uerr
		}
		return map[string]any{"id": img.ID, "status": "created", "ref": row.RefLabel}, settled, nil
	}
	if view.Status == "cancelled" {
		settled, err := te.run.store.SettleImage(ctx, row.ID, "cancelled", nil, nil, te.run.ownerForWrite())
		if err != nil {
			te.run.handleStoreErr(err)
			return nil, nil, err
		}
		upd := cloneBlock(block)
		upd["status"] = "cancelled"
		upd["stage"] = "cancelled"
		upd["error"] = nil
		if uerr := te.run.events.UpsertBlock(ctx, upd); uerr != nil {
			return nil, nil, uerr
		}
		return map[string]any{"id": img.ID, "status": "cancelled"}, settled, nil
	}

	rawErr := fmt.Sprintf("The image job ended with status %s.", view.Status)
	if view.Error != nil && *view.Error != "" {
		rawErr = *view.Error
	} else if view.Message != nil && *view.Message != "" {
		rawErr = *view.Message
	}
	diagnostic := redaction.RedactSensitiveText(rawErr, secretVals...)
	return te.failImageWithModelCode(ctx, img, row, block, diagnostic, imageJobFailedModelCode)
}

func (te *ToolExecutor) failImage(
	ctx context.Context,
	img BatchImage,
	row agentstore.ImageRecord,
	block map[string]any,
	message string,
) (map[string]any, *agentstore.ImageRecord, error) {
	// Locally generated validation/admission errors are actionable and safe to
	// return to the model. Provider diagnostics use failImageWithModelCode below.
	return te.failImageWithModelResult(ctx, row, block, message, map[string]any{
		"id": img.ID, "status": "failed", "error": message,
	})
}

func (te *ToolExecutor) failImageWithModelCode(
	ctx context.Context,
	img BatchImage,
	row agentstore.ImageRecord,
	block map[string]any,
	diagnostic string,
	modelCode string,
) (map[string]any, *agentstore.ImageRecord, error) {
	return te.failImageWithModelResult(ctx, row, block, diagnostic, map[string]any{
		"id": img.ID, "status": "failed", "error_code": modelCode,
	})
}

func (te *ToolExecutor) failImageWithModelResult(
	ctx context.Context,
	row agentstore.ImageRecord,
	block map[string]any,
	diagnostic string,
	modelResult map[string]any,
) (map[string]any, *agentstore.ImageRecord, error) {
	settled, err := te.run.store.SettleImage(ctx, row.ID, "failed", nil, &diagnostic, te.run.ownerForWrite())
	if err != nil {
		te.run.handleStoreErr(err)
		return nil, nil, err
	}
	upd := cloneBlock(block)
	upd["status"] = "failed"
	upd["stage"] = "failed"
	upd["error"] = diagnostic
	delete(upd, imageModelErrorBlockKey)
	delete(upd, imageModelErrorCodeBlockKey)
	if modelErr, ok := modelResult["error"].(string); ok {
		// Trusted metadata written only for locally generated actionable errors.
		upd[imageModelErrorBlockKey] = modelErr
	} else if modelCode, ok := modelResult["error_code"].(string); ok {
		// Upstream diagnostics never cross into model-facing block metadata.
		upd[imageModelErrorCodeBlockKey] = modelCode
	}
	if uerr := te.run.events.UpsertBlock(ctx, upd); uerr != nil {
		return nil, nil, uerr
	}
	return modelResult, settled, nil
}

func (te *ToolExecutor) cancelPendingImageRow(
	ctx context.Context,
	row agentstore.ImageRecord,
	secretVals []string,
) (*agentstore.ImageRecord, bool, error) {
	jobID := *row.JobID
	if te.cancellationJobs == nil {
		return nil, false, errors.New("image job cancellation service is unavailable")
	}
	view, err := te.cancellationJobs.ResolveGenerateJobView(ctx, jobID)
	if err != nil {
		return nil, false, err
	}
	if view != nil && ijstore.ActiveStatuses[view.Status] {
		if err := te.cancellationJobs.CancelJob(ctx, jobID); err != nil {
			// The outcome is uncertain. Leave the row pending so terminal-turn
			// reconciliation can apply a later authoritative job state.
			return nil, false, err
		}
		// Cancellation and provider settlement can race. Never infer the Agent
		// outcome from the cancel call itself; re-read the authoritative job.
		view, err = te.cancellationJobs.ResolveGenerateJobView(ctx, jobID)
		if err != nil {
			return nil, false, err
		}
		if view != nil && ijstore.ActiveStatuses[view.Status] {
			return nil, false, fmt.Errorf("image job %s is still active after cancellation", jobID)
		}
	}
	settled, terminal, err := settleAgentImageJobView(ctx, te.run.store, row, view, te.run.ownerForWrite(), secretVals)
	if err != nil {
		te.run.handleStoreErr(err)
	}
	return settled, terminal, err
}

func (te *ToolExecutor) updateImageTaskBlock(ctx context.Context, settled *agentstore.ImageRecord) error {
	if settled == nil {
		return nil
	}
	for _, blk := range te.run.events.BlocksSnapshot() {
		if t, _ := blk["type"].(string); t != "image_task" {
			continue
		}
		if rl, _ := blk["ref_label"].(string); rl != settled.RefLabel {
			continue
		}
		upd := cloneBlock(blk)
		upd["status"] = settled.Status
		switch settled.Status {
		case "succeeded":
			upd["stage"] = "completed"
		case "cancelled", "failed":
			upd["stage"] = settled.Status
		}
		upd["error"] = nil
		if settled.Error != nil {
			upd["error"] = *settled.Error
		}
		upd["image_id"] = nil
		if settled.ImageID != nil {
			upd["image_id"] = *settled.ImageID
		}
		upd["filename"] = nil
		if settled.Filename != nil {
			upd["filename"] = *settled.Filename
		}
		if settled.JobID != nil && *settled.JobID != "" {
			upd["job_id"] = *settled.JobID
		}
		if err := te.run.events.UpsertBlock(ctx, upd); err != nil {
			return err
		}
	}
	return nil
}

// CancelPendingImages cancels active jobs and settles each row from a fresh
// authoritative job view. Uncertain rows remain pending for reconciliation.
func (te *ToolExecutor) CancelPendingImages(ctx context.Context) error {
	pending, err := te.run.store.ListPendingImagesForTurn(ctx, te.run.turnID)
	if err != nil {
		return err
	}
	var secretVals []string
	if te.run.cfg != nil {
		secretVals = te.run.cfg.ActiveSecretValues()
	}
	for _, row := range pending {
		var settled *agentstore.ImageRecord
		if row.JobID == nil || *row.JobID == "" {
			// With no job there is no upstream outcome that can race this row.
			settled, err = te.run.store.SettleImage(ctx, row.ID, "cancelled", nil, nil, te.run.ownerForWrite())
			if err != nil {
				te.run.handleStoreErr(err)
				return err
			}
		} else {
			var terminal bool
			settled, terminal, err = te.cancelPendingImageRow(ctx, row, secretVals)
			if err != nil {
				return err
			}
			if !terminal {
				continue
			}
		}
		if err := te.updateImageTaskBlock(ctx, settled); err != nil {
			return err
		}
	}
	return nil
}
