package routers

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/api/middleware"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	agentschema "github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/agent"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/common"
	agentsvc "github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/agent"
)

// AgentHandler serves all 10 HTTP routes under /api/agent/*.
type AgentHandler struct {
	cfgStore *config.Store
	svc      *agentsvc.Service
}

// NewAgentHandler constructs an AgentHandler.
func NewAgentHandler(cfgStore *config.Store, svc *agentsvc.Service) *AgentHandler {
	return &AgentHandler{cfgStore: cfgStore, svc: svc}
}

// ListConversations handles GET /api/agent/conversations.
func (h *AgentHandler) ListConversations(w http.ResponseWriter, r *http.Request) {
	res, err := h.svc.ListConversations(r.Context())
	if err != nil {
		writeServiceError(w, r, h.cfgStore, err)
		return
	}
	middleware.WriteJSON(w, http.StatusOK, res)
}

// CreateConversation handles POST /api/agent/conversations (201).
func (h *AgentHandler) CreateConversation(w http.ResponseWriter, r *http.Request) {
	raw, err := readRequestBody(r)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusBadRequest, "", "Failed to read request body", nil)
		return
	}
	req, vErrs := agentschema.DecodeAgentConversationCreateRequest(raw)
	if vErrs != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusUnprocessableEntity, "validation_error", vErrs.Detail(), nil)
		return
	}
	res, svcErr := h.svc.CreateConversation(r.Context(), req)
	if svcErr != nil {
		writeServiceError(w, r, h.cfgStore, svcErr)
		return
	}
	middleware.WriteJSON(w, http.StatusCreated, res)
}

// GetConversation handles GET /api/agent/conversations/{conversation_id}.
func (h *AgentHandler) GetConversation(w http.ResponseWriter, r *http.Request) {
	convID := r.PathValue("conversation_id")
	q := r.URL.Query()

	var beforeSeq *int
	if raw := strings.TrimSpace(q.Get("before_seq")); raw != "" {
		v, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || v < 1 || v > agentsvc.MaxStreamCursor {
			writeRouteError(w, r, h.cfgStore, http.StatusUnprocessableEntity, "validation_error", "before_seq must be >= 1", nil)
			return
		}
		iv := int(v)
		beforeSeq = &iv
	}

	limit := agentsvc.DefaultDetailLimit
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		v, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || v < 1 || v > int64(agentsvc.MaxDetailLimit) {
			writeRouteError(w, r, h.cfgStore, http.StatusUnprocessableEntity, "validation_error", "limit must be between 1 and 400", nil)
			return
		}
		limit = int(v)
	}

	res, err := h.svc.GetConversationDetail(r.Context(), convID, beforeSeq, limit)
	if err != nil {
		writeServiceError(w, r, h.cfgStore, err)
		return
	}
	middleware.WriteJSON(w, http.StatusOK, res)
}

// RenameConversation handles PATCH /api/agent/conversations/{conversation_id}.
func (h *AgentHandler) RenameConversation(w http.ResponseWriter, r *http.Request) {
	convID := r.PathValue("conversation_id")
	raw, err := readRequestBody(r)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusBadRequest, "", "Failed to read request body", nil)
		return
	}
	req, vErrs := agentschema.DecodeAgentConversationRenameRequest(raw)
	if vErrs != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusUnprocessableEntity, "validation_error", vErrs.Detail(), nil)
		return
	}
	res, svcErr := h.svc.RenameConversation(r.Context(), convID, req)
	if svcErr != nil {
		writeServiceError(w, r, h.cfgStore, svcErr)
		return
	}
	middleware.WriteJSON(w, http.StatusOK, res)
}

