package routers

import (
	"net/http"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/api/middleware"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/common"
	snippetsschema "github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/snippets"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/validate"
	snippetsstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/snippets"
)

// SnippetsHandler serves /api/prompt-snippets CRUD & search endpoints.
type SnippetsHandler struct {
	cfgStore *config.Store
	snippets *snippetsstore.Store
}

// NewSnippetsHandler constructs a SnippetsHandler.
func NewSnippetsHandler(cfgStore *config.Store, snippets *snippetsstore.Store) *SnippetsHandler {
	return &SnippetsHandler{cfgStore: cfgStore, snippets: snippets}
}

// List handles GET /api/prompt-snippets.
func (h *SnippetsHandler) List(w http.ResponseWriter, r *http.Request) {
	errs := &validate.ValidationErrors{}
	query := validate.ParseQueryOptionalString(r.URL.Query(), "query", 4000, errs)
	if errs.HasErrors() {
		writeRouteError(w, r, h.cfgStore, http.StatusUnprocessableEntity, "validation_error", errs.Detail(), nil)
		return
	}
	if query != nil && *query != "" {
		writeRouteError(
			w, r, h.cfgStore, http.StatusUnprocessableEntity, "",
			"Prompt snippet search must use POST /api/prompt-snippets/search", nil,
		)
		return
	}
	list, err := h.snippets.List(r.Context(), "")
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusInternalServerError, "internal_error", "Internal Server Error", nil)
		return
	}
	middleware.WriteJSON(w, http.StatusOK, snippetsschema.PromptSnippetListResponse{Snippets: list})
}

// Search handles POST /api/prompt-snippets/search.
func (h *SnippetsHandler) Search(w http.ResponseWriter, r *http.Request) {
	raw, err := readRequestBody(r)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusBadRequest, "", "Failed to read request body", nil)
		return
	}
	req, vErrs := snippetsschema.DecodePromptSnippetSearchRequest(raw)
	if vErrs != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusUnprocessableEntity, "validation_error", vErrs.Detail(), nil)
		return
	}
	list, err := h.snippets.List(r.Context(), req.Query)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusInternalServerError, "internal_error", "Internal Server Error", nil)
		return
	}
	middleware.WriteJSON(w, http.StatusOK, snippetsschema.PromptSnippetListResponse{Snippets: list})
}

// Create handles POST /api/prompt-snippets.
func (h *SnippetsHandler) Create(w http.ResponseWriter, r *http.Request) {
	raw, err := readRequestBody(r)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusBadRequest, "", "Failed to read request body", nil)
		return
	}
	req, vErrs := snippetsschema.DecodePromptSnippetCreateRequest(raw)
	if vErrs != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusUnprocessableEntity, "validation_error", vErrs.Detail(), nil)
		return
	}
	created, err := h.snippets.Create(r.Context(), req.Title, req.Prompt, req.Favorite)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusInternalServerError, "internal_error", "Internal Server Error", nil)
		return
	}
	middleware.WriteJSON(w, http.StatusOK, created)
}

// Update handles PATCH /api/prompt-snippets/{snippet_id}.
func (h *SnippetsHandler) Update(w http.ResponseWriter, r *http.Request) {
	raw, err := readRequestBody(r)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusBadRequest, "", "Failed to read request body", nil)
		return
	}
	req, vErrs := snippetsschema.DecodePromptSnippetUpdateRequest(raw)
	if vErrs != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusUnprocessableEntity, "validation_error", vErrs.Detail(), nil)
		return
	}
	snippetID := r.PathValue("snippet_id")
	updated, err := h.snippets.Update(r.Context(), snippetID, req.Title, req.Prompt, req.Favorite)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusInternalServerError, "internal_error", "Internal Server Error", nil)
		return
	}
	if updated == nil {
		writeRouteError(w, r, h.cfgStore, http.StatusNotFound, "", "Prompt snippet not found", nil)
		return
	}
	middleware.WriteJSON(w, http.StatusOK, updated)
}

// Delete handles DELETE /api/prompt-snippets/{snippet_id}.
func (h *SnippetsHandler) Delete(w http.ResponseWriter, r *http.Request) {
	snippetID := r.PathValue("snippet_id")
	deleted, err := h.snippets.Delete(r.Context(), snippetID)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusInternalServerError, "internal_error", "Internal Server Error", nil)
		return
	}
	if !deleted {
		writeRouteError(w, r, h.cfgStore, http.StatusNotFound, "", "Prompt snippet not found", nil)
		return
	}
	middleware.WriteJSON(w, http.StatusOK, common.MessageResponse{
		Status:  "ok",
		Message: "Deleted prompt snippet",
	})
}
