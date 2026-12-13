package imagejobs

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/apipaths"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/cdn"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/diagnostics"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/imagecost"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/imaging"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/media"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/observability"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/redaction"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/secrets"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/utils"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/upstream"
	galleryschema "github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/gallery"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/generation"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/provider"
	ijstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/imagejobs"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/settings"
)

func newClaimTokenHex() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// GalleryEntryJobImage projects a GalleryEntry into the nested GenerateJobImage summary item.
func GalleryEntryJobImage(cfg *config.Config, entry *galleryschema.GalleryEntry) generation.GenerateJobImage {
	imgURL := ""
	if entry.ImageURL != nil && *entry.ImageURL != "" {
		imgURL = *entry.ImageURL
	} else if u, ok := media.ImageURLForFilename(cfg, entry.Filename, time.Now().UTC()); ok && u != "" {
		imgURL = u
	} else {
		imgURL = "/api/image/" + cdn.QuotePathSegment(entry.Filename)
	}
	diags := append([]string(nil), entry.Diagnostics...)
	if diags == nil {
		diags = []string{}
	}
	return generation.GenerateJobImage{
		ImageID:            entry.ID,
		ImageURL:           imgURL,
		Filename:           entry.Filename,
		ImageWidth:         entry.ImageWidth,
		ImageHeight:        entry.ImageHeight,
		SentPrompt:         entry.SentPrompt,
		RevisedPrompt:      entry.RevisedPrompt,
		ReportedSize:       entry.ReportedSize,
		ReportedQuality:    entry.ReportedQuality,
		UpstreamDurationMs: entry.UpstreamDurationMs,
		ChromaStatus:       entry.ChromaStatus,
		Diagnostics:        diags,
		PasteBack:          entry.PasteBack,
		PasteBackScale:     entry.PasteBackScale,
	}
}

// GalleryEntryJobResult builds the full persisted result object stored in image_job_units.result_json.
func GalleryEntryJobResult(cfg *config.Config, entry *galleryschema.GalleryEntry) map[string]any {
	img := GalleryEntryJobImage(cfg, entry)
	return map[string]any{
		"image_id":             img.ImageID,
		"image_url":            img.ImageURL,
		"filename":             img.Filename,
		"image_width":          entry.ImageWidth,
		"image_height":         entry.ImageHeight,
		"sent_prompt":          entry.SentPrompt,
		"revised_prompt":       entry.RevisedPrompt,
		"reported_size":        entry.ReportedSize,
		"reported_quality":     entry.ReportedQuality,
		"upstream_duration_ms": entry.UpstreamDurationMs,
		"chroma_status":        entry.ChromaStatus,
		"diagnostics":          img.Diagnostics,
		"paste_back":           entry.PasteBack,
		"paste_back_scale":     entry.PasteBackScale,
		"prompt":               entry.Prompt,
		"size":                 entry.Size,
		"model":                entry.Model,
		"quality":              entry.Quality,
		"output_format":        entry.OutputFormat,
		"output_compression":   entry.OutputCompression,
		"background":           entry.Background,
		"response_format":      entry.ResponseFormat,
		"api_path":             entry.APIPath,
		"api_preset_name":      entry.APIPresetName,
		"completed_at":         entry.CompletedAt,
	}
}

// RebuildRequest reconstructs a unit's validated GenerateRequest or EditRequest with n=1 and without _provider_snapshot.
func RebuildRequest(operation string, payload map[string]any) (*generation.GenerateRequest, *generation.EditRequest, error) {
	reqData := make(map[string]any, len(payload)+1)
	for k, v := range payload {
		if k == "_provider_snapshot" {
			continue
		}
		reqData[k] = v
	}
	reqData["n"] = 1
	if operation == "edit" {
		editReq, err := generation.ParseEditObject(reqData)
		if err != nil {
			return nil, nil, err
		}
		return &editReq.GenerateRequest, editReq, nil
	}
	genReq, err := generation.ParseGenerateObject(reqData)
	if err != nil {
		return nil, nil, err
	}
	return genReq, nil, nil
}

