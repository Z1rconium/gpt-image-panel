package assistant

import (
	"context"
	"errors"
	"net/http"
	"strings"

	coreerrors "github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/errors"
	assistantclient "github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/assistant"
)

const (
	MaxDescriptionChars = 2000
	MaxWarningItems     = 10
	MaxWarningChars     = 500
	MaxListItems        = 8
	MaxListItemChars    = 300
	MaxTitleChars       = 120
	MaxAngleChars       = 200
)

func clampText(v any, maxChars int) string {
	s, ok := v.(string)
	if !ok {
		return ""
	}
	s = strings.TrimSpace(s)
	if maxChars > 0 {
		r := []rune(s)
		if len(r) > maxChars {
			s = string(r[:maxChars])
		}
	}
	return s
}

func normalizeWarnings(v any) []string {
	arr, ok := v.([]any)
	if !ok || len(arr) == 0 {
		return []string{}
	}
	out := make([]string, 0, min(len(arr), MaxWarningItems))
	for _, item := range arr {
		if len(out) >= MaxWarningItems {
			break
		}
		if s := clampText(item, MaxWarningChars); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func normalizeStringList(v any, maxItems, maxChars int) []string {
	arr, ok := v.([]any)
	if !ok || len(arr) == 0 {
		return []string{}
	}
	out := make([]string, 0, min(len(arr), maxItems))
	for _, item := range arr {
		if len(out) >= maxItems {
			break
		}
		if s := clampText(item, maxChars); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func (s *Service) requestJSON(ctx context.Context, rt AssistantRuntime, params assistantclient.RequestParams) (map[string]any, string, int, error) {
	params.APIURL = rt.APIURL
	params.APIKey = rt.APIKey
	params.APIPath = rt.APIPath
	params.Model = rt.Model
	params.TimeoutSeconds = rt.TimeoutSeconds

	var (
		res       map[string]any
		modelUsed string
		durMs     int
	)
	err := s.slots.WithSlot(ctx, rt.TimeoutSeconds, func(slotCtx context.Context) error {
		var rerr error
		res, modelUsed, durMs, rerr = s.client.RequestAssistantJSON(slotCtx, params)
		return rerr
	})
	if err != nil {
		var domErr *coreerrors.DomainError
		if errors.As(err, &domErr) {
			return nil, "", 0, domErr
		}
		var toErr *assistantclient.TimeoutError
		if errors.As(err, &toErr) {
			return nil, "", 0, &coreerrors.DomainError{
				Status: http.StatusGatewayTimeout,
				Detail: toErr.Message,
				Err:    err,
			}
		}
		var upErr *assistantclient.Error
		if errors.As(err, &upErr) {
			return nil, "", 0, &coreerrors.DomainError{
				Status: http.StatusBadGateway,
				Detail: upErr.Message,
				Err:    err,
			}
		}
		return nil, "", 0, err
	}
	return res, modelUsed, durMs, nil
}
