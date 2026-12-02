package settings

import (
	"bytes"
	"fmt"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/apipaths"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/secrets"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/validators"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/validate"
)

const (
	PresetExportFormat   = "gpt-image-panel-presets"
	PresetExportVersion  = 1
	MaxPresetImportBytes = 256 * 1024
	MaxImportedPresets   = 50
)

var (
	presetCreateFields = map[string]struct{}{
		"name":                    {},
		"api_url":                 {},
		"api_key":                 {},
		"api_path":                {},
		"default_model":           {},
		"default_response_format": {},
		"supports_mask":           {},
		"prompt_guard":            {},
		"provider_kind":           {},
		"provider_config":         {},
		"source_preset_id":        {},
	}
	credentialProbeFields = map[string]struct{}{
		"use_credentials": {},
	}
	presetExportFields = map[string]struct{}{
		"preset_id": {},
	}
	presetExportItemFields = map[string]struct{}{
		"name":                    {},
		"api_url":                 {},
		"api_path":                {},
		"default_model":           {},
		"default_response_format": {},
		"supports_mask":           {},
		"prompt_guard":            {},
		"provider_kind":           {},
		"provider_config":         {},
	}
	presetExportPackageFields = map[string]struct{}{
		"format":         {},
		"format_version": {},
		"exported_at":    {},
		"presets":        {},
	}
	presetImportPreviewFields = map[string]struct{}{
		"package": {},
	}
	presetImportApplyItemFields = map[string]struct{}{
		"index":            {},
		"action":           {},
		"target_preset_id": {},
	}
	presetImportApplyFields = map[string]struct{}{
		"package": {},
		"items":   {},
	}
	presetOrderFields = map[string]struct{}{
		"preset_ids": {},
	}
	allowedImportActions = []string{"create", "update", "skip"}
)

// ApiPresetResponse mirrors backend/app/schemas/presets.py:ApiPresetResponse.
type ApiPresetResponse struct {
	ID                    string         `json:"id"`
	Name                  string         `json:"name"`
	APIURL                string         `json:"api_url"`
	APIPath               string         `json:"api_path"`
	DefaultModel          string         `json:"default_model"`
	DefaultResponseFormat string         `json:"default_response_format"`
	SupportsMask          bool           `json:"supports_mask"`
	PromptGuard           bool           `json:"prompt_guard"`
	ProviderKind          string         `json:"provider_kind"`
	ProviderConfig        map[string]any `json:"provider_config"`
	ProviderCapabilities  map[string]any `json:"provider_capabilities"`
	APIKeyMasked          string         `json:"api_key_masked"`
	HasAPIKey             bool           `json:"has_api_key"`
	APIKeySource          string         `json:"api_key_source"`
	APIKeyEnvVar          *string        `json:"api_key_env_var"`
	APIKeySecretID        *string        `json:"api_key_secret_id"`
}

// PresetCreateRequest mirrors PresetCreateRequest.
type PresetCreateRequest struct {
	Name                  *string        `json:"name"`
	APIURL                *string        `json:"api_url"`
	APIKey                *string        `json:"api_key"`
	APIPath               *string        `json:"api_path"`
	DefaultModel          *string        `json:"default_model"`
	DefaultResponseFormat *string        `json:"default_response_format"`
	SupportsMask          *bool          `json:"supports_mask"`
	PromptGuard           *bool          `json:"prompt_guard"`
	ProviderKind          *string        `json:"provider_kind"`
	ProviderConfig        map[string]any `json:"provider_config"`
	SourcePresetID        *string        `json:"source_preset_id"`
}

// PresetHealthCheck mirrors PresetHealthCheck.
type PresetHealthCheck struct {
	Name    string `json:"name"`
	Status  string `json:"status"`
	Message string `json:"message"`
}

// PresetHealthResponse mirrors PresetHealthResponse / R2HealthResponse.
type PresetHealthResponse struct {
	Status string              `json:"status"`
	Checks []PresetHealthCheck `json:"checks"`
}

// CredentialProbeRequest mirrors CredentialProbeRequest.
type CredentialProbeRequest struct {
	UseCredentials bool `json:"use_credentials"`
}

