package imagejobs

import (
	"context"
	"net/http"
	"strings"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/apipaths"
	domainerr "github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/errors"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/imagemodels"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/imaging"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/providermapping"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/secrets"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/generation"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/provider"
	ijstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/imagejobs"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/settings"
)

const editInputLimitBytes = 50 * 1024 * 1024

var (
	streamableAPIPaths = map[string]bool{
		"/v1/images/generations": true,
		"/v1/images/edits":       true,
		"/v1/responses":          true,
	}
	image2526EditContentTypes = map[string]bool{
		"image/png":  true,
		"image/jpeg": true,
		"image/webp": true,
	}
)

// EditImageSource mirrors backend/app/services/edit_source_types.py:EditImageSource.
type EditImageSource struct {
	TempPath       string
	ByteSize       int64
	Filename       string
	ContentType    string
	Role           string // "image", "mask", "markup", "reference"
	Coverage       *float64
	Width          int
	Height         int
	RawSHA256      *string
	GalleryImageID *string
}

// ToPayload converts EditImageSource to its persisted JSON map representation.
func (s EditImageSource) ToPayload() map[string]any {
	return map[string]any{
		"temp_path":        s.TempPath,
		"byte_size":        s.ByteSize,
		"filename":         s.Filename,
		"content_type":     s.ContentType,
		"role":             s.Role,
		"coverage":         optFloatVal(s.Coverage),
		"width":            s.Width,
		"height":           s.Height,
		"raw_sha256":       optStrVal(s.RawSHA256),
		"gallery_image_id": optStrVal(s.GalleryImageID),
	}
}

// EditSourceFromPayload restores an EditImageSource from a persisted unit edit_sources_json entry.
func EditSourceFromPayload(m map[string]any) EditImageSource {
	role, _ := m["role"].(string)
	if role != "mask" && role != "markup" {
		role = "image"
	}
	fn, _ := m["filename"].(string)
	if fn == "" {
		fn = "image.png"
	}
	ct, _ := m["content_type"].(string)
	if ct == "" {
		ct = "application/octet-stream"
	}
	tp, _ := m["temp_path"].(string)
	var cov *float64
	if f, ok := m["coverage"].(float64); ok {
		cov = &f
	}
	var sha *string
	if s, ok := m["raw_sha256"].(string); ok && s != "" {
		sha = &s
	}
	var gid *string
	if s, ok := m["gallery_image_id"].(string); ok && s != "" {
		gid = &s
	}
	return EditImageSource{
		TempPath:       tp,
		ByteSize:       int64(intFromAny(m["byte_size"])),
		Filename:       fn,
		ContentType:    ct,
		Role:           role,
		Coverage:       cov,
		Width:          intFromAny(m["width"]),
		Height:         intFromAny(m["height"]),
		RawSHA256:      sha,
		GalleryImageID: gid,
	}
}

// EditInputs groups staged source images, mask, and markup. UploadReservation
// carries the pre-enqueue staging reservation (P1-10) for router- and
// agent-driven edit requests and is handed off atomically at enqueue.
type EditInputs struct {
	Sources           []EditImageSource
	Mask              *EditImageSource
	Markup            *EditImageSource
	UploadReservation *EditUploadReservation
}

// AllSources returns Sources followed by optional Mask and Markup.
func (e *EditInputs) AllSources() []EditImageSource {
	if e == nil {
		return nil
	}
	out := append([]EditImageSource(nil), e.Sources...)
	if e.Mask != nil {
		out = append(out, *e.Mask)
	}
	if e.Markup != nil {
		out = append(out, *e.Markup)
	}
	return out
}

// AdmittedJob carries normalized request, preset, resolved model/path, and optional mask info.
type AdmittedJob struct {
	Generate  *generation.GenerateRequest
	Edit      *generation.EditRequest
	Operation string // "generation" or "edit"
	Preset    settings.PresetRecord
	APIPath   string
	Model     string
	MaskInfo  *imaging.EditMaskInfo
	Inputs    *EditInputs
}

