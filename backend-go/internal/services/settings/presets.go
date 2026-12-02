package settings

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/apipaths"
	coreerrors "github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/errors"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/secrets"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/utils"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/provider"
	settingsschema "github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/settings"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/validate"
	settingsstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/settings"
)

func newUUIDHex() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// CreatePreset creates and activates a new API preset.
func (s *Service) CreatePreset(ctx context.Context, req *settingsschema.PresetCreateRequest) (settingsschema.SettingsResponse, error) {
	done := s.writeGuard.Begin()
	defer done()

	cfg := s.cfgStore.Load()
	reg, err := secrets.NewRegistry(cfg, nil)
	if err != nil {
		return settingsschema.SettingsResponse{}, err
	}
	st, err := s.store.LoadSettings(ctx)
	if err != nil {
		return settingsschema.SettingsResponse{}, err
	}

	source, ok := st.FindPreset(req.SourcePresetID)
	if !ok {
		source, _ = st.FindPreset(nil)
	}
	nextNum := len(st.Presets) + 1
	name := fmt.Sprintf("Preset %d", nextNum)
	if req.Name != nil && strings.TrimSpace(*req.Name) != "" {
		name = strings.TrimSpace(*req.Name)
	}

	apiURL := strings.TrimRight(source.APIURL, "/")
	if req.APIURL != nil {
		apiURL = strings.TrimRight(*req.APIURL, "/")
	}
	apiKey := source.APIKey
	if req.APIKey != nil {
		apiKey = strings.TrimSpace(*req.APIKey)
	} else if source.APIKey != "" && !secrets.SameOrigin(source.APIURL, apiURL) {
		apiKey = ""
	}
	rawPath := source.APIPath
	if req.APIPath != nil {
		rawPath = *req.APIPath
	}
	apiPath := apipaths.NormalizeAPIPath(rawPath, cfg)

	defModel := source.DefaultModel
	if req.DefaultModel != nil {
		defModel = *req.DefaultModel
	}
	defRF := source.DefaultResponseFormat
	if req.DefaultResponseFormat != nil {
		defRF = *req.DefaultResponseFormat
	}
	suppMask := source.SupportsMask
	if req.SupportsMask != nil {
		suppMask = *req.SupportsMask
	}
	pGuard := source.PromptGuard
	if req.PromptGuard != nil {
		pGuard = *req.PromptGuard
	}

	preset := settingsstore.PresetRecord{
		ID:                    newUUIDHex(),
		Name:                  name,
		APIURL:                apiURL,
		APIKey:                apiKey,
		APIPath:               apiPath,
		DefaultModel:          apipaths.NormalizeDefaultModel(defModel, apiPath, cfg),
		DefaultResponseFormat: apipaths.NormalizeDefaultResponseFormat(&defRF),
		SupportsMask:          suppMask,
		PromptGuard:           pGuard,
		ProviderKind:          source.ProviderKind,
		ProviderConfig:        source.ProviderConfig,
	}
	if err := validatePresetSecretBinding(reg, preset); err != nil {
		return settingsschema.SettingsResponse{}, err
	}
	if err := applyPresetProvider(&preset, req.ProviderKind, req.ProviderConfig); err != nil {
		return settingsschema.SettingsResponse{}, err
	}

	st.Presets = append(st.Presets, preset)
	st.ActivePresetID = preset.ID
	if err := s.store.ReplaceSettings(ctx, st, s.now()); err != nil {
		return settingsschema.SettingsResponse{}, err
	}
	return s.GetSettings(ctx)
}