// PresetExportItem mirrors PresetExportItem.
type PresetExportItem struct {
	Name                  string         `json:"name"`
	APIURL                string         `json:"api_url"`
	APIPath               string         `json:"api_path"`
	DefaultModel          string         `json:"default_model"`
	DefaultResponseFormat string         `json:"default_response_format"`
	SupportsMask          bool           `json:"supports_mask"`
	PromptGuard           bool           `json:"prompt_guard"`
	ProviderKind          string         `json:"provider_kind"`
	ProviderConfig        map[string]any `json:"provider_config"`
}

// PresetExportPackage mirrors PresetExportPackage.
type PresetExportPackage struct {
	Format        string             `json:"format"`
	FormatVersion int                `json:"format_version"`
	ExportedAt    *string            `json:"exported_at"`
	Presets       []PresetExportItem `json:"presets"`
}

// PresetExportRequest mirrors PresetExportRequest.
type PresetExportRequest struct {
	PresetID string `json:"preset_id"`
}

// PresetImportIssue mirrors PresetImportIssue.
type PresetImportIssue struct {
	Path    string `json:"path"`
	Message string `json:"message"`
}

// PresetImportPreviewItem mirrors PresetImportPreviewItem.
type PresetImportPreviewItem struct {
	Index               int      `json:"index"`
	Name                string   `json:"name"`
	APIURL              string   `json:"api_url"`
	ProviderKind        string   `json:"provider_kind"`
	DuplicatePresetID   *string  `json:"duplicate_preset_id"`
	DuplicatePresetName *string  `json:"duplicate_preset_name"`
	WillReuseAPIKey     bool     `json:"will_reuse_api_key"`
	Warnings            []string `json:"warnings"`
}

// PresetImportPreviewResponse mirrors PresetImportPreviewResponse.
type PresetImportPreviewResponse struct {
	Valid      bool                      `json:"valid"`
	Errors     []PresetImportIssue       `json:"errors"`
	Items      []PresetImportPreviewItem `json:"items"`
	TotalBytes int                       `json:"total_bytes"`
}

// PresetImportPreviewRequest mirrors PresetImportPreviewRequest.
type PresetImportPreviewRequest struct {
	Package any `json:"package"`
}

// PresetImportApplyItem mirrors PresetImportApplyItem.
type PresetImportApplyItem struct {
	Index          int     `json:"index"`
	Action         string  `json:"action"`
	TargetPresetID *string `json:"target_preset_id"`
}

// PresetImportApplyRequest mirrors PresetImportApplyRequest.
type PresetImportApplyRequest struct {
	Package any                     `json:"package"`
	Items   []PresetImportApplyItem `json:"items"`
}

// PresetOrderRequest mirrors PresetOrderRequest.
type PresetOrderRequest struct {
	PresetIDs []string `json:"preset_ids"`
}

// DecodePresetCreateRequest strictly decodes PresetCreateRequest.
func DecodePresetCreateRequest(raw []byte, cfg *config.Config) (*PresetCreateRequest, error) {
	obj, err := validate.DecodeJSONObject(raw)
	if err != nil {
		return nil, err
	}
	reg, err := secrets.NewRegistry(cfg, nil)
	if err != nil {
		return nil, err
	}
	errs := &validate.ValidationErrors{}
	validate.CheckAllowedFields(obj, presetCreateFields, nil, errs)

	req := &PresetCreateRequest{}
	req.Name, _ = parseOptString(obj, "name", 160, nil, errs)
	if u, ok := parseOptString(obj, "api_url", 2048, nil, errs); ok && u != nil {
		norm, uerr := validators.NormalizeUpstreamBaseURL(*u)
		if uerr != nil {
			errs.Add(uerr.Error(), "api_url")
		} else {
			req.APIURL = &norm
		}
	}
	if ak, ok := parseOptString(obj, "api_key", 8192, nil, errs); ok {
		req.APIKey = parseSecretField(reg, ak, "API key", false, nil, []string{"api_key"}, errs)
	}
	if ap, ok := parseOptString(obj, "api_path", 0, nil, errs); ok && ap != nil {
		if validate.CheckLiteral(*ap, allowedAPIPaths, []string{"api_path"}, errs) {
			req.APIPath = ap
		}
	}
	req.DefaultModel, _ = parseOptString(obj, "default_model", 200, nil, errs)
	if drf, ok := parseOptString(obj, "default_response_format", 0, nil, errs); ok && drf != nil {
		if validate.CheckLiteral(*drf, allowedResponseFormats, []string{"default_response_format"}, errs) {
			req.DefaultResponseFormat = drf
		}
	}
	req.SupportsMask, _ = parseOptBool(obj, "supports_mask", nil, errs)
	req.PromptGuard, _ = parseOptBool(obj, "prompt_guard", nil, errs)
	if pk, ok := parseOptString(obj, "provider_kind", 0, nil, errs); ok && pk != nil {
		if validate.CheckLiteral(*pk, allowedProviderKinds, []string{"provider_kind"}, errs) {
			req.ProviderKind = pk
		}
	}
	req.ProviderConfig, _ = parseProviderConfigField(obj, nil, errs)
	req.SourcePresetID, _ = parseOptString(obj, "source_preset_id", 128, nil, errs)
	if errs.HasErrors() {
		return nil, errs
	}
	return req, nil
}

