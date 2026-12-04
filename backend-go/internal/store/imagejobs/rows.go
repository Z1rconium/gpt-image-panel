package imagejobs

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/imagecost"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/media"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/redaction"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/utils"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/generation"
)

const (
	ImageJobUnitMaxRecoveries = 5
	MaxPersistedJobTextChars  = 2000
)

var (
	ErrImageJobQueueFull   = errors.New("Generation job queue is full")
	ErrEditSourceQueueFull = errors.New("Edit source queue is full")

	ActiveStatuses = map[string]bool{
		"queued":  true,
		"running": true,
	}
	TerminalStatuses = map[string]bool{
		"success":         true,
		"partial_failure": true,
		"error":           true,
		"upstream_error":  true,
		"cancelled":       true,
		"interrupted":     true,
	}

	generateJobColumns = []string{
		"job_id", "status", "stage", "message", "operation", "prompt", "size",
		"created_at", "started_at", "completed_at", "updated_at",
		"model", "quality", "output_format", "output_compression", "complexity",
		"frame_count", "frame_duration_ms", "markup_applied", "background",
		"response_format", "n", "completed_count", "success_count", "failure_count",
		"api_path", "api_preset_id", "api_preset_name", "duration", "stage_timings_json",
		"image_id", "image_url", "images_json", "image_width", "image_height",
		"usage_json", "cost_json", "streaming", "partial_images", "mask_applied",
		"paste_back", "error", "webhook_url", "unit_statuses_json",
		"agent_turn_id", "agent_conversation_id", "safety_identifier",
	}

	imageJobUnitColumns = []string{
		"unit_id", "parent_job_id", "operation", "unit_index", "status",
		"claimed_by", "claim_expires_at", "stage", "message", "error",
		"result_json", "stage_timings_json", "usage_json", "cost_json", "duration",
		"created_at", "started_at", "completed_at", "updated_at",
		"request_json", "edit_sources_json", "api_preset_id", "api_preset_name",
		"api_path", "claim_token", "attempts", "remote_json", "checkpointed",
		"recovery_count", "diagnostics_json",
	}

	generateJobColumnsSQL  = strings.Join(generateJobColumns, ", ")
	imageJobUnitColumnsSQL = strings.Join(imageJobUnitColumns, ", ")

	// imageJobUnitLeaseColumnsSQL is the light projection for fenced progress
	// updates: callers only need claim ownership plus the persisted
	// stage/message, so none of the heavy JSON columns are decoded.
	imageJobUnitLeaseColumnsSQL = "unit_id, status, stage, message, claim_expires_at, updated_at"
)

// UnitLeaseState is the lightweight projection of one image_job_units row
// returned by progress/lease-fenced updates. A nil value means the claim no
// longer owns the row.
type UnitLeaseState struct {
	UnitID         string
	Status         string
	Stage          *string
	Message        *string
	ClaimExpiresAt *string
	UpdatedAt      string
}

func scanUnitLeaseState(scanner interface{ Scan(...any) error }) (*UnitLeaseState, error) {
	var (
		u        UnitLeaseState
		stage    sql.NullString
		msg      sql.NullString
		claimExp sql.NullString
	)
	if err := scanner.Scan(&u.UnitID, &u.Status, &stage, &msg, &claimExp, &u.UpdatedAt); err != nil {
		return nil, err
	}
	u.Stage = nullStrPtr(stage)
	u.Message = nullStrPtr(msg)
	u.ClaimExpiresAt = nullStrPtr(claimExp)
	return &u, nil
}

