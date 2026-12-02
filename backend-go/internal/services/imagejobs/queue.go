package imagejobs

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/apipaths"
	domainerr "github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/errors"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/media"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/secrets"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/validators"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/generation"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/webhook"
	ijstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/imagejobs"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/settings"
)

const (
	MaxDiagnosticUnits       = 20
	MaxDiagnosticTaskIDChars = 64
)

var errorJobStatuses = []string{"partial_failure", "error", "upstream_error"}

// ResolveEffectiveModel resolves the effective model name without mutating caller requests.
func (s *Service) ResolveEffectiveModel(ctx context.Context, explicitModel, apiPresetID *string, apiPath string) (string, error) {
	st, err := s.settings.LoadSettings(ctx)
	if err != nil {
		return "", err
	}
	preset, err := ResolveEffectivePreset(apiPresetID, st, nil)
	if err != nil {
		// Match Python resolve_effective_model fallback behavior.
		preset = settings.PresetRecord{APIPath: apiPath}
	}
	explicit := ""
	if explicitModel != nil {
		explicit = strings.TrimSpace(*explicitModel)
	}
	if explicit != "" {
		return explicit, nil
	}
	resolvedPath := strings.TrimSpace(preset.APIPath)
	if resolvedPath == "" {
		resolvedPath = apiPath
	}
	return apipaths.NormalizeDefaultModel(preset.DefaultModel, resolvedPath, s.cfgStore.Load()), nil
}

// RequestImageUnits returns the number of SQLite image units for req (1 per requested image).
func RequestImageUnits(req *generation.GenerateRequest) int {
	if req == nil || req.N < 1 {
		return 1
	}
	return req.N
}

// BuildRequestPayload builds the persisted JSON request dict (stripping webhook_url).
func BuildRequestPayload(admitted *AdmittedJob) map[string]any {
	req := admitted.Generate
	out := map[string]any{
		"prompt":             req.Prompt,
		"size":               req.Size,
		"model":              req.Model,
		"n":                  req.N,
		"quality":            req.Quality,
		"output_format":      req.OutputFormat,
		"complexity":         optStrVal(req.Complexity),
		"frame_count":        optIntVal(req.FrameCount),
		"frame_duration_ms":  optIntVal(req.FrameDurationMs),
		"output_compression": optIntVal(req.OutputCompression),
		"background":         req.Background,
		"response_format":    optStrVal(req.ResponseFormat),
		"api_path":           optStrVal(req.APIPath),
		"api_preset_id":      optStrVal(req.APIPresetID),
		"stream":             req.Stream,
		"partial_images":     req.PartialImages,
		"safety_identifier":  optStrVal(req.SafetyIdentifier),
	}
	if admitted.Edit != nil {
		if admitted.Edit.PasteBack != nil {
			out["paste_back"] = *admitted.Edit.PasteBack
		} else {
			out["paste_back"] = nil
		}
	}
	out["_provider_snapshot"] = map[string]any{
		"api_url":         admitted.Preset.APIURL,
		"provider_kind":   admitted.Preset.ProviderKind,
		"provider_config": admitted.Preset.ProviderConfig,
		"prompt_guard":    admitted.Preset.PromptGuard,
		"supports_mask":   admitted.Preset.SupportsMask,
	}
	return out
}

func optIntVal(p *int) any {
	if p == nil {
		return nil
	}
	return *p
}

func writeMaskBytes(masksDir string, content []byte, filename string) error {
	target, ok := media.SafeMaskPath(masksDir, filename)
	if !ok {
		return fmt.Errorf("invalid mask filename %s", filename)
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}
	return os.WriteFile(target, content, 0o644)
}

func copyMaskFromPath(masksDir, srcPath, filename string) error {
	target, ok := media.SafeMaskPath(masksDir, filename)
	if !ok {
		return fmt.Errorf("invalid mask filename %s", filename)
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}
	in, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(target)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		_ = os.Remove(target)
		return err
	}
	return out.Close()
}

func deleteMaskFileBestEffort(masksDir, filename string) {
	if target, ok := media.SafeMaskPath(masksDir, filename); ok {
		_ = os.Remove(target)
	}
}