// DecodeCredentialProbeRequest decodes an optional CredentialProbeRequest body.
func DecodeCredentialProbeRequest(raw []byte) (*CredentialProbeRequest, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return nil, nil
	}
	obj, err := validate.DecodeJSONObject(trimmed)
	if err != nil {
		return nil, err
	}
	errs := &validate.ValidationErrors{}
	validate.CheckAllowedFields(obj, credentialProbeFields, nil, errs)
	req := &CredentialProbeRequest{}
	if uc, ok := parseOptBool(obj, "use_credentials", nil, errs); ok && uc != nil {
		req.UseCredentials = *uc
	} else if v, exists := obj["use_credentials"]; exists && v == nil {
		errs.Add("Input should be a valid boolean", "use_credentials")
	}
	if errs.HasErrors() {
		return nil, errs
	}
	return req, nil
}

// DecodePresetExportRequest strictly decodes PresetExportRequest.
func DecodePresetExportRequest(raw []byte) (*PresetExportRequest, error) {
	obj, err := validate.DecodeJSONObject(raw)
	if err != nil {
		return nil, err
	}
	errs := &validate.ValidationErrors{}
	validate.CheckAllowedFields(obj, presetExportFields, nil, errs)
	req := &PresetExportRequest{}
	if v, exists := obj["preset_id"]; !exists {
		errs.Add("Field required", "preset_id")
	} else if v == nil {
		errs.Add("Input should be a valid string", "preset_id")
	} else if s, ok := validate.AsString(v, []string{"preset_id"}, errs); ok {
		if validate.CheckStringBounds(s, 1, 128, nil, []string{"preset_id"}, errs) {
			req.PresetID = s
		}
	}
	if errs.HasErrors() {
		return nil, errs
	}
	return req, nil
}

// DecodePresetOrderRequest strictly decodes PresetOrderRequest.
func DecodePresetOrderRequest(raw []byte) (*PresetOrderRequest, error) {
	obj, err := validate.DecodeJSONObject(raw)
	if err != nil {
		return nil, err
	}
	errs := &validate.ValidationErrors{}
	validate.CheckAllowedFields(obj, presetOrderFields, nil, errs)
	req := &PresetOrderRequest{}
	v, exists := obj["preset_ids"]
	if !exists {
		errs.Add("Field required", "preset_ids")
	} else {
		arr, ok := v.([]any)
		if !ok {
			errs.Add("Input should be a valid list", "preset_ids")
		} else if len(arr) < 1 {
			errs.Add("List should have at least 1 item after validation, not 0", "preset_ids")
		} else if len(arr) > MaxImportedPresets {
			errs.Add(fmt.Sprintf("List should have at most %d items after validation, not %d", MaxImportedPresets, len(arr)), "preset_ids")
		} else {
			req.PresetIDs = make([]string, 0, len(arr))
			for idx, item := range arr {
				s, sok := validate.AsString(item, []string{"preset_ids", fmt.Sprintf("%d", idx)}, errs)
				if sok {
					req.PresetIDs = append(req.PresetIDs, s)
				}
			}
		}
	}
	if errs.HasErrors() {
		return nil, errs
	}
	return req, nil
}

// DecodePresetImportPreviewRequest strictly decodes PresetImportPreviewRequest.
func DecodePresetImportPreviewRequest(raw []byte) (*PresetImportPreviewRequest, error) {
	obj, err := validate.DecodeJSONObject(raw)
	if err != nil {
		return nil, err
	}
	errs := &validate.ValidationErrors{}
	validate.CheckAllowedFields(obj, presetImportPreviewFields, nil, errs)
	if errs.HasErrors() {
		return nil, errs
	}
	return &PresetImportPreviewRequest{Package: obj["package"]}, nil
}