// GetPresetForUnit resolves the live preset record for unit by id, name, or active fallback.
// It also returns the loaded settings payload so callers can reuse it without a second load.
func (s *Service) GetPresetForUnit(ctx context.Context, unit *ijstore.UnitRecord) (*settings.PresetRecord, *settings.SettingsPayload, error) {
	st, err := s.settings.LoadSettingsVerified(ctx)
	if err != nil {
		return nil, nil, err
	}
	var presetID, presetName string
	if unit.APIPresetID != nil {
		presetID = *unit.APIPresetID
	}
	if unit.APIPresetName != nil {
		presetName = *unit.APIPresetName
	}
	if presetID != "" {
		for i := range st.Presets {
			if st.Presets[i].ID == presetID {
				p := st.Presets[i]
				return &p, st, nil
			}
		}
	}
	if presetName != "" {
		for i := range st.Presets {
			if st.Presets[i].Name == presetName {
				p := st.Presets[i]
				return &p, st, nil
			}
		}
	}
	for i := range st.Presets {
		if st.Presets[i].ID == st.ActivePresetID {
			p := st.Presets[i]
			return &p, st, nil
		}
	}
	if len(st.Presets) > 0 {
		p := st.Presets[0]
		return &p, st, nil
	}
	return nil, st, nil
}

type unitExecution struct {
	svc                   *Service
	unit                  *ijstore.UnitRecord
	workerID              string
	unitID                string
	parentJobID           string
	operation             string
	claimToken            string
	stageTimer            *observability.JobStageTimer
	usageSink             *observability.UsageSink
	startedAt             time.Time
	genReq                *generation.GenerateRequest
	editReq               *generation.EditRequest
	session               *ImageUnitSession
	parent                *ijstore.JobRecord
	apiPath               string
	apiPresetName         string
	preset                *settings.PresetRecord
	snapshotOriginChanged bool
	apiURL                string
	apiKey                string
	socks5Proxy           string
	promptGuard           bool
	asyncProvider         bool
	remote                map[string]any
	remotePhase           string
	diagnostics           *diagnostics.UnitDiagnostics
	providerConfig        any
	editImageSources      []upstream.ImageEditSource
	editMaskSource        *upstream.ImageEditSource
	editMarkupSource      *upstream.ImageEditSource
	editMaskCoverage      *float64
	editMaskApplied       bool
	editMarkupApplied     bool
}

type unitOutcome struct {
	status       string
	stage        string
	message      string
	errorText    string
	stageTimings map[string]float64
	duration     string
	completedAt  string
	usage        *imagecost.NormalizedUsage
	cost         *imagecost.CostEstimate
	diagnostics  map[string]any
}

// RunClaimedImageUnit executes one claimed image job unit end-to-end inside claim fencing.
func (s *Service) RunClaimedImageUnit(ctx context.Context, unit *ijstore.UnitRecord, workerID string) error {
	if unit == nil {
		return nil
	}
	op := unit.Operation
	if op == "" {
		op = "generation"
	}
	token := ""
	if unit.ClaimToken != nil {
		token = *unit.ClaimToken
	}
	genReq, editReq, rebuildErr := RebuildRequest(op, unit.Request)
	exec := &unitExecution{
		svc:         s,
		unit:        unit,
		workerID:    workerID,
		unitID:      unit.UnitID,
		parentJobID: unit.ParentJobID,
		operation:   op,
		claimToken:  token,
		stageTimer:  observability.NewJobStageTimer(),
		usageSink:   observability.NewUsageSink(),
		startedAt:   time.Now(),
		genReq:      genReq,
		editReq:     editReq,
		session:     NewImageUnitSession(s, unit.UnitID, unit.ParentJobID, op, token, workerID),
	}
	return exec.run(ctx, rebuildErr)
}