func cleanupRetryLayerCopies(masksDir, jobID string, wroteMask, wroteMarkup bool) {
	if wroteMarkup {
		deleteMaskFileBestEffort(masksDir, jobID+"-markup.png")
	}
	if wroteMask {
		deleteMaskFileBestEffort(masksDir, jobID+".png")
	}
}

// Enqueue validates runtime credentials/webhook, copies retry layers, persists job+units, and kicks dispatch.
func (s *Service) Enqueue(
	ctx context.Context,
	admitted *AdmittedJob,
	queuedMessage string,
	jobID string,
	agentTurnID, agentConversationID *string,
) (generation.GenerateJobResponse, error) {
	cfg := s.cfgStore.Load()
	st, err := s.settings.LoadSettings(ctx)
	if err != nil {
		return generation.GenerateJobResponse{}, err
	}

	req := admitted.Generate
	preset := admitted.Preset
	presetID := strings.TrimSpace(preset.ID)
	if presetID == "" {
		presetID = "default"
	}
	presetName := strings.TrimSpace(preset.Name)
	if presetName == "" {
		presetName = "Untitled preset"
	}
	apiURL := strings.TrimRight(strings.TrimSpace(preset.APIURL), "/")
	if apiURL == "" {
		return generation.GenerateJobResponse{}, &domainerr.DomainError{
			Status: http.StatusBadRequest,
			Detail: "API URL not configured. Please set it in Settings.",
		}
	}
	normURL, err := validators.NormalizeUpstreamBaseURL(apiURL)
	if err != nil {
		return generation.GenerateJobResponse{}, &domainerr.DomainError{Status: http.StatusBadRequest, Detail: err.Error(), Err: err}
	}

	reg, err := secrets.NewRegistry(cfg, nil)
	if err != nil {
		return generation.GenerateJobResponse{}, err
	}
	if _, err := reg.ResolveSecretReference(preset.APIKey, secrets.PurposeUpstreamAPI, normURL, "API key"); err != nil {
		return generation.GenerateJobResponse{}, &domainerr.DomainError{Status: http.StatusBadRequest, Detail: err.Error(), Err: err}
	}
	if strings.TrimSpace(st.UpstreamSocks5Proxy) != "" {
		if _, err := reg.ResolveSecretReference(st.UpstreamSocks5Proxy, secrets.PurposeUpstreamProxy, "", "SOCKS5 proxy"); err != nil {
			return generation.GenerateJobResponse{}, &domainerr.DomainError{Status: http.StatusBadRequest, Detail: err.Error(), Err: err}
		}
	}

	rawWH := st.WebhookURL
	if req.WebhookURL != nil && strings.TrimSpace(*req.WebhookURL) != "" {
		rawWH = *req.WebhookURL
	}
	whURL, err := webhook.ValidateJobWebhookURL(cfg, rawWH)
	if err != nil {
		return generation.GenerateJobResponse{}, err
	}

	msg := strings.TrimSpace(queuedMessage)
	if msg == "" {
		if admitted.Operation == "edit" {
			msg = "Queued image edit"
		} else {
			msg = "Queued image generation"
		}
	}

	var editSourcesPayload []map[string]any
	var pendingEditSourceBytes int64
	if admitted.Inputs != nil {
		allSrc := admitted.Inputs.AllSources()
		if len(allSrc) > 0 {
			editSourcesPayload = make([]map[string]any, 0, len(allSrc))
			for _, src := range allSrc {
				editSourcesPayload = append(editSourcesPayload, src.ToPayload())
				pendingEditSourceBytes += src.ByteSize
			}
		}
	}
	hasMask := admitted.Inputs != nil && admitted.Inputs.Mask != nil
	hasMarkup := admitted.Inputs != nil && admitted.Inputs.Markup != nil

	unitsCount := RequestImageUnits(req)
	if jobID == "" {
		jobID = media.GenerateImageID()
	}

	var whPtr *string
	if whURL != "" {
		whPtr = &whURL
	}
	var partialPtr *int
	if req.Stream {
		v := req.PartialImages
		partialPtr = &v
	}
	var pasteBackPtr *bool
	if admitted.Edit != nil && hasMask {
		if admitted.Edit.PasteBack != nil {
			v := *admitted.Edit.PasteBack
			pasteBackPtr = &v
		} else {
			v := cfg != nil && cfg.MaskPasteBackDefault
			pasteBackPtr = &v
		}
	}
	op := admitted.Operation
	stage := "queued"
	promptVal := req.Prompt
	sizeVal := req.Size
	modelVal := req.Model
	qualVal := req.Quality
	outFmtVal := req.OutputFormat
	bgVal := req.Background
	nVal := req.N
	apiPathVal := admitted.APIPath
	streamingVal := req.Stream
	maskAppVal := hasMask
	markupAppVal := hasMarkup

	parent := &ijstore.JobRecord{
		JobID:               jobID,
		Status:              "queued",
		Stage:               &stage,
		Message:             &msg,
		Operation:           &op,
		Prompt:              &promptVal,
		Size:                &sizeVal,
		Model:               &modelVal,
		Quality:             &qualVal,
		OutputFormat:        &outFmtVal,
		OutputCompression:   req.OutputCompression,
		Complexity:          req.Complexity,
		FrameCount:          req.FrameCount,
		FrameDurationMs:     req.FrameDurationMs,
		MarkupApplied:       &markupAppVal,
		Background:          &bgVal,
		ResponseFormat:      req.ResponseFormat,
		N:                   &nVal,
		APIPath:             &apiPathVal,
		APIPresetID:         &presetID,
		APIPresetName:       &presetName,
		Streaming:           &streamingVal,
		PartialImages:       partialPtr,
		MaskApplied:         &maskAppVal,
		PasteBack:           pasteBackPtr,
		WebhookURL:          whPtr,
		AgentTurnID:         agentTurnID,
		AgentConversationID: agentConversationID,
		SafetyIdentifier:    req.SafetyIdentifier,
	}

	masksDir := "./images/masks"
	if cfg != nil && cfg.MasksDir != "" {
		masksDir = cfg.MasksDir
	}

	wroteMask := false
	wroteMarkup := false
	cleanupCopies := true
	defer func() {
		if cleanupCopies {
			cleanupRetryLayerCopies(masksDir, jobID, wroteMask, wroteMarkup)
		}
	}()

	if hasMask {
		if admitted.MaskInfo == nil || len(admitted.MaskInfo.OptimizedPNG) == 0 {
			return generation.GenerateJobResponse{}, errors.New("mask_info is required when mask is provided")
		}
		if err := writeMaskBytes(masksDir, admitted.MaskInfo.OptimizedPNG, jobID+".png"); err != nil {
			return generation.GenerateJobResponse{}, err
		}
		wroteMask = true
	}
	if hasMarkup {
		if err := copyMaskFromPath(masksDir, admitted.Inputs.Markup.TempPath, jobID+"-markup.png"); err != nil {
			return generation.GenerateJobResponse{}, err
		}
		wroteMarkup = true
	}

	maxActive, maxQueued := 10, 50
	maxPendingBytes := int64(200 * 1024 * 1024)
	if cfg != nil {
		if cfg.MaxActiveGenerateJobs > 0 {
			maxActive = cfg.MaxActiveGenerateJobs
		}
		if cfg.MaxQueuedGenerateJobs >= 0 {
			maxQueued = cfg.MaxQueuedGenerateJobs
		}
		if cfg.MaxPendingEditSourceMB >= 0 {
			maxPendingBytes = int64(cfg.MaxPendingEditSourceMB) * 1024 * 1024
		}
	}

	reqPayload := BuildRequestPayload(admitted)
	storedJob, _, err := s.store.EnqueueImageJob(
		ctx,
		parent,
		admitted.Operation,
		reqPayload,
		unitsCount,
		presetID,
		presetName,
		admitted.APIPath,
		editSourcesPayload,
		pendingEditSourceBytes,
		maxActive,
		maxQueued,
		maxPendingBytes,
	)
	if err != nil {
		if errors.Is(err, ijstore.ErrImageJobQueueFull) {
			s.incMetric("image_jobs.rejected.queue_full", 1)
			return generation.GenerateJobResponse{}, &domainerr.DomainError{Status: http.StatusTooManyRequests, Detail: "Generation job queue is full"}
		}
		if errors.Is(err, ijstore.ErrEditSourceQueueFull) {
			s.incMetric("image_jobs.rejected.edit_source_full", 1)
			return generation.GenerateJobResponse{}, &domainerr.DomainError{Status: http.StatusTooManyRequests, Detail: "Edit source queue is full"}
		}
		return generation.GenerateJobResponse{}, err
	}

	cleanupCopies = false
	s.incMetric("image_jobs."+admitted.Operation+".queued", 1)
	s.PublishGenerateJobRow(ctx, storedJob, false)
	s.Kick()

	return generation.GenerateJobResponse{
		JobID:     jobID,
		Status:    "queued",
		Stage:     &stage,
		Message:   &msg,
		Operation: &op,
	}, nil
}