// JobRecord mirrors one normalized row from generate_jobs.
type JobRecord struct {
	JobID               string                        `json:"job_id"`
	Status              string                        `json:"status"`
	Stage               *string                       `json:"stage"`
	Message             *string                       `json:"message"`
	Operation           *string                       `json:"operation"`
	Prompt              *string                       `json:"prompt"`
	Size                *string                       `json:"size"`
	CreatedAt           string                        `json:"created_at"`
	StartedAt           *string                       `json:"started_at"`
	CompletedAt         *string                       `json:"completed_at"`
	UpdatedAt           string                        `json:"updated_at"`
	Model               *string                       `json:"model"`
	Quality             *string                       `json:"quality"`
	OutputFormat        *string                       `json:"output_format"`
	OutputCompression   *int                          `json:"output_compression"`
	Complexity          *string                       `json:"complexity"`
	FrameCount          *int                          `json:"frame_count"`
	FrameDurationMs     *int                          `json:"frame_duration_ms"`
	MarkupApplied       *bool                         `json:"markup_applied"`
	Background          *string                       `json:"background"`
	ResponseFormat      *string                       `json:"response_format"`
	N                   *int                          `json:"n"`
	CompletedCount      *int                          `json:"completed_count"`
	SuccessCount        *int                          `json:"success_count"`
	FailureCount        *int                          `json:"failure_count"`
	APIPath             *string                       `json:"api_path"`
	APIPresetID         *string                       `json:"api_preset_id"`
	APIPresetName       *string                       `json:"api_preset_name"`
	Duration            *string                       `json:"duration"`
	StageTimings        map[string]float64            `json:"stage_timings"`
	ImageID             *string                       `json:"image_id"`
	ImageURL            *string                       `json:"image_url"`
	Images              []generation.GenerateJobImage `json:"images"`
	ImageWidth          *int                          `json:"image_width"`
	ImageHeight         *int                          `json:"image_height"`
	Usage               *imagecost.NormalizedUsage    `json:"usage"`
	Cost                *imagecost.CostEstimate       `json:"cost"`
	Streaming           *bool                         `json:"streaming"`
	PartialImages       *int                          `json:"partial_images"`
	MaskApplied         *bool                         `json:"mask_applied"`
	PasteBack           *bool                         `json:"paste_back"`
	Error               *string                       `json:"error"`
	WebhookURL          *string                       `json:"webhook_url"`
	UnitStatuses        map[string]string             `json:"unit_statuses"`
	AgentTurnID         *string                       `json:"agent_turn_id"`
	AgentConversationID *string                       `json:"agent_conversation_id"`
	SafetyIdentifier    *string                       `json:"safety_identifier"`
}