func (e *unitExecution) run(ctx context.Context, rebuildErr error) error {
	defer e.cleanup()

	if rebuildErr != nil {
		e.fail(ctx, rebuildErr)
		return nil
	}

	// P1-1: lease renewal covers the whole unit execution lifecycle —
	// recovery, upstream call, post-processing, and the final commit — so a
	// lost lease aborts cancellable sub-operations instead of letting a stale
	// owner publish results. Sub-operations derive from the lifecycle context.
	lifeCtx := e.session.StartLeaseMaintenance(ctx)
	defer e.session.StopLeaseMaintenance()

	if err := e.prepare(ctx); err != nil {
		if ctx.Err() != nil {
			e.cancel()
			return nil
		}
		e.fail(ctx, err)
		return nil
	}
	if e.snapshotOriginChanged {
		e.fail(ctx, &upstream.UpstreamAPIError{
			Message: "API preset address changed after this job was queued; start a new task with the intended preset",
		})
		return nil
	}
	if e.parent != nil && e.parent.Status == "cancelled" {
		e.cancel()
		return nil
	}
	handled, err := e.recover(ctx)
	if err != nil {
		if errors.Is(err, ErrUnitLeaseLost) {
			e.logLeaseLost()
			return nil
		}
		if ctx.Err() != nil {
			e.cancel()
			return nil
		}
		e.fail(ctx, err)
		return nil
	}
	if handled {
		return nil
	}

	if err := e.start(ctx); err != nil {
		if errors.Is(err, ErrUnitLeaseLost) {
			e.logLeaseLost()
			return nil
		}
		if ctx.Err() != nil {
			e.cancel()
			return nil
		}
		e.fail(ctx, err)
		return nil
	}

	artifacts, err := e.session.RunUpstream(lifeCtx, e.runUpstream)
	if err != nil {
		if errors.Is(err, ErrUnitLeaseLost) || errors.Is(err, ijstore.ErrUnitClaimLost) || e.session.IsLeaseLost() {
			e.logLeaseLost()
			return nil
		}
		if ctx.Err() != nil {
			e.cancel()
			return nil
		}
		e.fail(ctx, err)
		return nil
	}
	if len(artifacts) == 0 {
		e.fail(ctx, &upstream.UpstreamAPIError{Message: "No image data in upstream response"})
		return nil
	}

	if err := e.complete(lifeCtx, artifacts); err != nil {
		if errors.Is(err, ErrUnitLeaseLost) || errors.Is(err, ijstore.ErrUnitClaimLost) || e.session.IsLeaseLost() {
			e.logLeaseLost()
			return nil
		}
		if ctx.Err() != nil {
			e.cancel()
			return nil
		}
		e.fail(ctx, err)
	}
	return nil
}

func (e *unitExecution) prepare(ctx context.Context) error {
	parent, err := e.svc.store.GetGenerateJob(ctx, e.parentJobID)
	if err != nil {
		return err
	}
	e.parent = parent

	if e.unit.APIPath != nil && *e.unit.APIPath != "" {
		e.apiPath = *e.unit.APIPath
	} else if parent != nil && parent.APIPath != nil && *parent.APIPath != "" {
		e.apiPath = *parent.APIPath
	} else {
		e.apiPath = apipaths.DefaultAPIPath
	}

	if e.unit.APIPresetName != nil && *e.unit.APIPresetName != "" {
		e.apiPresetName = *e.unit.APIPresetName
	} else if parent != nil && parent.APIPresetName != nil {
		e.apiPresetName = *parent.APIPresetName
	}

	preset, st, err := e.svc.GetPresetForUnit(ctx, e.unit)
	if err != nil {
		return err
	}
	if preset == nil {
		return errors.New("API preset not found for image unit")
	}

	copied := *preset
	if snap, ok := e.unit.Request["_provider_snapshot"].(map[string]any); ok && snap != nil {
		snapURL, _ := snap["api_url"].(string)
		if snapURL != "" && !secrets.SameOrigin(snapURL, copied.APIURL) {
			e.snapshotOriginChanged = true
		}
		applyNonSecretPresetSnapshot(&copied, snap)
	}
	e.preset = &copied

	resolved, err := settings.ResolveExecutablePreset(e.svc.cfgStore.Load(), copied, st.UpstreamSocks5Proxy, settings.PresetResolveOptions{
		APIKeyLabel:    "API key",
		APIURLRequired: true,
		IncludeProxy:   true,
	})
	if err != nil {
		return err
	}
	e.apiURL = resolved.APIURL
	e.apiKey = resolved.APIKey
	e.socks5Proxy = resolved.ProxyURL

	e.promptGuard = copied.PromptGuard
	e.asyncProvider = apipaths.NormalizeProviderKind(copied.ProviderKind) == apipaths.ProviderKindAsyncJSON
	e.remote = e.unit.Remote
	if e.remote != nil {
		e.remotePhase, _ = e.remote["phase"].(string)
	}
	if e.asyncProvider {
		e.diagnostics = diagnostics.New(0)
		e.diagnostics.AddSecrets(e.apiKey, e.socks5Proxy)
		if rc, ok := e.remote["provider_config"]; ok && rc != nil {
			e.providerConfig = rc
		} else if copied.ProviderConfig != nil {
			e.providerConfig = copied.ProviderConfig
		} else {
			e.providerConfig = map[string]any{}
		}
	}
	return nil
}