// DecodePresetImportApplyRequest strictly decodes PresetImportApplyRequest.
func DecodePresetImportApplyRequest(raw []byte) (*PresetImportApplyRequest, error) {
	obj, err := validate.DecodeJSONObject(raw)
	if err != nil {
		return nil, err
	}
	errs := &validate.ValidationErrors{}
	validate.CheckAllowedFields(obj, presetImportApplyFields, nil, errs)
	req := &PresetImportApplyRequest{
		Package: obj["package"],
		Items:   []PresetImportApplyItem{},
	}
	if v, exists := obj["items"]; exists && v != nil {
		arr, ok := v.([]any)
		if !ok {
			errs.Add("Input should be a valid list", "items")
		} else if len(arr) > MaxImportedPresets {
			errs.Add(fmt.Sprintf("List should have at most %d items after validation, not %d", MaxImportedPresets, len(arr)), "items")
		} else {
			for i, itemRaw := range arr {
				prefix := []string{"items", fmt.Sprintf("%d", i)}
				sub, ok := itemRaw.(map[string]any)
				if !ok {
					errs.Add("Input should be a valid dictionary or instance of PresetImportApplyItem", prefix...)
					continue
				}
				validate.CheckAllowedFields(sub, presetImportApplyItemFields, prefix, errs)
				item := PresetImportApplyItem{Action: "create"}
				if iv, hasIdx := sub["index"]; !hasIdx {
					errs.Add("Field required", append(prefix, "index")...)
				} else if iv == nil {
					errs.Add("Input should be a valid integer", append(prefix, "index")...)
				} else if parsed, ok := validate.AsIntLax(iv, append(prefix, "index"), errs); ok {
					if validate.CheckIntBounds(parsed, 0, MaxImportedPresets-1, true, true, append(prefix, "index"), errs) {
						item.Index = int(parsed)
					}
				}
				if av, ok := parseOptString(sub, "action", 0, prefix, errs); ok && av != nil {
					if validate.CheckLiteral(*av, allowedImportActions, append(prefix, "action"), errs) {
						item.Action = *av
					}
				} else if v, exists := sub["action"]; exists && v == nil {
					validate.CheckLiteral("", allowedImportActions, append(prefix, "action"), errs)
				}
				item.TargetPresetID, _ = parseOptString(sub, "target_preset_id", 128, prefix, errs)
				req.Items = append(req.Items, item)
			}
		}
	}
	if errs.HasErrors() {
		return nil, errs
	}
	return req, nil
}