// ToGenerateJobStatus converts JobRecord to the public HTTP/SSE GenerateJobStatus schema.
func (j *JobRecord) ToGenerateJobStatus() generation.GenerateJobStatus {
	images := j.Images
	if len(images) == 0 && j.ImageID != nil && *j.ImageID != "" && j.ImageURL != nil && *j.ImageURL != "" {
		u := *j.ImageURL
		parts := strings.Split(u, "/")
		fname := parts[len(parts)-1]
		images = []generation.GenerateJobImage{{
			ImageID:     *j.ImageID,
			ImageURL:    u,
			Filename:    fname,
			ImageWidth:  j.ImageWidth,
			ImageHeight: j.ImageHeight,
			Diagnostics: []string{},
		}}
	} else if images == nil {
		images = []generation.GenerateJobImage{}
	} else {
		for i := range images {
			if images[i].Diagnostics == nil {
				images[i].Diagnostics = []string{}
			}
		}
	}
	unitStatuses := j.UnitStatuses
	if unitStatuses == nil {
		unitStatuses = map[string]string{}
	}
	stageTimings := j.StageTimings
	if stageTimings == nil {
		stageTimings = map[string]float64{}
	}
	var usageDTO *generation.UsageSummary
	if j.Usage != nil {
		raw := j.Usage.Raw
		if raw == nil {
			raw = map[string]any{}
		}
		usageDTO = &generation.UsageSummary{
			Raw:               raw,
			InputTokens:       int64PtrToIntPtr(j.Usage.InputTokens),
			OutputTokens:      int64PtrToIntPtr(j.Usage.OutputTokens),
			TextInputTokens:   int64PtrToIntPtr(j.Usage.TextInputTokens),
			ImageInputTokens:  int64PtrToIntPtr(j.Usage.ImageInputTokens),
			ImageOutputTokens: int64PtrToIntPtr(j.Usage.ImageOutputTokens),
			TotalTokens:       int64PtrToIntPtr(j.Usage.TotalTokens),
			Available:         j.Usage.Available,
		}
	}
	var costDTO *generation.CostEstimate
	if j.Cost != nil {
		costDTO = &generation.CostEstimate{
			Currency:         j.Cost.Currency,
			EstimatedCostUSD: j.Cost.EstimatedCostUSD,
			RateSource:       j.Cost.RateSource,
			PricingModel:     j.Cost.PricingModel,
			Complete:         j.Cost.Complete,
			Reason:           j.Cost.Reason,
		}
	}
	createdAt := j.CreatedAt
	updatedAt := j.UpdatedAt
	var idCopy *string
	if j.ImageID != nil && *j.ImageID != "" {
		v := *j.ImageID
		idCopy = &v
	}
	return generation.GenerateJobStatus{
		GenerateJobResponse: generation.GenerateJobResponse{
			JobID:     j.JobID,
			Status:    j.Status,
			Message:   j.Message,
			Stage:     j.Stage,
			Operation: j.Operation,
		},
		ID:                  idCopy,
		ImageID:             j.ImageID,
		ImageURL:            j.ImageURL,
		Images:              images,
		UnitStatuses:        unitStatuses,
		AgentTurnID:         j.AgentTurnID,
		AgentConversationID: j.AgentConversationID,
		Prompt:              j.Prompt,
		Size:                j.Size,
		CreatedAt:           strPtrIfNotEmpty(createdAt),
		StartedAt:           j.StartedAt,
		CompletedAt:         j.CompletedAt,
		UpdatedAt:           strPtrIfNotEmpty(updatedAt),
		ImageWidth:          j.ImageWidth,
		ImageHeight:         j.ImageHeight,
		Model:               j.Model,
		Quality:             j.Quality,
		OutputFormat:        j.OutputFormat,
		OutputCompression:   j.OutputCompression,
		Complexity:          j.Complexity,
		FrameCount:          j.FrameCount,
		FrameDurationMs:     j.FrameDurationMs,
		MarkupApplied:       j.MarkupApplied,
		Background:          j.Background,
		ResponseFormat:      j.ResponseFormat,
		SafetyIdentifier:    j.SafetyIdentifier,
		N:                   j.N,
		CompletedCount:      j.CompletedCount,
		SuccessCount:        j.SuccessCount,
		FailureCount:        j.FailureCount,
		APIPath:             j.APIPath,
		APIPresetID:         j.APIPresetID,
		APIPresetName:       j.APIPresetName,
		Duration:            j.Duration,
		StageTimings:        stageTimings,
		Usage:               usageDTO,
		Cost:                costDTO,
		Streaming:           j.Streaming,
		PartialImages:       j.PartialImages,
		MaskApplied:         j.MaskApplied,
		PasteBack:           j.PasteBack,
		Error:               j.Error,
	}
}

// UnitRecord mirrors one row from image_job_units.
type UnitRecord struct {
	UnitID        string                     `json:"unit_id"`
	ParentJobID   string                     `json:"parent_job_id"`
	Operation     string                     `json:"operation"`
	UnitIndex     int                        `json:"unit_index"`
	Status        string                     `json:"status"`
	ClaimedBy     *string                    `json:"claimed_by"`
	ClaimExpires  *string                    `json:"claim_expires_at"`
	Stage         *string                    `json:"stage"`
	Message       *string                    `json:"message"`
	Error         *string                    `json:"error"`
	Result        map[string]any             `json:"result"`
	StageTimings  map[string]float64         `json:"stage_timings"`
	Usage         *imagecost.NormalizedUsage `json:"usage"`
	Cost          *imagecost.CostEstimate    `json:"cost"`
	Duration      *string                    `json:"duration"`
	CreatedAt     string                     `json:"created_at"`
	StartedAt     *string                    `json:"started_at"`
	CompletedAt   *string                    `json:"completed_at"`
	UpdatedAt     string                     `json:"updated_at"`
	Request       map[string]any             `json:"request"`
	EditSources   []map[string]any           `json:"edit_sources"`
	APIPresetID   *string                    `json:"api_preset_id"`
	APIPresetName *string                    `json:"api_preset_name"`
	APIPath       *string                    `json:"api_path"`
	ClaimToken    *string                    `json:"claim_token"`
	Attempts      int                        `json:"attempts"`
	Remote        map[string]any             `json:"remote"`
	Checkpointed  bool                       `json:"checkpointed"`
	RecoveryCount int                        `json:"recovery_count"`
	Diagnostics   map[string]any             `json:"diagnostics"`
}