// ActivatePreset switches the active API preset.
func (s *Service) ActivatePreset(ctx context.Context, presetID string) (settingsschema.SettingsResponse, error) {
	done := s.writeGuard.Begin()
	defer done()

	st, err := s.store.LoadSettings(ctx)
	if err != nil {
		return settingsschema.SettingsResponse{}, err
	}
	found := false
	for _, p := range st.Presets {
		if p.ID == presetID {
			found = true
			break
		}
	}
	if !found {
		return settingsschema.SettingsResponse{}, &coreerrors.DomainError{Status: http.StatusNotFound, Detail: "Preset not found"}
	}
	st.ActivePresetID = presetID
	if err := s.store.ReplaceSettings(ctx, st, s.now()); err != nil {
		return settingsschema.SettingsResponse{}, err
	}
	return s.GetSettings(ctx)
}

// DeletePreset deletes presetID while ensuring at least one preset remains.
func (s *Service) DeletePreset(ctx context.Context, presetID string) (settingsschema.SettingsResponse, error) {
	done := s.writeGuard.Begin()
	defer done()

	st, err := s.store.LoadSettings(ctx)
	if err != nil {
		return settingsschema.SettingsResponse{}, err
	}
	if len(st.Presets) <= 1 {
		return settingsschema.SettingsResponse{}, &coreerrors.DomainError{Status: http.StatusBadRequest, Detail: "At least one preset is required"}
	}
	delIdx := -1
	for i, p := range st.Presets {
		if p.ID == presetID {
			delIdx = i
			break
		}
	}
	if delIdx < 0 {
		return settingsschema.SettingsResponse{}, &coreerrors.DomainError{Status: http.StatusNotFound, Detail: "Preset not found"}
	}

	st.Presets = append(st.Presets[:delIdx], st.Presets[delIdx+1:]...)
	stillActive := false
	for _, p := range st.Presets {
		if p.ID == st.ActivePresetID {
			stillActive = true
			break
		}
	}
	if !stillActive {
		fallbackIdx := min(delIdx, len(st.Presets)-1)
		st.ActivePresetID = st.Presets[fallbackIdx].ID
	}
	if err := s.store.ReplaceSettings(ctx, st, s.now()); err != nil {
		return settingsschema.SettingsResponse{}, err
	}
	return s.GetSettings(ctx)
}

// ReorderPresets reorders api_presets matching the exact permutation in presetIDs.
func (s *Service) ReorderPresets(ctx context.Context, presetIDs []string) (settingsschema.SettingsResponse, error) {
	done := s.writeGuard.Begin()
	defer done()

	st, err := s.store.LoadSettings(ctx)
	if err != nil {
		return settingsschema.SettingsResponse{}, err
	}
	if len(presetIDs) != len(st.Presets) {
		return settingsschema.SettingsResponse{}, &coreerrors.DomainError{
			Status: http.StatusUnprocessableEntity,
			Detail: "preset_ids must list every existing preset exactly once",
		}
	}
	curSorted := make([]string, len(st.Presets))
	byID := make(map[string]settingsstore.PresetRecord, len(st.Presets))
	for i, p := range st.Presets {
		curSorted[i] = p.ID
		byID[p.ID] = p
	}
	reqSorted := append([]string(nil), presetIDs...)
	sort.Strings(curSorted)
	sort.Strings(reqSorted)
	for i := range curSorted {
		if curSorted[i] != reqSorted[i] {
			return settingsschema.SettingsResponse{}, &coreerrors.DomainError{
				Status: http.StatusUnprocessableEntity,
				Detail: "preset_ids must list every existing preset exactly once",
			}
		}
	}

	ordered := make([]settingsstore.PresetRecord, 0, len(presetIDs))
	for _, id := range presetIDs {
		ordered = append(ordered, byID[id])
	}
	st.Presets = ordered
	if err := s.store.ReplaceSettings(ctx, st, s.now()); err != nil {
		return settingsschema.SettingsResponse{}, err
	}
	return s.GetSettings(ctx)
}

