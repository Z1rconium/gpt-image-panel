package snippets

import (
	"strings"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/validate"
)

const maxPromptChars = 32000

// PromptSnippet mirrors backend/app/schemas/snippets.py:PromptSnippet.
type PromptSnippet struct {
	ID        string `json:"id"`
	Title     string `json:"title"`
	Prompt    string `json:"prompt"`
	Favorite  bool   `json:"favorite"`
	CreatedAt string `json:"created_at"`
	UpdatedAt string `json:"updated_at"`
}

// PromptSnippetListResponse mirrors PromptSnippetListResponse.
type PromptSnippetListResponse struct {
	Snippets []PromptSnippet `json:"snippets"`
}

// PromptSnippetCreateRequest mirrors PromptSnippetCreateRequest.
type PromptSnippetCreateRequest struct {
	Title    string
	Prompt   string
	Favorite bool
}

// PromptSnippetUpdateRequest mirrors PromptSnippetUpdateRequest.
type PromptSnippetUpdateRequest struct {
	Title    *string
	Prompt   *string
	Favorite *bool
}

// PromptSnippetSearchRequest mirrors PromptSnippetSearchRequest.
type PromptSnippetSearchRequest struct {
	Query string
}

// DecodePromptSnippetCreateRequest validates POST /api/prompt-snippets payloads.
func DecodePromptSnippetCreateRequest(raw []byte) (PromptSnippetCreateRequest, *validate.ValidationErrors) {
	errs := &validate.ValidationErrors{}
	obj, err := validate.DecodeJSONObject(raw)
	if err != nil {
		errs.Add("Input should be a valid dictionary or object to extract fields from")
		return PromptSnippetCreateRequest{}, errs
	}

	var req PromptSnippetCreateRequest
	if v, ok := obj["title"]; !ok {
		errs.Add("Field required", "title")
	} else if s, ok := validate.AsString(v, []string{"title"}, errs); ok {
		if validate.CheckStringBounds(s, 1, 160, nil, []string{"title"}, errs) {
			trimmed := strings.TrimSpace(s)
			if trimmed == "" {
				errs.Add("value must not be empty", "title")
			} else {
				req.Title = trimmed
			}
		}
	}

	if v, ok := obj["prompt"]; !ok {
		errs.Add("Field required", "prompt")
	} else if s, ok := validate.AsString(v, []string{"prompt"}, errs); ok {
		if validate.CheckStringBounds(s, 1, maxPromptChars, nil, []string{"prompt"}, errs) {
			trimmed := strings.TrimSpace(s)
			if trimmed == "" {
				errs.Add("value must not be empty", "prompt")
			} else {
				req.Prompt = trimmed
			}
		}
	}

	if v, ok := obj["favorite"]; ok && v != nil {
		if b, ok := validate.AsBoolLax(v, []string{"favorite"}, errs); ok {
			req.Favorite = b
		}
	}

	validate.CheckAllowedFields(obj, map[string]struct{}{
		"title":    {},
		"prompt":   {},
		"favorite": {},
	}, nil, errs)
	if errs.HasErrors() {
		return PromptSnippetCreateRequest{}, errs
	}
	return req, nil
}

// DecodePromptSnippetUpdateRequest validates PATCH /api/prompt-snippets/{snippet_id} payloads.
func DecodePromptSnippetUpdateRequest(raw []byte) (PromptSnippetUpdateRequest, *validate.ValidationErrors) {
	errs := &validate.ValidationErrors{}
	obj, err := validate.DecodeJSONObject(raw)
	if err != nil {
		errs.Add("Input should be a valid dictionary or object to extract fields from")
		return PromptSnippetUpdateRequest{}, errs
	}

	var req PromptSnippetUpdateRequest
	if v, ok := obj["title"]; ok && v != nil {
		if s, ok := validate.AsString(v, []string{"title"}, errs); ok {
			if validate.CheckStringBounds(s, 1, 160, nil, []string{"title"}, errs) {
				trimmed := strings.TrimSpace(s)
				if trimmed == "" {
					errs.Add("value must not be empty", "title")
				} else {
					req.Title = &trimmed
				}
			}
		}
	}

	if v, ok := obj["prompt"]; ok && v != nil {
		if s, ok := validate.AsString(v, []string{"prompt"}, errs); ok {
			if validate.CheckStringBounds(s, 1, maxPromptChars, nil, []string{"prompt"}, errs) {
				trimmed := strings.TrimSpace(s)
				if trimmed == "" {
					errs.Add("value must not be empty", "prompt")
				} else {
					req.Prompt = &trimmed
				}
			}
		}
	}

	if v, ok := obj["favorite"]; ok && v != nil {
		if b, ok := validate.AsBoolLax(v, []string{"favorite"}, errs); ok {
			req.Favorite = &b
		}
	}

	validate.CheckAllowedFields(obj, map[string]struct{}{
		"title":    {},
		"prompt":   {},
		"favorite": {},
	}, nil, errs)
	if errs.HasErrors() {
		return PromptSnippetUpdateRequest{}, errs
	}
	return req, nil
}

// DecodePromptSnippetSearchRequest validates POST /api/prompt-snippets/search payloads.
func DecodePromptSnippetSearchRequest(raw []byte) (PromptSnippetSearchRequest, *validate.ValidationErrors) {
	errs := &validate.ValidationErrors{}
	obj, err := validate.DecodeJSONObject(raw)
	if err != nil {
		errs.Add("Input should be a valid dictionary or object to extract fields from")
		return PromptSnippetSearchRequest{}, errs
	}

	var req PromptSnippetSearchRequest
	if v, ok := obj["query"]; ok && v != nil {
		if s, ok := validate.AsString(v, []string{"query"}, errs); ok {
			if validate.CheckStringBounds(s, 0, 4000, nil, []string{"query"}, errs) {
				req.Query = s
			}
		}
	}

	validate.CheckAllowedFields(obj, map[string]struct{}{
		"query": {},
	}, nil, errs)
	if errs.HasErrors() {
		return PromptSnippetSearchRequest{}, errs
	}
	return req, nil
}
