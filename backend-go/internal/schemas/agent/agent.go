// Package agent provides strict request decoders and response DTOs for the Agent API.
package agent

import (
	"regexp"
	"strconv"
	"strings"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/generation"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/validate"
)

const AgentTextCeilingChars = 200_000
const AgentAttachmentCeiling = 64

// AgentTurnModelMaxChars bounds the per-turn model override, matching the saved model field.
const AgentTurnModelMaxChars = 200

var (
	clientTurnIDRe       = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
	allowedActions       = []string{"continue", "edit", "regenerate"}
	allowedOutputFormats = []string{"png", "jpeg", "webp"}
)

// isAgentModelControlRune reports whether r must not appear in a model override.
func isAgentModelControlRune(r rune) bool {
	return r < 0x20 || r == 0x7f
}

// AgentConversationCreateRequest mirrors AgentConversationCreateRequest.
type AgentConversationCreateRequest struct {
	Title string `json:"title"`
}

// AgentConversationRenameRequest mirrors AgentConversationRenameRequest.
type AgentConversationRenameRequest struct {
	Title string `json:"title"`
}

// AgentAttachment represents either a gallery attachment (kind="gallery") or an asset pack (kind="asset").
type AgentAttachment struct {
	Kind         string `json:"kind"`
	ImageID      string `json:"image_id,omitempty"`
	CollectionID string `json:"collection_id,omitempty"`
}

// AgentImageParams mirrors AgentImageParams.
type AgentImageParams struct {
	Size         string `json:"size"`
	Quality      string `json:"quality"`
	OutputFormat string `json:"output_format"`
}

// AgentTurnRequest mirrors AgentTurnRequest.
type AgentTurnRequest struct {
	ClientTurnID string `json:"client_turn_id"`
	Text         string `json:"text"`
	// Model optionally pins the upstream model for this turn only. Empty follows settings.
	Model           string            `json:"model,omitempty"`
	Attachments     []AgentAttachment `json:"attachments"`
	ImageParams     AgentImageParams  `json:"image_params"`
	Action          string            `json:"action"`
	SourceTurnID    *string           `json:"source_turn_id"`
	BranchRevision  *int              `json:"branch_revision"`
	AllowImageTools *bool             `json:"allow_image_tools"`
}

// AgentBranchSelectRequest mirrors AgentBranchSelectRequest.
type AgentBranchSelectRequest struct {
	SelectedTurnID   *string `json:"selected_turn_id"`
	ExpectedRevision int     `json:"expected_revision"`
}

// AgentConversationSummary mirrors AgentConversationSummary.
type AgentConversationSummary struct {
	ID             string  `json:"id"`
	Title          string  `json:"title"`
	MessageCount   int     `json:"message_count"`
	TurnCount      int     `json:"turn_count"`
	CreatedAt      string  `json:"created_at"`
	UpdatedAt      string  `json:"updated_at"`
	ActiveTurnID   *string `json:"active_turn_id"`
	SelectedTurnID *string `json:"selected_turn_id"`
	BranchRevision int     `json:"branch_revision"`
}

// AgentBranch mirrors AgentBranch.
type AgentBranch struct {
	ID           string  `json:"id"`
	ParentTurnID *string `json:"parent_turn_id"`
	RoundNo      int     `json:"round_no"`
	PathRoundNo  int     `json:"path_round_no"`
	Preview      string  `json:"preview"`
	Status       string  `json:"status"`
}

// AgentConversationListResponse mirrors AgentConversationListResponse.
type AgentConversationListResponse struct {
	Items []AgentConversationSummary `json:"items"`
}