// UnitAggregate holds the aggregated unit state for a parent generate_job.
type UnitAggregate struct {
	Total          int
	Completed      int
	SuccessCount   int
	FailureCount   int
	CancelledCount int
	RunningCount   int
	QueuedCount    int
	AllTerminal    bool
	AllFailed      bool
	AllCancelled   bool
	Images         []generation.GenerateJobImage
	Failures       []*UnitRecord
	StageTimings   map[string]float64
	Usage          *imagecost.NormalizedUsage
	Cost           *imagecost.CostEstimate
	Units          []*UnitRecord
}

// QueueRuntimeMetrics holds unit running/queued counts and pending edit-source bytes.
type QueueRuntimeMetrics struct {
	Running                int64
	Queued                 int64
	PendingEditSourceBytes int64
}

func sanitizeJobText(p *string) *string {
	if p == nil {
		return nil
	}
	clean := redaction.RedactSensitiveText(*p)
	r := []rune(clean)
	if len(r) > MaxPersistedJobTextChars {
		clean = string(r[:MaxPersistedJobTextChars])
	}
	return &clean
}

func sanitizeStrVal(s string) string {
	clean := redaction.RedactSensitiveText(s)
	if utf8.RuneCountInString(clean) <= MaxPersistedJobTextChars {
		return clean
	}
	// Truncate at the byte offset of the limit-th rune instead of allocating a
	// full []rune conversion on the progress hot path.
	cut := 0
	count := 0
	for i := range clean {
		if count == MaxPersistedJobTextChars {
			cut = i
			break
		}
		count++
	}
	if cut == 0 {
		return clean
	}
	return clean[:cut]
}

func (j *JobRecord) normalize() {
	now := utils.UTCNow(time.Now().UTC())
	if j.Status == "" {
		j.Status = "queued"
	}
	if j.CreatedAt == "" {
		j.CreatedAt = now
	}
	if j.UpdatedAt == "" {
		j.UpdatedAt = now
	}
	j.Message = sanitizeJobText(j.Message)
	j.Error = sanitizeJobText(j.Error)
}

func (j *JobRecord) sqlValues() []any {
	j.normalize()
	return []any{
		j.JobID, j.Status, nullStrPtrVal(j.Stage), nullStrPtrVal(j.Message), nullStrPtrVal(j.Operation),
		nullStrPtrVal(j.Prompt), nullStrPtrVal(j.Size), j.CreatedAt, nullStrPtrVal(j.StartedAt),
		nullStrPtrVal(j.CompletedAt), j.UpdatedAt, nullStrPtrVal(j.Model), nullStrPtrVal(j.Quality),
		nullStrPtrVal(j.OutputFormat), nullIntPtrVal(j.OutputCompression), nullStrPtrVal(j.Complexity),
		nullIntPtrVal(j.FrameCount), nullIntPtrVal(j.FrameDurationMs), nullBoolIntVal(j.MarkupApplied),
		nullStrPtrVal(j.Background), nullStrPtrVal(j.ResponseFormat), nullIntPtrVal(j.N),
		nullIntPtrVal(j.CompletedCount), nullIntPtrVal(j.SuccessCount), nullIntPtrVal(j.FailureCount),
		nullStrPtrVal(j.APIPath), nullStrPtrVal(j.APIPresetID), nullStrPtrVal(j.APIPresetName),
		nullStrPtrVal(j.Duration), marshalOptionalJSON(j.StageTimings),
		nullStrPtrVal(j.ImageID), nullStrPtrVal(j.ImageURL), marshalOptionalJSON(j.Images),
		nullIntPtrVal(j.ImageWidth), nullIntPtrVal(j.ImageHeight),
		marshalOptionalJSON(j.Usage), marshalOptionalJSON(j.Cost),
		nullBoolIntVal(j.Streaming), nullIntPtrVal(j.PartialImages), nullBoolIntVal(j.MaskApplied),
		nullBoolIntVal(j.PasteBack), nullStrPtrVal(j.Error), nullStrPtrVal(j.WebhookURL),
		marshalOptionalJSON(j.UnitStatuses), nullStrPtrVal(j.AgentTurnID),
		nullStrPtrVal(j.AgentConversationID), nullStrPtrVal(j.SafetyIdentifier),
	}
}