// QueueImageGeneration validates, admits, enqueues, and dispatches POST /api/generate.
func (s *Service) QueueImageGeneration(ctx context.Context, req *generation.GenerateRequest) (generation.GenerateJobResponse, error) {
	admitted, err := s.AdmitGeneration(ctx, req, nil)
	if err != nil {
		return generation.GenerateJobResponse{}, err
	}
	return s.Enqueue(ctx, admitted, "Queued image generation", "", nil, nil)
}

// QueueImageEdit validates, admits, enqueues, and dispatches POST /api/edits*.
func (s *Service) QueueImageEdit(ctx context.Context, req *generation.EditRequest, inputs *EditInputs) (generation.GenerateJobResponse, error) {
	admitted, err := s.AdmitEdit(ctx, req, inputs, nil)
	if err != nil {
		return generation.GenerateJobResponse{}, err
	}
	return s.Enqueue(ctx, admitted, "Queued image edit", "", nil, nil)
}

// CancelJob implements DELETE /api/generate/{job_id}.
func (s *Service) CancelJob(ctx context.Context, jobID string) error {
	job, err := s.ResolveGenerateJobView(ctx, jobID)
	if err != nil {
		return err
	}
	if job == nil {
		return &domainerr.DomainError{Status: http.StatusNotFound, Detail: "Generation job not found"}
	}
	if !ijstore.ActiveStatuses[job.Status] {
		return &domainerr.DomainError{Status: http.StatusConflict, Detail: "Generation job already finished"}
	}
	op := "generation"
	if job.Operation != nil && *job.Operation != "" {
		op = *job.Operation
	}
	cancelMsg := "Generation job cancelled"
	if op == "edit" {
		cancelMsg = "Image edit job cancelled"
	}
	_, err = s.SettleTerminal(ctx, jobID, TerminalOutcome{
		IsCancel:      true,
		CancelMessage: cancelMsg,
	}, true, op, true)
	return err
}