// AgentImageRef mirrors AgentImageRef.
type AgentImageRef struct {
	RefLabel    string  `json:"ref_label"`
	RoundNo     int     `json:"round_no"`
	ImageIndex  int     `json:"image_index"`
	Role        string  `json:"role"`
	ImageID     *string `json:"image_id"`
	Filename    *string `json:"filename"`
	JobID       *string `json:"job_id"`
	ItemID      *string `json:"item_id"`
	Prompt      string  `json:"prompt"`
	Mode        string  `json:"mode"`
	Status      string  `json:"status"`
	Error       *string `json:"error"`
	Deleted     bool    `json:"deleted"`
	MessageID   string  `json:"message_id"`
	ImageRefID  *string `json:"image_ref_id"`
	TurnID      *string `json:"turn_id"`
	PathRoundNo *int    `json:"path_round_no"`
}

// AgentMessage mirrors AgentMessage.
type AgentMessage struct {
	ID          string           `json:"id"`
	TurnID      string           `json:"turn_id"`
	Seq         int              `json:"seq"`
	RoundNo     int              `json:"round_no"`
	Role        string           `json:"role"`
	Text        string           `json:"text"`
	Blocks      []map[string]any `json:"blocks"`
	Status      string           `json:"status"`
	CreatedAt   string           `json:"created_at"`
	UpdatedAt   string           `json:"updated_at"`
	PathRoundNo *int             `json:"path_round_no"`
}

// AgentActiveTurn mirrors AgentActiveTurn.
type AgentActiveTurn struct {
	ID      string `json:"id"`
	Status  string `json:"status"`
	RoundNo int    `json:"round_no"`
}

// AgentConversationDetail mirrors AgentConversationDetail.
type AgentConversationDetail struct {
	Conversation AgentConversationSummary `json:"conversation"`
	Messages     []AgentMessage           `json:"messages"`
	ImageRefs    []AgentImageRef          `json:"image_refs"`
	ActiveTurn   *AgentActiveTurn         `json:"active_turn"`
	HasMore      bool                     `json:"has_more"`
	Branches     []AgentBranch            `json:"branches"`
}

// AgentTurnAccepted mirrors AgentTurnAccepted.
type AgentTurnAccepted struct {
	TurnID             string `json:"turn_id"`
	ConversationID     string `json:"conversation_id"`
	RoundNo            int    `json:"round_no"`
	Status             string `json:"status"`
	UserMessageID      string `json:"user_message_id"`
	AssistantMessageID string `json:"assistant_message_id"`
	Replayed           bool   `json:"replayed"`
}

// AgentTurnStatus mirrors AgentTurnStatus.
type AgentTurnStatus struct {
	TurnID         string  `json:"turn_id"`
	ConversationID string  `json:"conversation_id"`
	RoundNo        int     `json:"round_no"`
	Status         string  `json:"status"`
	RoundsUsed     int     `json:"rounds_used"`
	ErrorMessage   *string `json:"error_message"`
}

// DecodeAgentConversationCreateRequest strictly validates POST /api/agent/conversations.
func DecodeAgentConversationCreateRequest(raw []byte) (AgentConversationCreateRequest, *validate.ValidationErrors) {
	errs := validate.NewJSONErrors(raw)
	obj, err := validate.DecodeJSONObject(raw)
	if err != nil {
		errs.Add("Input should be a valid dictionary or object to extract fields from")
		return AgentConversationCreateRequest{}, errs
	}
	var req AgentConversationCreateRequest
	if v, ok := obj["title"]; ok && v != nil {
		if s, ok := validate.AsString(v, []string{"title"}, errs); ok {
			if validate.CheckStringBounds(s, 0, 200, nil, []string{"title"}, errs) {
				req.Title = s
			}
		}
	}
	validate.CheckAllowedFields(obj, map[string]struct{}{"title": {}}, nil, errs)
	if errs.HasErrors() {
		return AgentConversationCreateRequest{}, errs
	}
	return req, nil
}