func scanJobRecord(scanner interface{ Scan(...any) error }) (*JobRecord, error) {
	var j JobRecord
	var (
		stage, msg, op, prompt, size, startedAt, completedAt          sql.NullString
		model, quality, outFmt, complexity, bg, respFmt               sql.NullString
		outComp, frameCnt, frameDur, markupApp, nVal                  sql.NullInt64
		compCnt, succCnt, failCnt                                     sql.NullInt64
		apiPath, presetID, presetName, duration, stageTimingsJSON     sql.NullString
		imgID, imgURL, imagesJSON, usageJSON, costJSON, errStr, whURL sql.NullString
		unitStatusesJSON, agentTurnID, agentConvID, safetyID          sql.NullString
		imgW, imgH, streaming, partialImgs, maskApp, pasteBack        sql.NullInt64
	)
	err := scanner.Scan(
		&j.JobID, &j.Status, &stage, &msg, &op, &prompt, &size,
		&j.CreatedAt, &startedAt, &completedAt, &j.UpdatedAt,
		&model, &quality, &outFmt, &outComp, &complexity,
		&frameCnt, &frameDur, &markupApp, &bg,
		&respFmt, &nVal, &compCnt, &succCnt, &failCnt,
		&apiPath, &presetID, &presetName, &duration, &stageTimingsJSON,
		&imgID, &imgURL, &imagesJSON, &imgW, &imgH,
		&usageJSON, &costJSON, &streaming, &partialImgs, &maskApp,
		&pasteBack, &errStr, &whURL, &unitStatusesJSON,
		&agentTurnID, &agentConvID, &safetyID,
	)
	if err != nil {
		return nil, err
	}
	j.Stage = nullStrPtr(stage)
	j.Message = nullStrPtr(msg)
	j.Operation = nullStrPtr(op)
	j.Prompt = nullStrPtr(prompt)
	j.Size = nullStrPtr(size)
	j.StartedAt = nullStrPtr(startedAt)
	j.CompletedAt = nullStrPtr(completedAt)
	j.Model = nullStrPtr(model)
	j.Quality = nullStrPtr(quality)
	j.OutputFormat = nullStrPtr(outFmt)
	j.OutputCompression = nullIntPtr(outComp)
	j.Complexity = nullStrPtr(complexity)
	j.FrameCount = nullIntPtr(frameCnt)
	j.FrameDurationMs = nullIntPtr(frameDur)
	j.MarkupApplied = nullBoolPtr(markupApp)
	j.Background = nullStrPtr(bg)
	j.ResponseFormat = nullStrPtr(respFmt)
	j.N = nullIntPtr(nVal)
	j.CompletedCount = nullIntPtr(compCnt)
	j.SuccessCount = nullIntPtr(succCnt)
	j.FailureCount = nullIntPtr(failCnt)
	j.APIPath = nullStrPtr(apiPath)
	j.APIPresetID = nullStrPtr(presetID)
	j.APIPresetName = nullStrPtr(presetName)
	j.Duration = nullStrPtr(duration)
	if stageTimingsJSON.Valid && stageTimingsJSON.String != "" {
		var m map[string]float64
		if json.Unmarshal([]byte(stageTimingsJSON.String), &m) == nil {
			j.StageTimings = m
		}
	}
	j.ImageID = nullStrPtr(imgID)
	j.ImageURL = nullStrPtr(imgURL)
	if imagesJSON.Valid && imagesJSON.String != "" {
		var imgs []generation.GenerateJobImage
		if json.Unmarshal([]byte(imagesJSON.String), &imgs) == nil {
			j.Images = imgs
		}
	}
	j.ImageWidth = nullIntPtr(imgW)
	j.ImageHeight = nullIntPtr(imgH)
	if usageJSON.Valid && usageJSON.String != "" {
		var u imagecost.NormalizedUsage
		if json.Unmarshal([]byte(usageJSON.String), &u) == nil {
			j.Usage = &u
		}
	}
	if costJSON.Valid && costJSON.String != "" {
		var c imagecost.CostEstimate
		if json.Unmarshal([]byte(costJSON.String), &c) == nil {
			j.Cost = &c
		}
	}
	j.Streaming = nullBoolPtr(streaming)
	j.PartialImages = nullIntPtr(partialImgs)
	j.MaskApplied = nullBoolPtr(maskApp)
	j.PasteBack = nullBoolPtr(pasteBack)
	j.Error = nullStrPtr(errStr)
	j.WebhookURL = nullStrPtr(whURL)
	if unitStatusesJSON.Valid && unitStatusesJSON.String != "" {
		var us map[string]string
		if json.Unmarshal([]byte(unitStatusesJSON.String), &us) == nil {
			j.UnitStatuses = us
		}
	}
	j.AgentTurnID = nullStrPtr(agentTurnID)
	j.AgentConversationID = nullStrPtr(agentConvID)
	j.SafetyIdentifier = nullStrPtr(safetyID)
	return &j, nil
}