// ExportPreset builds a secret-free PresetExportPackage for presetID.
func (s *Service) ExportPreset(ctx context.Context, presetID string) (settingsschema.PresetExportPackage, error) {
	st, err := s.store.LoadSettings(ctx)
	if err != nil {
		return settingsschema.PresetExportPackage{}, err
	}
	cfg := s.cfgStore.Load()
	var target *settingsstore.PresetRecord
	for i := range st.Presets {
		if st.Presets[i].ID == presetID {
			target = &st.Presets[i]
			break
		}
	}
	if target == nil {
		return settingsschema.PresetExportPackage{}, &coreerrors.DomainError{Status: http.StatusNotFound, Detail: "Preset not found"}
	}

	name := strings.TrimSpace(target.Name)
	if name == "" {
		name = "Untitled preset"
	}
	defRF := target.DefaultResponseFormat
	exportedAt := utils.UTCNow(s.now())
	return settingsschema.PresetExportPackage{
		Format:        settingsschema.PresetExportFormat,
		FormatVersion: settingsschema.PresetExportVersion,
		ExportedAt:    &exportedAt,
		Presets: []settingsschema.PresetExportItem{
			{
				Name:                  name,
				APIURL:                strings.TrimRight(target.APIURL, "/"),
				APIPath:               apipaths.NormalizeAPIPath(target.APIPath, cfg),
				DefaultModel:          target.DefaultModel,
				DefaultResponseFormat: apipaths.NormalizeDefaultResponseFormat(&defRF),
				SupportsMask:          target.SupportsMask,
				PromptGuard:           target.PromptGuard,
				ProviderKind:          apipaths.NormalizeProviderKind(target.ProviderKind),
				ProviderConfig:        storedProviderConfigMap(*target),
			},
		},
	}, nil
}

func validatePresetImportPackage(rawPkg any) (*settingsschema.PresetExportPackage, []settingsschema.PresetImportIssue, int) {
	if str, ok := rawPkg.(string); ok {
		var parsed any
		if err := json.Unmarshal([]byte(str), &parsed); err != nil {
			return nil, []settingsschema.PresetImportIssue{{
				Path:    "package",
				Message: fmt.Sprintf("not valid JSON: %v", err),
			}}, len(str)
		}
		rawPkg = parsed
	}
	obj, ok := rawPkg.(map[string]any)
	if !ok || obj == nil {
		return nil, []settingsschema.PresetImportIssue{{
			Path:    "package",
			Message: "expected a JSON object",
		}}, 0
	}
	encoded, _ := utils.MarshalNoEscapeHTML(obj)
	size := len(encoded)
	if size > settingsschema.MaxPresetImportBytes {
		return nil, []settingsschema.PresetImportIssue{{
			Path:    "package",
			Message: fmt.Sprintf("package is too large (%d bytes; max %d)", size, settingsschema.MaxPresetImportBytes),
		}}, size
	}

	// Re-decode with UseNumber so integer validation matches Pydantic exact semantics.
	decObj, err := validate.DecodeJSONObject(encoded)
	if err != nil {
		return nil, []settingsschema.PresetImportIssue{{
			Path:    "package",
			Message: fmt.Sprintf("not valid JSON: %v", err),
		}}, size
	}
	parsed, errs := settingsschema.ValidatePresetExportPackageObject(decObj)
	if errs != nil && errs.HasErrors() {
		limit := min(24, len(errs.Issues))
		issues := make([]settingsschema.PresetImportIssue, 0, limit)
		for _, iss := range errs.Issues[:limit] {
			p := strings.Join(iss.Loc, ".")
			if p == "" {
				p = "package"
			}
			issues = append(issues, settingsschema.PresetImportIssue{Path: p, Message: iss.Msg})
		}
		return nil, issues, size
	}

	var issues []settingsschema.PresetImportIssue
	for idx, item := range parsed.Presets {
		if item.ProviderKind == apipaths.ProviderKindAsyncJSON && len(item.ProviderConfig) == 0 {
			issues = append(issues, settingsschema.PresetImportIssue{
				Path:    fmt.Sprintf("presets.%d.provider_config", idx),
				Message: "provider_config is required when provider_kind is async_json",
			})
		}
	}
	if len(issues) > 0 {
		return nil, issues, size
	}
	return parsed, nil, size
}