// DecodeAgentConversationRenameRequest strictly validates PATCH /api/agent/conversations/{id}.
func DecodeAgentConversationRenameRequest(raw []byte) (AgentConversationRenameRequest, *validate.ValidationErrors) {
	errs := validate.NewJSONErrors(raw)
	obj, err := validate.DecodeJSONObject(raw)
	if err != nil {
		errs.Add("Input should be a valid dictionary or object to extract fields from")
		return AgentConversationRenameRequest{}, errs
	}
	var req AgentConversationRenameRequest
	v, ok := obj["title"]
	if !ok || v == nil {
		errs.Add("Field required", "title")
	} else if s, ok := validate.AsString(v, []string{"title"}, errs); ok {
		if validate.CheckStringBounds(s, 1, 200, nil, []string{"title"}, errs) {
			if strings.TrimSpace(s) == "" {
				errs.Add("title must not be empty", "title")
			} else {
				req.Title = s
			}
		}
	}
	validate.CheckAllowedFields(obj, map[string]struct{}{"title": {}}, nil, errs)
	if errs.HasErrors() {
		return AgentConversationRenameRequest{}, errs
	}
	return req, nil
}

// DecodeAgentBranchSelectRequest strictly validates PATCH /api/agent/conversations/{id}/branch.
func DecodeAgentBranchSelectRequest(raw []byte) (AgentBranchSelectRequest, *validate.ValidationErrors) {
	errs := validate.NewJSONErrors(raw)
	obj, err := validate.DecodeJSONObject(raw)
	if err != nil {
		errs.Add("Input should be a valid dictionary or object to extract fields from")
		return AgentBranchSelectRequest{}, errs
	}
	var req AgentBranchSelectRequest
	if v, ok := obj["selected_turn_id"]; ok && v != nil {
		if s, ok := validate.AsString(v, []string{"selected_turn_id"}, errs); ok {
			if validate.CheckStringBounds(s, 1, 128, nil, []string{"selected_turn_id"}, errs) {
				req.SelectedTurnID = &s
			}
		}
	}
	ev, hasEV := obj["expected_revision"]
	if !hasEV || ev == nil {
		errs.Add("Field required", "expected_revision")
	} else if n, ok := validate.AsIntLax(ev, []string{"expected_revision"}, errs); ok {
		if validate.CheckIntBounds(n, 0, 0, true, false, []string{"expected_revision"}, errs) {
			req.ExpectedRevision = int(n)
		}
	}
	validate.CheckAllowedFields(obj, map[string]struct{}{"selected_turn_id": {}, "expected_revision": {}}, nil, errs)
	if errs.HasErrors() {
		return AgentBranchSelectRequest{}, errs
	}
	return req, nil
}

func decodeAttachmentItem(elem any, idx int, errs *validate.ValidationErrors) (AgentAttachment, bool) {
	prefix := []string{"attachments", strconv.Itoa(idx)}
	m, ok := elem.(map[string]any)
	if !ok {
		errs.Add("Input should be a valid dictionary or object to extract fields from", prefix...)
		return AgentAttachment{}, false
	}
	kind := "gallery"
	if v, has := m["kind"]; has && v != nil {
		loc := append(append([]string{}, prefix...), "kind")
		if ks, ok := validate.AsString(v, loc, errs); ok {
			kind = ks
		} else {
			return AgentAttachment{}, false
		}
	}
	switch kind {
	case "gallery":
		validate.CheckAllowedFields(m, map[string]struct{}{"kind": {}, "image_id": {}}, prefix, errs)
		v, ok := m["image_id"]
		loc := append(append([]string{}, prefix...), "image_id")
		if !ok || v == nil {
			errs.Add("Field required", loc...)
			return AgentAttachment{}, false
		}
		imgID, ok := validate.AsString(v, loc, errs)
		if !ok || !validate.CheckStringBounds(imgID, 1, 128, nil, loc, errs) {
			return AgentAttachment{}, false
		}
		return AgentAttachment{Kind: "gallery", ImageID: imgID}, true
	case "asset":
		validate.CheckAllowedFields(m, map[string]struct{}{"kind": {}, "collection_id": {}}, prefix, errs)
		v, ok := m["collection_id"]
		loc := append(append([]string{}, prefix...), "collection_id")
		if !ok || v == nil {
			errs.Add("Field required", loc...)
			return AgentAttachment{}, false
		}
		colID, ok := validate.AsString(v, loc, errs)
		if !ok || !validate.CheckStringBounds(colID, 1, 128, nil, loc, errs) {
			return AgentAttachment{}, false
		}
		return AgentAttachment{Kind: "asset", CollectionID: colID}, true
	default:
		loc := append(append([]string{}, prefix...), "kind")
		errs.Add("Input should be 'gallery' or 'asset'", loc...)
		return AgentAttachment{}, false
	}
}