// sqlValues returns the INSERT column values for one unit. The two shared
// JSON columns (request_json, edit_sources_json) are pre-encoded by the
// caller, so batch inserts of identical units encode them only once.
func (u *UnitRecord) sqlValues(requestJSON, editSourcesJSON string) []any {
	cp := 0
	if u.Checkpointed {
		cp = 1
	}
	return []any{
		u.UnitID, u.ParentJobID, u.Operation, u.UnitIndex, u.Status,
		nullStrPtrVal(u.ClaimedBy), nullStrPtrVal(u.ClaimExpires),
		nullStrPtrVal(u.Stage), nullStrPtrVal(u.Message), nullStrPtrVal(u.Error),
		marshalOptionalJSON(u.Result), marshalOptionalJSON(u.StageTimings),
		marshalOptionalJSON(u.Usage), marshalOptionalJSON(u.Cost), nullStrPtrVal(u.Duration),
		u.CreatedAt, nullStrPtrVal(u.StartedAt), nullStrPtrVal(u.CompletedAt), u.UpdatedAt,
		requestJSON, editSourcesJSON,
		nullStrPtrVal(u.APIPresetID), nullStrPtrVal(u.APIPresetName), nullStrPtrVal(u.APIPath),
		nullStrPtrVal(u.ClaimToken), u.Attempts, marshalOptionalJSON(u.Remote), cp,
		u.RecoveryCount, marshalOptionalJSON(u.Diagnostics),
	}
}