// SelectBranch handles PATCH /api/agent/conversations/{conversation_id}/branch.
func (h *AgentHandler) SelectBranch(w http.ResponseWriter, r *http.Request) {
	convID := r.PathValue("conversation_id")
	raw, err := readRequestBody(r)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusBadRequest, "", "Failed to read request body", nil)
		return
	}
	req, vErrs := agentschema.DecodeAgentBranchSelectRequest(raw)
	if vErrs != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusUnprocessableEntity, "validation_error", vErrs.Detail(), nil)
		return
	}
	res, svcErr := h.svc.SelectBranch(r.Context(), convID, req)
	if svcErr != nil {
		writeServiceError(w, r, h.cfgStore, svcErr)
		return
	}
	middleware.WriteJSON(w, http.StatusOK, res)
}

// DeleteConversation handles DELETE /api/agent/conversations/{conversation_id}.
func (h *AgentHandler) DeleteConversation(w http.ResponseWriter, r *http.Request) {
	convID := r.PathValue("conversation_id")
	if err := h.svc.DeleteConversation(r.Context(), convID); err != nil {
		writeServiceError(w, r, h.cfgStore, err)
		return
	}
	middleware.WriteJSON(w, http.StatusOK, common.MessageResponse{
		Status:  "success",
		Message: "Agent conversation deleted",
	})
}

// StartTurn handles POST /api/agent/conversations/{conversation_id}/turns (202 created, 200 replayed).
func (h *AgentHandler) StartTurn(w http.ResponseWriter, r *http.Request) {
	convID := r.PathValue("conversation_id")
	raw, err := readRequestBody(r)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusBadRequest, "", "Failed to read request body", nil)
		return
	}
	req, vErrs := agentschema.DecodeAgentTurnRequest(raw, h.cfgStore.Load())
	if vErrs != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusUnprocessableEntity, "validation_error", vErrs.Detail(), nil)
		return
	}
	res, svcErr := h.svc.StartTurn(r.Context(), convID, req)
	if svcErr != nil {
		writeServiceError(w, r, h.cfgStore, svcErr)
		return
	}
	status := http.StatusAccepted
	if res.Replayed {
		status = http.StatusOK
	}
	middleware.WriteJSON(w, status, res)
}

// GetTurnStatus handles GET /api/agent/turns/{turn_id}.
func (h *AgentHandler) GetTurnStatus(w http.ResponseWriter, r *http.Request) {
	turnID := r.PathValue("turn_id")
	res, err := h.svc.GetTurnStatus(r.Context(), turnID)
	if err != nil {
		writeServiceError(w, r, h.cfgStore, err)
		return
	}
	middleware.WriteJSON(w, http.StatusOK, res)
}

// CancelTurn handles POST /api/agent/turns/{turn_id}/cancel (202).
func (h *AgentHandler) CancelTurn(w http.ResponseWriter, r *http.Request) {
	turnID := r.PathValue("turn_id")
	res, err := h.svc.CancelTurn(r.Context(), turnID)
	if err != nil {
		writeServiceError(w, r, h.cfgStore, err)
		return
	}
	middleware.WriteJSON(w, http.StatusAccepted, res)
}

func isASCIIDigits(s string) bool {
	if s == "" || len(s) > 19 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// StreamTurnEvents handles GET /api/agent/turns/{turn_id}/events (SSE).
func (h *AgentHandler) StreamTurnEvents(w http.ResponseWriter, r *http.Request) {
	turnID := r.PathValue("turn_id")
	var cursor int64
	if raw := r.URL.Query().Get("after"); raw != "" {
		v, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || v < 0 {
			writeRouteError(w, r, h.cfgStore, http.StatusUnprocessableEntity, "validation_error", "after must be >= 0", nil)
			return
		}
		cursor = v
	}
	if lastID := r.Header.Get("Last-Event-ID"); isASCIIDigits(lastID) {
		if val, err := strconv.ParseInt(lastID, 10, 64); err == nil && val >= 0 {
			if val > cursor {
				cursor = val
			}
		}
	}

	clientIP := middleware.ClientIPFromContext(r.Context())
	if err := h.svc.StreamTurnEvents(r.Context(), turnID, cursor, clientIP, w); err != nil {
		writeServiceError(w, r, h.cfgStore, err)
	}
}