func applyNonSecretPresetSnapshot(dst *settings.PresetRecord, snap map[string]any) {
	if s, ok := snap["name"].(string); ok && s != "" {
		dst.Name = s
	}
	if s, ok := snap["api_url"].(string); ok && s != "" {
		dst.APIURL = s
	}
	if s, ok := snap["api_path"].(string); ok && s != "" {
		dst.APIPath = s
	}
	if s, ok := snap["default_model"].(string); ok && s != "" {
		dst.DefaultModel = s
	}
	if s, ok := snap["default_response_format"].(string); ok {
		dst.DefaultResponseFormat = s
	}
	if b, ok := snap["supports_mask"].(bool); ok {
		dst.SupportsMask = b
	}
	if b, ok := snap["prompt_guard"].(bool); ok {
		dst.PromptGuard = b
	}
	if s, ok := snap["provider_kind"].(string); ok && s != "" {
		dst.ProviderKind = s
	}
	if pc, ok := snap["provider_config"].(map[string]any); ok {
		dst.ProviderConfig = pc
	}
	// Credentials remain live and never overwrite api_key from snapshot.
}

func (e *unitExecution) stableImageID(imageIndex int) string {
	return media.GenerateStableImageID(e.unitID, imageIndex)
}

func (e *unitExecution) parentWasCancelled(ctx context.Context) bool {
	cur, err := e.svc.store.GetGenerateJob(ctx, e.parentJobID)
	return err == nil && cur != nil && cur.Status == "cancelled"
}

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

func (e *unitExecution) unitDiagnosticsPayload() map[string]any {
	if e.diagnostics == nil || !e.diagnostics.HasRecords() {
		return nil
	}
	e.diagnostics.SetRecovery(map[string]any{
		"attempts":       e.unit.Attempts,
		"recovery_count": e.unit.RecoveryCount,
	})
	return e.diagnostics.Payload()
}

