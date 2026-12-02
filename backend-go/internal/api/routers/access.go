package routers

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/api/middleware"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	accessschema "github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/access"
	accesssvc "github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/access"
)

// AccessHandler serves /api/access/status and /api/access.
type AccessHandler struct {
	cfgStore *config.Store
	svc      *accesssvc.Service
}

// NewAccessHandler constructs an AccessHandler.
func NewAccessHandler(cfgStore *config.Store, svc *accesssvc.Service) *AccessHandler {
	return &AccessHandler{cfgStore: cfgStore, svc: svc}
}

// Status handles GET /api/access/status.
func (h *AccessHandler) Status(w http.ResponseWriter, r *http.Request) {
	cfg := h.cfgStore.Load()
	token := ""
	if c, err := r.Cookie(cfg.AccessKeyCookieName); err == nil {
		token = c.Value
	}
	resp := h.svc.Status(r.Context(), token)
	middleware.WriteJSON(w, http.StatusOK, resp)
}

// Unlock handles POST /api/access.
func (h *AccessHandler) Unlock(w http.ResponseWriter, r *http.Request) {
	raw, err := readRequestBody(r)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusBadRequest, "", "Failed to read request body", nil)
		return
	}
	req, vErrs := accessschema.DecodeAccessRequest(raw)
	if vErrs != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusUnprocessableEntity, "validation_error", vErrs.Detail(), nil)
		return
	}

	clientIP := middleware.ClientIPFromContext(r.Context())
	res, err := h.svc.Unlock(r.Context(), req, clientIP)
	if err != nil {
		var ae *accesssvc.AccessError
		if errors.As(err, &ae) {
			var headers http.Header
			if ae.RetryAfter > 0 {
				headers = http.Header{"Retry-After": []string{strconv.Itoa(ae.RetryAfter)}}
			}
			writeRouteError(w, r, h.cfgStore, ae.StatusCode, "", ae.Detail, headers)
			return
		}
		writeRouteError(w, r, h.cfgStore, http.StatusInternalServerError, "internal_error", "Internal Server Error", nil)
		return
	}

	if res.Cookie != nil {
		http.SetCookie(w, res.Cookie)
	}
	middleware.WriteJSON(w, http.StatusOK, res.Response)
}