// ValidatePresetExportPackageObject strictly validates an already-parsed preset package JSON map.
func ValidatePresetExportPackageObject(obj map[string]any) (*PresetExportPackage, *validate.ValidationErrors) {
	errs := &validate.ValidationErrors{}
	validate.CheckAllowedFields(obj, presetExportPackageFields, nil, errs)
	pkg := &PresetExportPackage{
		Format:        PresetExportFormat,
		FormatVersion: PresetExportVersion,
	}
	if v, exists := obj["format"]; exists {
		if s, ok := validate.AsString(v, []string{"format"}, errs); ok {
			if validate.CheckLiteral(s, []string{PresetExportFormat}, []string{"format"}, errs) {
				pkg.Format = s
			}
		}
	}
	if v, exists := obj["format_version"]; exists {
		if i, ok := validate.AsIntLax(v, []string{"format_version"}, errs); ok {
			if i != PresetExportVersion {
				errs.Add("Input should be 1", "format_version")
			} else {
				pkg.FormatVersion = int(i)
			}
		}
	}
	pkg.ExportedAt, _ = parseOptString(obj, "exported_at", 0, nil, errs)

	v, exists := obj["presets"]
	if !exists {
		errs.Add("Field required", "presets")
		return nil, errs
	}
	arr, ok := v.([]any)
	if !ok {
		errs.Add("Input should be a valid list", "presets")
		return nil, errs
	}
	if len(arr) < 1 {
		errs.Add("List should have at least 1 item after validation, not 0", "presets")
		return nil, errs
	}
	if len(arr) > MaxImportedPresets {
		errs.Add(fmt.Sprintf("List should have at most %d items after validation, not %d", MaxImportedPresets, len(arr)), "presets")
		return nil, errs
	}
	for idx, rawItem := range arr {
		prefix := []string{"presets", fmt.Sprintf("%d", idx)}
		itemObj, ok := rawItem.(map[string]any)
		if !ok {
			errs.Add("Input should be a valid dictionary or instance of PresetExportItem", prefix...)
			continue
		}
		validate.CheckAllowedFields(itemObj, presetExportItemFields, prefix, errs)
		item := PresetExportItem{
			APIPath:               apipaths.DefaultAPIPath,
			DefaultResponseFormat: "url",
			SupportsMask:          true,
			ProviderKind:          apipaths.ProviderKindOpenAI,
		}
		if nv, ok := itemObj["name"]; !ok {
			errs.Add("Field required", append(prefix, "name")...)
		} else if nv == nil {
			errs.Add("Input should be a valid string", append(prefix, "name")...)
		} else if s, ok := validate.AsString(nv, append(prefix, "name"), errs); ok {
			if validate.CheckStringBounds(s, 1, 160, nil, append(prefix, "name"), errs) {
				item.Name = s
			}
		}
		if uv, ok := itemObj["api_url"]; !ok {
			errs.Add("Field required", append(prefix, "api_url")...)
		} else if uv == nil {
			errs.Add("Input should be a valid string", append(prefix, "api_url")...)
		} else if s, ok := validate.AsString(uv, append(prefix, "api_url"), errs); ok {
			if validate.CheckStringBounds(s, 0, 2048, nil, append(prefix, "api_url"), errs) {
				norm, uerr := validators.NormalizeUpstreamBaseURL(s)
				if uerr != nil {
					errs.Add(uerr.Error(), append(prefix, "api_url")...)
				} else {
					item.APIURL = norm
				}
			}
		}
		if ap, ok := parseOptString(itemObj, "api_path", 0, prefix, errs); ok && ap != nil {
			if validate.CheckLiteral(*ap, allowedAPIPaths, append(prefix, "api_path"), errs) {
				item.APIPath = *ap
			}
		} else if rawVal, exists := itemObj["api_path"]; exists && rawVal == nil {
			validate.CheckLiteral("", allowedAPIPaths, append(prefix, "api_path"), errs)
		}
		if dm, ok := parseOptString(itemObj, "default_model", 200, prefix, errs); ok && dm != nil {
			item.DefaultModel = *dm
		}
		if drf, ok := parseOptString(itemObj, "default_response_format", 0, prefix, errs); ok && drf != nil {
			if validate.CheckLiteral(*drf, allowedResponseFormats, append(prefix, "default_response_format"), errs) {
				item.DefaultResponseFormat = *drf
			}
		} else if rawVal, exists := itemObj["default_response_format"]; exists && rawVal == nil {
			validate.CheckLiteral("", allowedResponseFormats, append(prefix, "default_response_format"), errs)
		}
		if sm, ok := parseOptBool(itemObj, "supports_mask", prefix, errs); ok && sm != nil {
			item.SupportsMask = *sm
		} else if rawVal, exists := itemObj["supports_mask"]; exists && rawVal == nil {
			errs.Add("Input should be a valid boolean", append(prefix, "supports_mask")...)
		}
		if pg, ok := parseOptBool(itemObj, "prompt_guard", prefix, errs); ok && pg != nil {
			item.PromptGuard = *pg
		} else if rawVal, exists := itemObj["prompt_guard"]; exists && rawVal == nil {
			errs.Add("Input should be a valid boolean", append(prefix, "prompt_guard")...)
		}
		if pk, ok := parseOptString(itemObj, "provider_kind", 0, prefix, errs); ok && pk != nil {
			if validate.CheckLiteral(*pk, allowedProviderKinds, append(prefix, "provider_kind"), errs) {
				item.ProviderKind = *pk
			}
		} else if rawVal, exists := itemObj["provider_kind"]; exists && rawVal == nil {
			validate.CheckLiteral("", allowedProviderKinds, append(prefix, "provider_kind"), errs)
		}
		item.ProviderConfig, _ = parseProviderConfigField(itemObj, prefix, errs)
		pkg.Presets = append(pkg.Presets, item)
	}

	if errs.HasErrors() {
		return nil, errs
	}
	return pkg, nil
}
