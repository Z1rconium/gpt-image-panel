package routers

import (
	"net/http"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/api/middleware"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	settingsschema "github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/settings"
	settingssvc "github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/settings"
)

// SettingsHandler serves the 15 /api/settings* routes.
type SettingsHandler struct {
	cfgStore *config.Store
	svc      *settingssvc.Service
}

// NewSettingsHandler constructs a SettingsHandler.
func NewSettingsHandler(cfgStore *config.Store, svc *settingssvc.Service) *SettingsHandler {
	return &SettingsHandler{cfgStore: cfgStore, svc: svc}
}

// GetSettings handles GET /api/settings.
func (h *SettingsHandler) GetSettings(w http.ResponseWriter, r *http.Request) {
	resp, err := h.svc.GetSettings(r.Context())
	if err != nil {
		writeServiceError(w, r, h.cfgStore, err)
		return
	}
	middleware.WriteJSON(w, http.StatusOK, resp)
}

// UpdateSettings handles POST /api/settings.
func (h *SettingsHandler) UpdateSettings(w http.ResponseWriter, r *http.Request) {
	raw, err := readRequestBody(r)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusBadRequest, "", "Failed to read request body", nil)
		return
	}
	req, err := settingsschema.DecodeSettingsRequest(raw, h.cfgStore.Load())
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusUnprocessableEntity, "validation_error", err.Error(), nil)
		return
	}
	resp, err := h.svc.UpdateSettings(r.Context(), req)
	if err != nil {
		writeServiceError(w, r, h.cfgStore, err)
		return
	}
	middleware.WriteJSON(w, http.StatusOK, resp)
}

// GetOverallConfig handles GET /api/settings/overall-config.
func (h *SettingsHandler) GetOverallConfig(w http.ResponseWriter, r *http.Request) {
	resp, err := h.svc.GetOverallConfig(r.Context())
	if err != nil {
		writeServiceError(w, r, h.cfgStore, err)
		return
	}
	middleware.WriteJSON(w, http.StatusOK, resp)
}

// UpdateOverallConfig handles PUT /api/settings/overall-config.
func (h *SettingsHandler) UpdateOverallConfig(w http.ResponseWriter, r *http.Request) {
	raw, err := readRequestBody(r)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusBadRequest, "", "Failed to read request body", nil)
		return
	}
	req, err := settingsschema.DecodeOverallConfigUpdateRequest(raw)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusUnprocessableEntity, "validation_error", err.Error(), nil)
		return
	}
	resp, err := h.svc.UpdateOverallConfig(r.Context(), req)
	if err != nil {
		writeServiceError(w, r, h.cfgStore, err)
		return
	}
	middleware.WriteJSON(w, http.StatusOK, resp)
}

// CreatePreset handles POST /api/settings/presets.
func (h *SettingsHandler) CreatePreset(w http.ResponseWriter, r *http.Request) {
	raw, err := readRequestBody(r)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusBadRequest, "", "Failed to read request body", nil)
		return
	}
	req, err := settingsschema.DecodePresetCreateRequest(raw, h.cfgStore.Load())
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusUnprocessableEntity, "validation_error", err.Error(), nil)
		return
	}
	resp, err := h.svc.CreatePreset(r.Context(), req)
	if err != nil {
		writeServiceError(w, r, h.cfgStore, err)
		return
	}
	middleware.WriteJSON(w, http.StatusOK, resp)
}

// ExportPreset handles POST /api/settings/presets/export.
func (h *SettingsHandler) ExportPreset(w http.ResponseWriter, r *http.Request) {
	raw, err := readRequestBody(r)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusBadRequest, "", "Failed to read request body", nil)
		return
	}
	req, err := settingsschema.DecodePresetExportRequest(raw)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusUnprocessableEntity, "validation_error", err.Error(), nil)
		return
	}
	resp, err := h.svc.ExportPreset(r.Context(), req.PresetID)
	if err != nil {
		writeServiceError(w, r, h.cfgStore, err)
		return
	}
	middleware.WriteJSON(w, http.StatusOK, resp)
}

// PreviewImportPresets handles POST /api/settings/presets/import/preview.
func (h *SettingsHandler) PreviewImportPresets(w http.ResponseWriter, r *http.Request) {
	raw, err := readRequestBody(r)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusBadRequest, "", "Failed to read request body", nil)
		return
	}
	req, err := settingsschema.DecodePresetImportPreviewRequest(raw)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusUnprocessableEntity, "validation_error", err.Error(), nil)
		return
	}
	resp, err := h.svc.PreviewImportPresets(r.Context(), req.Package)
	if err != nil {
		writeServiceError(w, r, h.cfgStore, err)
		return
	}
	middleware.WriteJSON(w, http.StatusOK, resp)
}