// ResolveEffectivePreset selects pinned or active preset and applies an optional non-secret snapshot.
func ResolveEffectivePreset(apiPresetID *string, payload *settings.SettingsPayload, snapshot *settings.PresetRecord) (settings.PresetRecord, error) {
	if payload == nil {
		return settings.PresetRecord{}, &domainerr.DomainError{Status: http.StatusUnprocessableEntity, Detail: "API preset not found"}
	}
	preset, ok := payload.FindPreset(apiPresetID)
	if !ok {
		return settings.PresetRecord{}, &domainerr.DomainError{Status: http.StatusUnprocessableEntity, Detail: "API preset not found"}
	}
	if snapshot != nil {
		if snapshot.ID != preset.ID {
			return settings.PresetRecord{}, &domainerr.DomainError{
				Status: http.StatusUnprocessableEntity,
				Detail: "The image preset snapshot does not match the selected preset.",
			}
		}
		if !secrets.SameOrigin(preset.APIURL, snapshot.APIURL) {
			return settings.PresetRecord{}, &domainerr.DomainError{
				Status: http.StatusUnprocessableEntity,
				Detail: "The image preset endpoint changed after this turn was accepted. Start a new turn to use it.",
			}
		}
		merged := preset
		merged.Name = snapshot.Name
		merged.APIURL = snapshot.APIURL
		merged.APIPath = snapshot.APIPath
		merged.DefaultModel = snapshot.DefaultModel
		merged.DefaultResponseFormat = snapshot.DefaultResponseFormat
		merged.ProviderKind = snapshot.ProviderKind
		merged.ProviderConfig = snapshot.ProviderConfig
		merged.PromptGuard = snapshot.PromptGuard
		merged.SupportsMask = snapshot.SupportsMask
		merged.Capabilities = snapshot.Capabilities
		return merged, nil
	}
	return preset, nil
}

func resolvedModelName(req *generation.GenerateRequest, preset settings.PresetRecord, apiPath string) string {
	var requested string
	if req.FieldsSet["model"] {
		requested = strings.TrimSpace(req.Model)
	}
	if requested != "" {
		return requested
	}
	return apipaths.NormalizeDefaultModel(preset.DefaultModel, apiPath, nil)
}

func validateAsyncProviderCapabilities(
	req *generation.GenerateRequest,
	operation string,
	preset settings.PresetRecord,
	edit *EditInputs,
) error {
	if apipaths.NormalizeProviderKind(preset.ProviderKind) != apipaths.ProviderKindAsyncJSON {
		return nil
	}
	resolved, err := provider.ResolveProviderConfig(preset.ProviderConfig)
	if err != nil {
		return &domainerr.DomainError{Status: http.StatusUnprocessableEntity, Detail: err.Error(), Err: err}
	}
	// ProviderCapabilitiesFromRaw would resolve the same config a second time;
	// the resolved snapshot already carries identical capabilities.
	caps := resolved.Capabilities
	var activeVars map[string]bool
	if operation == "edit" {
		if resolved.EditSubmit != nil {
			activeVars = sliceToBoolSet(providermapping.ExtractTemplateVariables(resolved.EditSubmit.Body))
		}
	} else {
		activeVars = sliceToBoolSet(providermapping.ExtractTemplateVariables(resolved.Submit.Body))
	}

	if req.Complexity != nil && !activeVars["complexity"] {
		return &domainerr.DomainError{Status: http.StatusUnprocessableEntity, Detail: "Provider mapping does not send complexity for this operation"}
	}
	if req.OutputFormat == "gif" && (!activeVars["frame_count"] || !activeVars["frame_duration_ms"]) {
		return &domainerr.DomainError{Status: http.StatusUnprocessableEntity, Detail: "Provider mapping does not send animation controls for this operation"}
	}
	if req.Complexity != nil && !caps.Complexity {
		return &domainerr.DomainError{Status: http.StatusUnprocessableEntity, Detail: "Provider mapping does not send complexity"}
	}
	if req.OutputFormat == "gif" && !caps.Animation {
		return &domainerr.DomainError{Status: http.StatusUnprocessableEntity, Detail: "Provider mapping does not send animation controls"}
	}
	for _, s := range edit.AllSources() {
		if s.Role == "markup" && !caps.Markup {
			return &domainerr.DomainError{Status: http.StatusUnprocessableEntity, Detail: "Provider mapping does not send markup"}
		}
	}
	if operation == "edit" {
		if !caps.Edit {
			return &domainerr.DomainError{
				Status: http.StatusUnprocessableEntity,
				Detail: "This provider mapping does not declare image edit support; add an edit_submit section to provider_config",
			}
		}
		for _, s := range edit.AllSources() {
			if s.Role == "mask" && !caps.Mask {
				return &domainerr.DomainError{
					Status: http.StatusUnprocessableEntity,
					Detail: "This provider mapping cannot send an edit mask; configure edit_submit.files.mask (multipart) or {{mask}} in a JSON body",
				}
			}
		}
	}
	if req.Stream {
		return &domainerr.DomainError{Status: http.StatusUnprocessableEntity, Detail: "Streaming preview is not available for async providers"}
	}
	if req.Background == "transparent" && !caps.TransparentBackground {
		return &domainerr.DomainError{
			Status: http.StatusUnprocessableEntity,
			Detail: "This provider mapping does not declare native transparent background support; pick a chroma background or declare capabilities.transparent_background in provider_config",
		}
	}
	allowedFmt := false
	for _, f := range caps.Formats {
		if f == req.OutputFormat {
			allowedFmt = true
			break
		}
	}
	if !allowedFmt {
		return &domainerr.DomainError{
			Status: http.StatusUnprocessableEntity,
			Detail: "This provider mapping supports output formats " + strings.Join(caps.Formats, "/") + "; '" + req.OutputFormat + "' was requested",
		}
	}
	return nil
}

