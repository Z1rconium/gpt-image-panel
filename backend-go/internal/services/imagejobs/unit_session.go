package imagejobs

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log/slog"
	"strconv"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/apipaths"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/diagnostics"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/imagecost"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/media"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/observability"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/secrets"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/upstream"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/generation"
	ijstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/imagejobs"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/settings"
)

func newClaimTokenHex() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// GalleryEntryJobImage projects a GalleryEntry into the nested GenerateJobImage summary item.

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

func (e *unitExecution) stageTimingsSnapshot() map[string]float64 {
	if e.stageTimer == nil {
		return map[string]float64{}
	}
	return e.stageTimer.Snapshot()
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