// PreviewImportPresets validates an import package and classifies duplicates/warnings (always HTTP 200).
func (s *Service) PreviewImportPresets(ctx context.Context, rawPkg any) (settingsschema.PresetImportPreviewResponse, error) {
	st, err := s.store.LoadSettings(ctx)
	if err != nil {
		return settingsschema.PresetImportPreviewResponse{}, err
	}
	parsed, issues, size := validatePresetImportPackage(rawPkg)
	if parsed == nil {
		return settingsschema.PresetImportPreviewResponse{
			Valid:      false,
			Errors:     issues,
			Items:      []settingsschema.PresetImportPreviewItem{},
			TotalBytes: size,
		}, nil
	}

	items := make([]settingsschema.PresetImportPreviewItem, 0, len(parsed.Presets))
	for idx, item := range parsed.Presets {
		var dup *settingsstore.PresetRecord
		for i := range st.Presets {
			if strings.EqualFold(strings.TrimSpace(st.Presets[i].Name), strings.TrimSpace(item.Name)) {
				dup = &st.Presets[i]
				break
			}
		}
		willReuse := dup != nil && secrets.SameOrigin(dup.APIURL, item.APIURL)
		warnings := []string{}
		if !willReuse {
			warnings = append(warnings, "The API key is not included; enter it after importing.")
		}
		if item.ProviderKind == apipaths.ProviderKindAsyncJSON {
			warnings = append(warnings, "Async providers support generation only.")
		}
		var dupID, dupName *string
		if dup != nil {
			idCopy := dup.ID
			nameCopy := dup.Name
			dupID = &idCopy
			dupName = &nameCopy
		}
		items = append(items, settingsschema.PresetImportPreviewItem{
			Index:               idx,
			Name:                item.Name,
			APIURL:              item.APIURL,
			ProviderKind:        item.ProviderKind,
			DuplicatePresetID:   dupID,
			DuplicatePresetName: dupName,
			WillReuseAPIKey:     willReuse,
			Warnings:            warnings,
		})
	}
	return settingsschema.PresetImportPreviewResponse{
		Valid:      true,
		Errors:     []settingsschema.PresetImportIssue{},
		Items:      items,
		TotalBytes: size,
	}, nil
}