// AdmitImageJob validates and normalizes an image generation or edit request without mutating inputs.
func AdmitImageJob(
	genReq *generation.GenerateRequest,
	editReq *generation.EditRequest,
	operation string,
	preset settings.PresetRecord,
	apiPath string,
	edit *EditInputs,
	maskInfo *imaging.EditMaskInfo,
	maskPasteBackDefault bool,
) (*AdmittedJob, error) {
	var normGen *generation.GenerateRequest
	var normEdit *generation.EditRequest
	if operation == "edit" && editReq != nil {
		normEdit = editReq.Clone()
		normGen = &normEdit.GenerateRequest
	} else if genReq != nil {
		normGen = genReq.Clone()
	} else if editReq != nil {
		normEdit = editReq.Clone()
		normGen = &normEdit.GenerateRequest
	}
	effectiveModel := resolvedModelName(normGen, preset, apiPath)
	normGen.Model = effectiveModel

	if !normGen.FieldsSet["response_format"] {
		rf := preset.DefaultResponseFormat
		defRF := apipaths.NormalizeDefaultResponseFormat(&rf)
		if defRF != "" {
			normGen.ResponseFormat = &defRF
		} else {
			normGen.ResponseFormat = nil
		}
	}

	if operation == "edit" && edit != nil {
		if edit.Mask != nil && edit.Markup != nil {
			return nil, &domainerr.DomainError{Status: http.StatusUnprocessableEntity, Detail: "Mask and markup cannot be combined"}
		}
		if edit.Markup != nil && !imagemodels.IsImage26(effectiveModel) {
			return nil, &domainerr.DomainError{Status: http.StatusUnprocessableEntity, Detail: "Markup requires GPT Image 2.6"}
		}
	}

	if err := normGen.NormalizeModelOptions(apiPath); err != nil {
		return nil, &domainerr.DomainError{Status: http.StatusUnprocessableEntity, Detail: err.Error(), Err: err}
	}
	if (normGen.OutputFormat == "svg" || normGen.OutputFormat == "gif") && normGen.FieldsSet["partial_images"] {
		return nil, &domainerr.DomainError{Status: http.StatusUnprocessableEntity, Detail: "SVG/GIF does not support partial_images"}
	}

	resolvedEdit := edit
	if operation == "edit" && edit != nil {
		if edit.Mask != nil && normGen.OutputFormat == "gif" {
			return nil, &domainerr.DomainError{Status: http.StatusUnprocessableEntity, Detail: "GIF output does not support edit masks"}
		}
		if normEdit != nil {
			if edit.Markup != nil {
				f := false
				normEdit.PasteBack = &f
			} else if edit.Mask != nil && normEdit.PasteBack == nil {
				d := maskPasteBackDefault
				normEdit.PasteBack = &d
			}
		}
		if edit.Mask != nil && maskInfo != nil {
			copied := *edit
			mCopy := *edit.Mask
			cov := maskInfo.TransparentRatio
			mCopy.Coverage = &cov
			copied.Mask = &mCopy
			resolvedEdit = &copied
		}
	}

	if operation == "edit" && (imagemodels.IsImage25(normGen.Model) || imagemodels.IsImage26(normGen.Model)) && resolvedEdit != nil {
		for _, src := range resolvedEdit.AllSources() {
			if !image2526EditContentTypes[src.ContentType] {
				return nil, &domainerr.DomainError{
					Status: http.StatusUnprocessableEntity,
					Detail: "GPT Image 2.5/2.6 edit inputs must be PNG, JPEG or WebP; convert this image before editing",
				}
			}
			if src.ByteSize >= editInputLimitBytes {
				return nil, &domainerr.DomainError{
					Status: http.StatusUnprocessableEntity,
					Detail: "GPT Image 2.5/2.6 edit inputs must be smaller than 50 MB",
				}
			}
		}
	}

	if err := validateAsyncProviderCapabilities(normGen, operation, preset, resolvedEdit); err != nil {
		return nil, err
	}

	if normGen.Stream && !streamableAPIPaths[apiPath] {
		return nil, &domainerr.DomainError{
			Status: http.StatusUnprocessableEntity,
			Detail: "Streaming preview requires /v1/images/generations, /v1/images/edits or /v1/responses",
		}
	}

	return &AdmittedJob{
		Generate:  normGen,
		Edit:      normEdit,
		Operation: operation,
		Preset:    preset,
		APIPath:   apiPath,
		Model:     normGen.Model,
		MaskInfo:  maskInfo,
		Inputs:    resolvedEdit,
	}, nil
}