func (e *unitExecution) computeUsageAndCost(estimateWithoutUsage bool) (*imagecost.NormalizedUsage, *imagecost.CostEstimate) {
	model := ""
	outFmt := "png"
	if e.genReq != nil {
		model = e.genReq.Model
		outFmt = e.genReq.OutputFormat
	}
	var rawUsage map[string]any
	if e.usageSink != nil {
		rawUsage = e.usageSink.Usage()
	}
	usage := imagecost.NormalizeUsage(rawUsage, outFmt)
	if usage == nil && !estimateWithoutUsage {
		return nil, nil
	}
	est := imagecost.EstimateImageCost(model, usage, outFmt, e.svc.cfgStore.Load())
	return usage, &est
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
	e.svc.incMetric("image_jobs."+e.operation+".succeeded", 1)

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
func buildPreviewDataURL(mimeType string, imgBytes []byte) string {
	buf := make([]byte, 0, len("data:")+len(mimeType)+len(";base64,")+base64.StdEncoding.EncodedLen(len(imgBytes)))
	buf = append(buf, "data:"...)
	buf = append(buf, mimeType...)
	buf = append(buf, ";base64,"...)
	buf = base64.StdEncoding.AppendEncode(buf, imgBytes)
	return string(buf)
}

func buildPreviewDataURLFromB64(mimeType, b64 string) string {
	buf := make([]byte, 0, len("data:")+len(mimeType)+len(";base64,")+len(b64))
	buf = append(buf, "data:"...)
	buf = append(buf, mimeType...)
	buf = append(buf, ";base64,"...)
	buf = append(buf, b64...)
	return string(buf)
}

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

func (e *unitExecution) settleArtifact(
	ctx context.Context,
	idx, total int,
	art upstream.RawImageArtifact,
	duration, completedAt string,
	nVal int,
	maxBytes, maxPixels int64,
) (map[string]any, error) {
	cfg := e.svc.cfgStore.Load()
	imgBytes := art.Bytes
	imageID := e.stableImageID(idx)
	if imageID == "" {
		imageID = media.GenerateImageID()
	}
	ext := art.FormatExtension
	if ext == "" {
		ext = "png"
	}
	filename := imageID + "." + ext
	detectedFormat := art.DetectedFormat

	entryMeta := make(map[string]any, len(art.Metadata)+10)
	for k, v := range art.Metadata {
		entryMeta[k] = v
	}
	var actualSize *[2]int
	if art.Width > 0 && art.Height > 0 {
		actualSize = &[2]int{art.Width, art.Height}
	}
	sentPrompt := art.SentPrompt
	if sentPrompt == "" {
		sentPrompt = e.genReq.Prompt
	}
	entryMeta["diagnostics"] = upstream.ImageDiagnostics(
		e.genReq, art.APIPath, e.promptGuard, sentPrompt,
		art.RevisedPrompt, art.ReportedSize, art.ReportedQuality, actualSize,
	)

	// P1-5: post-processing re-acquires its pixel weight before executing —
	// the upstream call's reservation was released when that call returned.
	// The whole settle phase's peak is reserved up front (chroma and
	// paste-back never hold partial reservations while waiting), and the
	// weight is released once these bytes are no longer referenced below.
	postPixels := int64(max(0, art.Width)) * int64(max(0, art.Height))
	if e.operation == "edit" && e.editMaskSource != nil && (e.editReq == nil || e.editReq.PasteBack == nil || *e.editReq.PasteBack) && len(e.editImageSources) > 0 {
		if pbPixels := int64(max(0, e.editImageSources[0].Width)) * int64(max(0, e.editImageSources[0].Height)); pbPixels > postPixels {
			postPixels = pbPixels
		}
	}
	releasePost, rerr := e.svc.upstream.ReservePostProcessing(ctx, postPixels)
	if rerr != nil {
		return nil, &upstream.UpstreamImageDownloadError{Message: rerr.Error(), Err: rerr}
	}
	defer releasePost()

	chromaMode := ""
	if e.operation != "edit" && strings.HasPrefix(e.genReq.Background, "chroma_") {
		chromaMode = e.genReq.Background
	}
	if chromaMode != "" {
		e.session.Progress("chroma_removal", fmt.Sprintf("Removing solid background (%d/%d)", idx+1, total))
		cStart := time.Now()
		outBytes, cStatus, cerr := imaging.RemoveChromaBackground(imgBytes, chromaMode, maxPixels)
		e.stageTimer.ObserveSince("chroma_removal", cStart)
		if cerr != nil {
			return nil, &upstream.UpstreamImageDownloadError{Message: cerr.Error(), Err: cerr}
		}
		imgBytes = outBytes
		entryMeta["chroma_status"] = cStatus
		if cStatus == "applied" {
			detectedFormat = "png"
			filename = imageID + ".png"
		}
	}

	knownW, knownH := art.Width, art.Height
	if e.operation == "edit" && e.editMaskSource != nil && e.editReq != nil && (e.editReq.PasteBack == nil || *e.editReq.PasteBack) && len(e.editImageSources) > 0 {
		e.session.Progress("paste_back", fmt.Sprintf("Pasting masked edit (%d/%d)", idx+1, total))
		pbOpts := imaging.PasteBackOptions{
			OutputFormat:      e.editReq.OutputFormat,
			OutputCompression: e.editReq.OutputCompression,
			Background:        e.editReq.Background,
		}
		pStart := time.Now()
		outBytes, pbStatus, pMeta, perr := imaging.PasteBackFile(imgBytes, e.editImageSources[0].TempPath, e.editMaskSource.TempPath, pbOpts, maxFileBytesLimit(cfg, maxBytes), maxPixels)
		e.stageTimer.ObserveSince("paste_back", pStart)
		if perr != nil {
			return nil, &upstream.UpstreamImageDownloadError{Message: perr.Error(), Err: perr}
		}
		imgBytes = outBytes
		for k, v := range pMeta {
			entryMeta[k] = v
		}
		if df := imaging.DetectImageFormat(imgBytes); df != "" {
			detectedFormat = df
			if de := upstream.DetectedFormatExtensions[df]; de != "" {
				filename = imageID + "." + de
			}
		}
		if !strings.HasPrefix(pbStatus, "skipped:") {
			if hdr, herr := imaging.ProbeHeader(imgBytes, maxPixels); herr == nil && hdr.W > 0 && hdr.H > 0 {
				knownW, knownH = hdr.W, hdr.H
			} else {
				knownW, knownH = 0, 0
			}
		}
	}

	if int64(len(imgBytes)) > maxBytes {
		return nil, &upstream.UpstreamImageDownloadError{Message: fmt.Sprintf("Processed image too large: %d bytes (max %d)", len(imgBytes), maxBytes)}
	}
	if detectedFormat != "" {
		entryMeta["output_format"] = detectedFormat
	}
	if e.operation == "edit" {
		if e.editMaskApplied {
			entryMeta["mask_applied"] = true
		}
		if e.editMaskCoverage != nil {
			entryMeta["mask_coverage"] = *e.editMaskCoverage
		}
		if e.editMarkupApplied {
			entryMeta["markup_applied"] = true
		}
	}
	entryMeta["duration"] = duration
	entryMeta["completed_at"] = completedAt
	entryMeta["n"] = nVal

	saveMsg := "Saving generated images"
	if e.operation == "edit" {
		saveMsg = "Saving edited images"
	}
	e.session.Progress("saving_images", fmt.Sprintf("%s (%d/%d)", saveMsg, idx+1, total))
	if e.svc.settleBlockHook != nil {
		e.svc.settleBlockHook(ctx)
	}
	// P1-1: the final image reference commit re-checks the claim fence
	// (claim token, lease validity, parent not cancelled) in the same write
	// transaction, so a worker that lost the unit can no longer publish a
	// result another owner would duplicate.
	saved, err := e.svc.gallery.AddValidatedToGalleryFenced(ctx, e.svc.store.UnitCommitFence(e.unitID, e.claimToken), imgBytes, imageID, e.genReq.Prompt, e.genReq.Size, filename, detectedFormat, knownW, knownH, entryMeta)
	if err != nil {
		return nil, err
	}
	return GalleryEntryJobResult(cfg, saved), nil
}

func maxFileBytesLimit(cfg *config.Config, fallback int64) int64 {
	if cfg != nil && cfg.MaxFileSizeMB > 0 {
		return int64(cfg.MaxFileSizeMB) * 1024 * 1024
	}
	return fallback
}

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
	e.svc.incMetric("image_jobs."+e.operation+".succeeded", 1)
	if e.svc.metrics != nil {
		e.svc.metrics.ObserveMs("image_job.duration", elapsed*1000.0)
		for stage, ms := range timings {
			e.svc.metrics.ObserveMs("image_job.stage."+stage, ms)
		}
	}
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
	return nil
}

func (e *unitExecution) stageTimingsSnapshot() map[string]float64 {
	if e.stageTimer == nil {
		return map[string]float64{}
	}
	return e.stageTimer.Snapshot()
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

func (e *unitExecution) logLeaseLost() {
	if e.svc.logger != nil {
		e.svc.logger.Warn("Image unit lease lost, aborting without terminal write",
			slog.String("unit_id", e.unitID),
			slog.String("parent_job_id", e.parentJobID),
			slog.String("worker_id", e.workerID),
			slog.String("attempts", strconv.Itoa(e.unit.Attempts)),
		)
	}
}