// ApplyImportPresets atomically validates and applies a PresetExportPackage import.
func (s *Service) ApplyImportPresets(ctx context.Context, req *settingsschema.PresetImportApplyRequest) (settingsschema.SettingsResponse, error) {
	done := s.writeGuard.Begin()
	defer done()

	cfg := s.cfgStore.Load()
	st, err := s.store.LoadSettings(ctx)
	if err != nil {
		return settingsschema.SettingsResponse{}, err
	}
	parsed, issues, _ := validatePresetImportPackage(req.Package)
	if parsed == nil {
		limit := min(3, len(issues))
		parts := make([]string, 0, limit)
		for _, iss := range issues[:limit] {
			parts = append(parts, iss.Path+": "+iss.Message)
		}
		detail := strings.Join(parts, "; ")
		if detail == "" {
			detail = "Invalid preset import package"
		}
		return settingsschema.SettingsResponse{}, &coreerrors.DomainError{Status: http.StatusUnprocessableEntity, Detail: detail}
	}

	byID := make(map[string]bool, len(st.Presets))
	for _, p := range st.Presets {
		byID[p.ID] = true
	}

	actions := make(map[int]settingsschema.PresetImportApplyItem, len(req.Items))
	for _, entry := range req.Items {
		if _, dup := actions[entry.Index]; dup {
			return settingsschema.SettingsResponse{}, &coreerrors.DomainError{
				Status: http.StatusUnprocessableEntity,
				Detail: fmt.Sprintf("Duplicate import instruction for preset #%d", entry.Index+1),
			}
		}
		if entry.Index < 0 || entry.Index >= len(parsed.Presets) {
			return settingsschema.SettingsResponse{}, &coreerrors.DomainError{
				Status: http.StatusUnprocessableEntity,
				Detail: "Import instruction refers to an unknown preset",
			}
		}
		actions[entry.Index] = entry
	}

	updateTargets := make(map[string]bool)
	for _, entry := range actions {
		if entry.Action != "update" {
			continue
		}
		targetID := ""
		if entry.TargetPresetID != nil {
			targetID = *entry.TargetPresetID
		}
		if !byID[targetID] {
			return settingsschema.SettingsResponse{}, &coreerrors.DomainError{
				Status: http.StatusUnprocessableEntity,
				Detail: "Import update target was not found",
			}
		}
		if updateTargets[targetID] {
			return settingsschema.SettingsResponse{}, &coreerrors.DomainError{
				Status: http.StatusUnprocessableEntity,
				Detail: "Two import items cannot update the same preset",
			}
		}
		updateTargets[targetID] = true
	}

	newPresets := append([]settingsstore.PresetRecord(nil), st.Presets...)
	for idx, item := range parsed.Presets {
		action := "create"
		var targetID string
		if entry, ok := actions[idx]; ok {
			action = entry.Action
			if entry.TargetPresetID != nil {
				targetID = *entry.TargetPresetID
			}
		}
		switch action {
		case "skip":
			continue
		case "update":
			for pos := range newPresets {
				if newPresets[pos].ID == targetID {
					sameOrigin := secrets.SameOrigin(newPresets[pos].APIURL, item.APIURL)
					defRF := item.DefaultResponseFormat
					newPresets[pos].Name = item.Name
					newPresets[pos].APIURL = strings.TrimRight(item.APIURL, "/")
					newPresets[pos].APIPath = apipaths.NormalizeAPIPath(item.APIPath, cfg)
					newPresets[pos].DefaultModel = item.DefaultModel
					newPresets[pos].DefaultResponseFormat = apipaths.NormalizeDefaultResponseFormat(&defRF)
					newPresets[pos].SupportsMask = item.SupportsMask
					newPresets[pos].PromptGuard = item.PromptGuard
					newPresets[pos].ProviderKind = apipaths.NormalizeProviderKind(item.ProviderKind)
					newPresets[pos].ProviderConfig = item.ProviderConfig
					if newPresets[pos].ProviderKind == apipaths.ProviderKindAsyncJSON {
						newPresets[pos].SupportsMask = provider.ProviderCapabilitiesFromRaw(newPresets[pos].ProviderConfig).Mask
					}
					if !sameOrigin {
						newPresets[pos].APIKey = ""
					}
					break
				}
			}
		default: // "create"
			defRF := item.DefaultResponseFormat
			rec := settingsstore.PresetRecord{
				ID:                    newUUIDHex(),
				Name:                  item.Name,
				APIURL:                strings.TrimRight(item.APIURL, "/"),
				APIKey:                "",
				APIPath:               apipaths.NormalizeAPIPath(item.APIPath, cfg),
				DefaultModel:          item.DefaultModel,
				DefaultResponseFormat: apipaths.NormalizeDefaultResponseFormat(&defRF),
				SupportsMask:          item.SupportsMask,
				PromptGuard:           item.PromptGuard,
				ProviderKind:          apipaths.NormalizeProviderKind(item.ProviderKind),
				ProviderConfig:        item.ProviderConfig,
			}
			if rec.ProviderKind == apipaths.ProviderKindAsyncJSON {
				rec.SupportsMask = provider.ProviderCapabilitiesFromRaw(rec.ProviderConfig).Mask
			}
			newPresets = append(newPresets, rec)
		}
	}

	st.Presets = newPresets
	if err := s.store.ReplaceSettings(ctx, st, s.now()); err != nil {
		return settingsschema.SettingsResponse{}, err
	}
	return s.GetSettings(ctx)
}