func decodeImageParams(v any, errs *validate.ValidationErrors) AgentImageParams {
	params := AgentImageParams{Size: "auto", Quality: "auto", OutputFormat: "png"}
	m, ok := v.(map[string]any)
	if !ok {
		errs.Add("Input should be a valid dictionary or object to extract fields from", "image_params")
		return params
	}
	validate.CheckAllowedFields(m, map[string]struct{}{"size": {}, "quality": {}, "output_format": {}}, []string{"image_params"}, errs)
	if sv, ok := m["size"]; ok && sv != nil {
		if s, ok := validate.AsString(sv, []string{"image_params", "size"}, errs); ok {
			if validate.CheckStringBounds(s, 0, 40, nil, []string{"image_params", "size"}, errs) {
				norm, err := generation.ValidateImageSize(s, false)
				if err != nil {
					errs.Add(err.Error(), "image_params", "size")
				} else {
					params.Size = norm
				}
			}
		}
	}
	if qv, ok := m["quality"]; ok && qv != nil {
		if s, ok := validate.AsString(qv, []string{"image_params", "quality"}, errs); ok {
			if validate.CheckLiteral(s, generation.AllowedQualities, []string{"image_params", "quality"}, errs) {
				params.Quality = s
			}
		}
	}
	if fv, ok := m["output_format"]; ok && fv != nil {
		if s, ok := validate.AsString(fv, []string{"image_params", "output_format"}, errs); ok {
			if validate.CheckLiteral(s, allowedOutputFormats, []string{"image_params", "output_format"}, errs) {
				params.OutputFormat = s
			}
		}
	}
	return params
}