// ImportPresets handles POST /api/settings/presets/import.
func (h *SettingsHandler) ImportPresets(w http.ResponseWriter, r *http.Request) {
	raw, err := readRequestBody(r)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusBadRequest, "", "Failed to read request body", nil)
		return
	}
	req, err := settingsschema.DecodePresetImportApplyRequest(raw)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusUnprocessableEntity, "validation_error", err.Error(), nil)
		return
	}
	resp, err := h.svc.ApplyImportPresets(r.Context(), req)
	if err != nil {
		writeServiceError(w, r, h.cfgStore, err)
		return
	}
	middleware.WriteJSON(w, http.StatusOK, resp)
}

// ReorderPresets handles PUT /api/settings/presets/order.
func (h *SettingsHandler) ReorderPresets(w http.ResponseWriter, r *http.Request) {
	raw, err := readRequestBody(r)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusBadRequest, "", "Failed to read request body", nil)
		return
	}
	req, err := settingsschema.DecodePresetOrderRequest(raw)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusUnprocessableEntity, "validation_error", err.Error(), nil)
		return
	}
	resp, err := h.svc.ReorderPresets(r.Context(), req.PresetIDs)
	if err != nil {
		writeServiceError(w, r, h.cfgStore, err)
		return
	}
	middleware.WriteJSON(w, http.StatusOK, resp)
}

// DeletePreset handles DELETE /api/settings/presets/{preset_id}.
func (h *SettingsHandler) DeletePreset(w http.ResponseWriter, r *http.Request) {
	presetID := r.PathValue("preset_id")
	resp, err := h.svc.DeletePreset(r.Context(), presetID)
	if err != nil {
		writeServiceError(w, r, h.cfgStore, err)
		return
	}
	middleware.WriteJSON(w, http.StatusOK, resp)
}

// ActivatePreset handles POST /api/settings/presets/{preset_id}/activate.
func (h *SettingsHandler) ActivatePreset(w http.ResponseWriter, r *http.Request) {
	presetID := r.PathValue("preset_id")
	resp, err := h.svc.ActivatePreset(r.Context(), presetID)
	if err != nil {
		writeServiceError(w, r, h.cfgStore, err)
		return
	}
	middleware.WriteJSON(w, http.StatusOK, resp)
}

// CheckPresetHealth handles POST /api/settings/presets/{preset_id}/health.
func (h *SettingsHandler) CheckPresetHealth(w http.ResponseWriter, r *http.Request) {
	presetID := r.PathValue("preset_id")
	raw, err := readRequestBody(r)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusBadRequest, "", "Failed to read request body", nil)
		return
	}
	req, err := settingsschema.DecodeCredentialProbeRequest(raw)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusUnprocessableEntity, "validation_error", err.Error(), nil)
		return
	}
	resp, err := h.svc.CheckPresetHealth(r.Context(), presetID, req)
	if err != nil {
		writeServiceError(w, r, h.cfgStore, err)
		return
	}
	middleware.WriteJSON(w, http.StatusOK, resp)
}

// CheckR2Health handles POST /api/settings/r2/health.
func (h *SettingsHandler) CheckR2Health(w http.ResponseWriter, r *http.Request) {
	raw, err := readRequestBody(r)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusBadRequest, "", "Failed to read request body", nil)
		return
	}
	req, err := settingsschema.DecodeR2BackupSettingsRequest(raw, h.cfgStore.Load())
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusUnprocessableEntity, "validation_error", err.Error(), nil)
		return
	}
	resp, err := h.svc.CheckR2Health(r.Context(), req)
	if err != nil {
		writeServiceError(w, r, h.cfgStore, err)
		return
	}
	middleware.WriteJSON(w, http.StatusOK, resp)
}

// GetProviderMappingPrompt handles GET /api/settings/provider-mapping/prompt.
func (h *SettingsHandler) GetProviderMappingPrompt(w http.ResponseWriter, r *http.Request) {
	middleware.WriteJSON(w, http.StatusOK, h.svc.GetProviderMappingPrompt())
}

// ValidateProviderMapping handles POST /api/settings/provider-mapping/validate.
func (h *SettingsHandler) ValidateProviderMapping(w http.ResponseWriter, r *http.Request) {
	raw, err := readRequestBody(r)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusBadRequest, "", "Failed to read request body", nil)
		return
	}
	req, err := settingsschema.DecodeProviderMappingValidateRequest(raw)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusUnprocessableEntity, "validation_error", err.Error(), nil)
		return
	}
	middleware.WriteJSON(w, http.StatusOK, h.svc.ValidateProviderMapping(req))
}