// BuildActivePresetSnapshot loads settings and returns the active preset id plus a credential-free config map.
func (s *Service) BuildActivePresetSnapshot(ctx context.Context) (string, map[string]any, error) {
	st, err := s.settings.LoadSettingsVerified(ctx)
	if err != nil {
		return "", nil, err
	}
	preset, ok := st.FindPreset(nil)
	if !ok {
		return "default", nil, nil
	}
	id := strings.TrimSpace(preset.ID)
	if id == "" {
		id = "default"
	}
	snap := map[string]any{
		"id":                      id,
		"name":                    preset.Name,
		"api_url":                 preset.APIURL,
		"api_path":                preset.APIPath,
		"default_model":           preset.DefaultModel,
		"default_response_format": preset.DefaultResponseFormat,
		"provider_kind":           preset.ProviderKind,
		"provider_config":         preset.ProviderConfig,
		"prompt_guard":            preset.PromptGuard,
		"supports_mask":           preset.SupportsMask,
	}
	return id, snap, nil
}

// PresetSnapshotFromMap converts a persisted preset snapshot map into a PresetRecord for ResolveEffectivePreset.
func PresetSnapshotFromMap(snap map[string]any) *settings.PresetRecord {
	if snap == nil {
		return nil
	}
	rec := &settings.PresetRecord{}
	if id, ok := snap["id"].(string); ok {
		rec.ID = id
	}
	applyNonSecretPresetSnapshot(rec, snap)
	return rec
}

// AdmitGeneration loads settings, resolves the preset/api_path, and validates generation admission.
func (s *Service) AdmitGeneration(ctx context.Context, req *generation.GenerateRequest, snapshot *settings.PresetRecord) (*AdmittedJob, error) {
	st, err := s.settings.LoadSettingsVerified(ctx)
	if err != nil {
		return nil, err
	}
	preset, err := ResolveEffectivePreset(req.APIPresetID, st, snapshot)
	if err != nil {
		return nil, err
	}
	cfg := s.cfgStore.Load()
	apiPath := apipaths.NormalizeAPIPath(preset.APIPath, cfg)
	if req.APIPath != nil && *req.APIPath != "" {
		apiPath = apipaths.NormalizeAPIPath(*req.APIPath, cfg)
	}
	return AdmitImageJob(req, nil, "generation", preset, apiPath, nil, nil, cfg.MaskPasteBackDefault)
}