// DecodeAgentTurnRequest strictly validates POST /api/agent/conversations/{id}/turns.
func DecodeAgentTurnRequest(raw []byte, cfg *config.Config) (AgentTurnRequest, *validate.ValidationErrors) {
	errs := validate.NewJSONErrors(raw)
	obj, err := validate.DecodeJSONObject(raw)
	if err != nil {
		errs.Add("Input should be a valid dictionary or object to extract fields from")
		return AgentTurnRequest{}, errs
	}
	maxTextChars := 8000
	maxAttachments := 8
	if cfg != nil {
		if cfg.AgentMaxUserTextChars > 0 {
			maxTextChars = cfg.AgentMaxUserTextChars
		}
		if cfg.AgentMaxAttachmentsPerMsg > 0 {
			maxAttachments = cfg.AgentMaxAttachmentsPerMsg
		}
	}

	req := AgentTurnRequest{
		Attachments: []AgentAttachment{},
		ImageParams: AgentImageParams{Size: "auto", Quality: "auto", OutputFormat: "png"},
		Action:      "continue",
	}

	if cv, ok := obj["client_turn_id"]; !ok || cv == nil {
		errs.Add("Field required", "client_turn_id")
	} else if s, ok := validate.AsString(cv, []string{"client_turn_id"}, errs); ok {
		if validate.CheckStringBounds(s, 8, 64, clientTurnIDRe, []string{"client_turn_id"}, errs) {
			req.ClientTurnID = s
		}
	}

	if tv, ok := obj["text"]; !ok || tv == nil {
		errs.Add("Field required", "text")
	} else if s, ok := validate.AsString(tv, []string{"text"}, errs); ok {
		if validate.CheckStringBounds(s, 1, AgentTextCeilingChars, nil, []string{"text"}, errs) {
			if strings.TrimSpace(s) == "" {
				errs.Add("text must not be empty", "text")
			} else if len([]rune(s)) > maxTextChars {
				errs.Add("text exceeds "+strconv.Itoa(maxTextChars)+" characters", "text")
			} else {
				req.Text = s
			}
		}
	}

	if av, ok := obj["attachments"]; ok && av != nil {
		arr, ok := av.([]any)
		if !ok {
			errs.Add("Input should be a valid list", "attachments")
		} else if len(arr) > AgentAttachmentCeiling {
			errs.Add("List should have at most "+strconv.Itoa(AgentAttachmentCeiling)+" items after validation, not more", "attachments")
		} else if len(arr) > maxAttachments {
			errs.Add("at most "+strconv.Itoa(maxAttachments)+" attachments are allowed", "attachments")
		} else {
			atts := make([]AgentAttachment, 0, len(arr))
			for idx, elem := range arr {
				if item, ok := decodeAttachmentItem(elem, idx, errs); ok {
					atts = append(atts, item)
				}
			}
			req.Attachments = atts
		}
	}

	if ipv, ok := obj["image_params"]; ok && ipv != nil {
		req.ImageParams = decodeImageParams(ipv, errs)
	}

	if acv, ok := obj["action"]; ok && acv != nil {
		if s, ok := validate.AsString(acv, []string{"action"}, errs); ok {
			if validate.CheckLiteral(s, allowedActions, []string{"action"}, errs) {
				req.Action = s
			}
		}
	}

	if stv, ok := obj["source_turn_id"]; ok && stv != nil {
		if s, ok := validate.AsString(stv, []string{"source_turn_id"}, errs); ok {
			if validate.CheckStringBounds(s, 1, 128, nil, []string{"source_turn_id"}, errs) {
				req.SourceTurnID = &s
			}
		}
	}

	if brv, ok := obj["branch_revision"]; ok && brv != nil {
		if n, ok := validate.AsIntLax(brv, []string{"branch_revision"}, errs); ok {
			if validate.CheckIntBounds(n, 0, 0, true, false, []string{"branch_revision"}, errs) {
				bi := int(n)
				req.BranchRevision = &bi
			}
		}
	}

	if aiv, ok := obj["allow_image_tools"]; ok && aiv != nil {
		if b, ok := validate.AsBoolLax(aiv, []string{"allow_image_tools"}, errs); ok {
			req.AllowImageTools = &b
		}
	}

	if mv, ok := obj["model"]; ok && mv != nil {
		if s, ok := validate.AsString(mv, []string{"model"}, errs); ok {
			trimmed := strings.TrimSpace(s)
			switch {
			case strings.ContainsFunc(trimmed, isAgentModelControlRune):
				errs.Add("model must not contain control characters", "model")
			case len([]rune(trimmed)) > AgentTurnModelMaxChars:
				errs.Add("model exceeds "+strconv.Itoa(AgentTurnModelMaxChars)+" characters", "model")
			default:
				// Blank means "follow settings".
				req.Model = trimmed
			}
		}
	}

	validate.CheckAllowedFields(obj, map[string]struct{}{
		"client_turn_id": {}, "text": {}, "attachments": {}, "image_params": {},
		"action": {}, "source_turn_id": {}, "branch_revision": {}, "allow_image_tools": {},
		"model": {},
	}, nil, errs)

	if !errs.HasErrors() && req.Action != "continue" && (req.SourceTurnID == nil || req.BranchRevision == nil) {
		errs.Add("edit/regenerate require source_turn_id and branch_revision")
	}
	if errs.HasErrors() {
		return AgentTurnRequest{}, errs
	}
	return req, nil
}