// GetJob returns authoritative status view for GET /api/generate/{job_id}.
func (s *Service) GetJob(ctx context.Context, jobID string) (*generation.GenerateJobStatus, error) {
	job, err := s.ResolveGenerateJobView(ctx, jobID)
	if err != nil {
		return nil, err
	}
	if job == nil {
		return nil, &domainerr.DomainError{Status: http.StatusNotFound, Detail: "Generation job not found"}
	}
	return job, nil
}

// ListJobs returns active or history jobs matching GET /api/generate/jobs.
func (s *Service) ListJobs(
	ctx context.Context,
	includeFinished, failedOnly bool,
	limit, offset int,
	beforeUpdatedAt, beforeJobID string,
) ([]generation.GenerateJobStatus, error) {
	var statuses []string
	if includeFinished {
		if failedOnly {
			statuses = errorJobStatuses
		}
	} else {
		statuses = activeStatusSlice
		limit = 500
		offset = 0
		beforeUpdatedAt = ""
		beforeJobID = ""
	}
	rows, err := s.store.ListGenerateJobs(ctx, statuses, limit, offset, beforeUpdatedAt, beforeJobID)
	if err != nil {
		return nil, err
	}
	out := make([]generation.GenerateJobStatus, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.ToGenerateJobStatus())
	}
	return out, nil
}