func scanUnitRecord(scanner interface{ Scan(...any) error }) (*UnitRecord, error) {
	var u UnitRecord
	var (
		claimedBy, claimExp, stage, msg, errStr        sql.NullString
		resJSON, stJSON, usageJSON, costJSON, duration sql.NullString
		startedAt, completedAt, reqJSON, editJSON      sql.NullString
		presetID, presetName, apiPath, claimToken      sql.NullString
		remoteJSON, diagJSON                           sql.NullString
		checkpointed                                   int
	)
	err := scanner.Scan(
		&u.UnitID, &u.ParentJobID, &u.Operation, &u.UnitIndex, &u.Status,
		&claimedBy, &claimExp, &stage, &msg, &errStr,
		&resJSON, &stJSON, &usageJSON, &costJSON, &duration,
		&u.CreatedAt, &startedAt, &completedAt, &u.UpdatedAt,
		&reqJSON, &editJSON, &presetID, &presetName, &apiPath,
		&claimToken, &u.Attempts, &remoteJSON, &checkpointed,
		&u.RecoveryCount, &diagJSON,
	)
	if err != nil {
		return nil, err
	}
	u.ClaimedBy = nullStrPtr(claimedBy)
	u.ClaimExpires = nullStrPtr(claimExp)
	u.Stage = nullStrPtr(stage)
	u.Message = nullStrPtr(msg)
	u.Error = nullStrPtr(errStr)
	u.Duration = nullStrPtr(duration)
	u.StartedAt = nullStrPtr(startedAt)
	u.CompletedAt = nullStrPtr(completedAt)
	u.APIPresetID = nullStrPtr(presetID)
	u.APIPresetName = nullStrPtr(presetName)
	u.APIPath = nullStrPtr(apiPath)
	u.ClaimToken = nullStrPtr(claimToken)
	u.Checkpointed = checkpointed != 0

	if resJSON.Valid && resJSON.String != "" {
		_ = json.Unmarshal([]byte(resJSON.String), &u.Result)
	}
	if u.Result == nil {
		u.Result = map[string]any{}
	}
	if stJSON.Valid && stJSON.String != "" {
		_ = json.Unmarshal([]byte(stJSON.String), &u.StageTimings)
	}
	if u.StageTimings == nil {
		u.StageTimings = map[string]float64{}
	}
	if usageJSON.Valid && usageJSON.String != "" {
		var usg imagecost.NormalizedUsage
		if json.Unmarshal([]byte(usageJSON.String), &usg) == nil {
			u.Usage = &usg
		}
	}
	if costJSON.Valid && costJSON.String != "" {
		var c imagecost.CostEstimate
		if json.Unmarshal([]byte(costJSON.String), &c) == nil {
			u.Cost = &c
		}
	}
	if reqJSON.Valid && reqJSON.String != "" {
		_ = json.Unmarshal([]byte(reqJSON.String), &u.Request)
	}
	if u.Request == nil {
		u.Request = map[string]any{}
	}
	if editJSON.Valid && editJSON.String != "" {
		_ = json.Unmarshal([]byte(editJSON.String), &u.EditSources)
	}
	if u.EditSources == nil {
		u.EditSources = []map[string]any{}
	}
	if remoteJSON.Valid && remoteJSON.String != "" {
		_ = json.Unmarshal([]byte(remoteJSON.String), &u.Remote)
	}
	if diagJSON.Valid && diagJSON.String != "" {
		_ = json.Unmarshal([]byte(diagJSON.String), &u.Diagnostics)
	}
	return &u, nil
}

func deletePersistedMasksForJobs(masksDir string, jobIDs []string) {
	if masksDir == "" || len(jobIDs) == 0 {
		return
	}
	for _, id := range jobIDs {
		for _, fn := range []string{id + ".png", id + "-markup.png"} {
			if p, ok := media.SafeMaskPath(masksDir, fn); ok {
				_ = os.Remove(p)
			}
		}
	}
	_ = filepath.Join
}

func nullStrPtr(ns sql.NullString) *string {
	if !ns.Valid {
		return nil
	}
	v := ns.String
	return &v
}

func nullIntPtr(ni sql.NullInt64) *int {
	if !ni.Valid {
		return nil
	}
	v := int(ni.Int64)
	return &v
}

func nullBoolPtr(ni sql.NullInt64) *bool {
	if !ni.Valid {
		return nil
	}
	v := ni.Int64 != 0
	return &v
}

func nullStrPtrVal(p *string) any {
	if p == nil {
		return nil
	}
	return *p
}

func nullIntPtrVal(p *int) any {
	if p == nil {
		return nil
	}
	return *p
}

func nullBoolIntVal(p *bool) any {
	if p == nil {
		return nil
	}
	if *p {
		return 1
	}
	return 0
}

func int64PtrToIntPtr(p *int64) *int {
	if p == nil {
		return nil
	}
	v := int(*p)
	return &v
}

func strPtrIfNotEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func marshalOptionalJSON(v any) any {
	if v == nil {
		return nil
	}
	switch x := v.(type) {
	case *imagecost.NormalizedUsage:
		if x == nil {
			return nil
		}
	case *imagecost.CostEstimate:
		if x == nil {
			return nil
		}
	case map[string]float64:
		if x == nil {
			return nil
		}
	case map[string]string:
		if x == nil {
			return nil
		}
	case map[string]any:
		if x == nil {
			return nil
		}
	case []generation.GenerateJobImage:
		if x == nil {
			return nil
		}
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	return string(b)
}

func marshalJSONDefault(v any, def string) string {
	b, err := json.Marshal(v)
	if err != nil || string(b) == "null" {
		return def
	}
	return string(b)
}

var _ = fmt.Sprint