// AdmitEdit loads settings, validates uploaded markup/mask files, and admits an edit request.
func (s *Service) AdmitEdit(ctx context.Context, req *generation.EditRequest, edit *EditInputs, snapshot *settings.PresetRecord) (*AdmittedJob, error) {
	st, err := s.settings.LoadSettingsVerified(ctx)
	if err != nil {
		return nil, err
	}
	preset, err := ResolveEffectivePreset(req.APIPresetID, st, snapshot)
	if err != nil {
		return nil, err
	}
	cfg := s.cfgStore.Load()
	if edit != nil && edit.Mask != nil && edit.Markup != nil {
		return nil, &domainerr.DomainError{Status: http.StatusUnprocessableEntity, Detail: "Mask and markup cannot be combined"}
	}
	if edit != nil && edit.Markup != nil {
		if len(edit.Sources) == 0 {
			return nil, &domainerr.DomainError{Status: http.StatusUnprocessableEntity, Detail: "Upload image is required."}
		}
		if !imagemodels.IsImage26(resolvedModelName(&req.GenerateRequest, preset, "/v1/images/edits")) {
			return nil, &domainerr.DomainError{Status: http.StatusUnprocessableEntity, Detail: "Markup requires GPT Image 2.6"}
		}
		if err := imaging.ValidateEditMarkup(edit.Markup.TempPath, edit.Sources[0].Width, edit.Sources[0].Height); err != nil {
			return nil, &domainerr.DomainError{Status: http.StatusUnprocessableEntity, Detail: err.Error(), Err: err}
		}
	}
	var maskInfo *imaging.EditMaskInfo
	if edit != nil && edit.Mask != nil {
		if len(edit.Sources) == 0 {
			return nil, &domainerr.DomainError{Status: http.StatusUnprocessableEntity, Detail: "Upload image is required."}
		}
		primary := edit.Sources[0]
		var info imaging.EditMaskInfo
		var merr error
		maxPixels := int64(cfg.MaxImagePixels)
		if primary.Width > 0 && primary.Height > 0 {
			info, merr = imaging.ValidateEditMaskFile(edit.Mask.TempPath, primary.Width, primary.Height, maxPixels)
		} else {
			info, merr = imaging.ValidateEditMaskAgainstPrimaryPath(edit.Mask.TempPath, primary.TempPath, primary.Filename, primary.ContentType, maxPixels)
		}
		if merr != nil {
			return nil, &domainerr.DomainError{Status: http.StatusUnprocessableEntity, Detail: merr.Error(), Err: merr}
		}
		maskInfo = &info
	}
	return AdmitImageJob(nil, req, "edit", preset, "/v1/images/edits", edit, maskInfo, cfg.MaskPasteBackDefault)
}

// QueueAgentGeneration admits and enqueues an Agent-triggered image generation job pinned to snapshot.
func (s *Service) QueueAgentGeneration(
	ctx context.Context,
	req *generation.GenerateRequest,
	snapshot *settings.PresetRecord,
	agentTurnID, agentConversationID string,
	opts ...ijstore.EnqueueImageJobOption,
) (generation.GenerateJobResponse, error) {
	admitted, err := s.AdmitGeneration(ctx, req, snapshot)
	if err != nil {
		return generation.GenerateJobResponse{}, err
	}
	return s.Enqueue(ctx, admitted, "Queued image generation", "", &agentTurnID, &agentConversationID, opts...)
}

// QueueAgentEdit admits and enqueues an Agent-triggered image edit job pinned to snapshot.
func (s *Service) QueueAgentEdit(
	ctx context.Context,
	req *generation.EditRequest,
	inputs *EditInputs,
	snapshot *settings.PresetRecord,
	agentTurnID, agentConversationID string,
	opts ...ijstore.EnqueueImageJobOption,
) (generation.GenerateJobResponse, error) {
	admitted, err := s.AdmitEdit(ctx, req, inputs, snapshot)
	if err != nil {
		return generation.GenerateJobResponse{}, err
	}
	return s.Enqueue(ctx, admitted, "Queued image edit", "", &agentTurnID, &agentConversationID, opts...)
}

func sliceToBoolSet(items []string) map[string]bool {
	out := make(map[string]bool, len(items))
	for _, s := range items {
		out[s] = true
	}
	return out
}

func optFloatVal(p *float64) any {
	if p == nil {
		return nil
	}
	return *p
}

func optStrVal(p *string) any {
	if p == nil {
		return nil
	}
	return *p
}

func intFromAny(v any) int {
	switch x := v.(type) {
	case float64:
		return int(x)
	case int:
		return x
	case int64:
		return int(x)
	}
	return 0
}