// ClearJobHistory deletes terminal generate_jobs rows and returns deleted count.
func (s *Service) ClearJobHistory(ctx context.Context) (int, error) {
	return s.store.ClearGenerateJobHistory(ctx)
}

// GetJobDiagnostics returns bounded public per-unit diagnostics for GET /api/generate/{job_id}/diagnostics.
func (s *Service) GetJobDiagnostics(ctx context.Context, jobID string) (*generation.JobDiagnosticsResponse, error) {
	job, err := s.store.GetGenerateJob(ctx, jobID)
	if err != nil {
		return nil, err
	}
	if job == nil {
		return nil, &domainerr.DomainError{Status: http.StatusNotFound, Detail: "Generation job not found"}
	}
	agg, err := s.store.AggregateImageJobUnits(ctx, jobID)
	if err != nil {
		return nil, err
	}
	entries := make([]generation.JobUnitDiagnostics, 0)
	for _, u := range agg.Units {
		if len(u.Diagnostics) == 0 && len(u.Remote) == 0 {
			continue
		}
		entries = append(entries, unitDiagnosticsEntry(u))
	}
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].UnitIndex < entries[j].UnitIndex
	})
	if len(entries) > MaxDiagnosticUnits {
		entries = entries[:MaxDiagnosticUnits]
	}
	return &generation.JobDiagnosticsResponse{
		JobID: jobID,
		Units: entries,
	}, nil
}

func unitDiagnosticsEntry(u *ijstore.UnitRecord) generation.JobUnitDiagnostics {
	var summary *generation.JobUnitRemoteSummary
	if u.Remote != nil {
		phase, _ := u.Remote["phase"].(string)
		var taskID *string
		if tid, ok := u.Remote["task_id"].(string); ok && tid != "" {
			r := []rune(tid)
			if len(r) > MaxDiagnosticTaskIDChars {
				r = r[:MaxDiagnosticTaskIDChars]
			}
			s := string(r)
			taskID = &s
		}
		var subAt, deadAt *string
		if s, ok := u.Remote["submitted_at"].(string); ok && s != "" {
			subAt = &s
		}
		if s, ok := u.Remote["deadline_at"].(string); ok && s != "" {
			deadAt = &s
		}
		strNonEmpty := func(k string) bool {
			s, ok := u.Remote[k].(string)
			return ok && s != ""
		}
		summary = &generation.JobUnitRemoteSummary{
			Phase:             phase,
			TaskID:            taskID,
			SubmittedAt:       subAt,
			DeadlineAt:        deadAt,
			HasStatusURL:      strNonEmpty("status_url"),
			HasResultURL:      strNonEmpty("result_url"),
			HasCancelURL:      strNonEmpty("cancel_url"),
			HasIdempotencyKey: strNonEmpty("idempotency_key"),
		}
	}
	return generation.JobUnitDiagnostics{
		UnitID:        u.UnitID,
		UnitIndex:     u.UnitIndex,
		Status:        u.Status,
		Stage:         u.Stage,
		Message:       u.Message,
		Error:         u.Error,
		Attempts:      u.Attempts,
		RecoveryCount: u.RecoveryCount,
		Remote:        summary,
		Diagnostics:   u.Diagnostics,
	}
}

// LoadJobLayerPath verifies stored mask/markup existence and returns path + optional coverage.
func (s *Service) LoadJobLayerPath(ctx context.Context, jobID string, isMarkup bool) (string, *float64, error) {
	job, err := s.store.GetGenerateJob(ctx, jobID)
	if err != nil {
		return "", nil, err
	}
	if isMarkup {
		if job == nil || job.MarkupApplied == nil || !*job.MarkupApplied {
			return "", nil, &domainerr.DomainError{Status: http.StatusNotFound, Detail: "No markup is stored for this job"}
		}
	} else {
		if job == nil || job.MaskApplied == nil || !*job.MaskApplied {
			return "", nil, &domainerr.DomainError{Status: http.StatusNotFound, Detail: "No mask is stored for this job"}
		}
	}
	cfg := s.cfgStore.Load()
	masksDir := "./images/masks"
	if cfg != nil && cfg.MasksDir != "" {
		masksDir = cfg.MasksDir
	}
	fn := jobID + ".png"
	fileMissingDetail := "Mask file not found"
	if isMarkup {
		fn = jobID + "-markup.png"
		fileMissingDetail = "Markup file not found"
	}
	path, ok := media.SafeMaskPath(masksDir, fn)
	if !ok {
		return "", nil, &domainerr.DomainError{Status: http.StatusNotFound, Detail: fileMissingDetail}
	}
	if st, serr := os.Stat(path); serr != nil || st.IsDir() {
		return "", nil, &domainerr.DomainError{Status: http.StatusNotFound, Detail: fileMissingDetail}
	}
	if isMarkup {
		return path, nil, nil
	}
	cov, cerr := s.jobMaskCoverage(ctx, jobID)
	if cerr != nil {
		return "", nil, cerr
	}
	return path, cov, nil
}

func (s *Service) jobMaskCoverage(ctx context.Context, jobID string) (*float64, error) {
	agg, err := s.store.AggregateImageJobUnits(ctx, jobID)
	if err != nil {
		return nil, err
	}
	for _, u := range agg.Units {
		for _, src := range u.EditSources {
			if role, _ := src["role"].(string); role == "mask" {
				if cov, ok := src["coverage"].(float64); ok {
					v := cov
					return &v, nil
				}
			}
		}
	}
	return nil, nil
}

// VerifyRestoreLayerSource checks source_sha256 or gallery_image_id ownership against jobID's primary edit source.
func (s *Service) VerifyRestoreLayerSource(ctx context.Context, jobID, sourceSHA256, galleryImageID string) error {
	if (sourceSHA256 != "") == (galleryImageID != "") {
		return &domainerr.DomainError{Status: http.StatusBadRequest, Detail: "Provide exactly one edit source identity"}
	}
	agg, err := s.store.AggregateImageJobUnits(ctx, jobID)
	if err != nil {
		return err
	}
	var allSources []map[string]any
	for _, u := range agg.Units {
		allSources = append(allSources, u.EditSources...)
	}
	var primary map[string]any
	for _, src := range allSources {
		role, _ := src["role"].(string)
		if role == "" || role == "image" {
			primary = src
			break
		}
	}
	if primary == nil {
		for _, src := range allSources {
			if role, _ := src["role"].(string); role == "reference" {
				primary = src
				break
			}
		}
	}
	expected, _ := primary["raw_sha256"].(string)
	if len(expected) != 64 || primary == nil {
		return &domainerr.DomainError{Status: http.StatusConflict, Detail: "Original edit source identity is unavailable"}
	}
	var actual string
	if sourceSHA256 != "" {
		if gid, _ := primary["gallery_image_id"].(string); gid != "" || len(sourceSHA256) != 64 || !isLowerHex(sourceSHA256) {
			return &domainerr.DomainError{Status: http.StatusConflict, Detail: "Edit source does not match this job"}
		}
		actual = sourceSHA256
	} else {
		if gid, _ := primary["gallery_image_id"].(string); gid != galleryImageID {
			return &domainerr.DomainError{Status: http.StatusConflict, Detail: "Edit source does not match this job"}
		}
		entry, err := s.gallery.GetGalleryEntry(ctx, galleryImageID)
		if err != nil {
			return err
		}
		cfg := s.cfgStore.Load()
		var gPath string
		if entry != nil {
			if p, ok := media.SafeImagePath(cfg.ImagesDir, entry.Filename); ok {
				gPath = p
			}
		}
		if gPath == "" {
			return &domainerr.DomainError{Status: http.StatusConflict, Detail: "Original gallery image is unavailable"}
		}
		sum, serr := sha256FileHex(gPath)
		if serr != nil {
			return &domainerr.DomainError{Status: http.StatusConflict, Detail: "Original gallery image is unavailable", Err: serr}
		}
		actual = sum
	}
	if subtle.ConstantTimeCompare([]byte(expected), []byte(actual)) != 1 {
		return &domainerr.DomainError{Status: http.StatusConflict, Detail: "Edit source does not match this job"}
	}
	return nil
}

func isLowerHex(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func sha256FileHex(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
