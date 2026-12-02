// Package assistant provides the HTTP transport client for AI Assistant structured JSON and vision probes.
package assistant

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/apipaths"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/redaction"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/utils"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/validators"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/httpx"
)

var (
	codeFenceStartRe = regexp.MustCompile("(?s)^```(?:json)?\\s*")
	codeFenceEndRe   = regexp.MustCompile("(?s)\\s*```$")
)

// Error represents a non-timeout upstream or response-shape failure from the AI Assistant endpoint.
type Error struct {
	Status  int
	Message string
	Err     error
}

func (e *Error) Error() string {
	if e == nil {
		return ""
	}
	return e.Message
}

func (e *Error) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// TimeoutError represents an upstream timeout from the AI Assistant endpoint.
type TimeoutError struct {
	Message string
	Err     error
}

func (e *TimeoutError) Error() string {
	if e == nil {
		return ""
	}
	return e.Message
}

func (e *TimeoutError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// ImageInput describes an image data URL and optional prompt label sent to vision-capable models.
type ImageInput struct {
	DataURL string
	Label   string
}

// RequestParams configures one RequestAssistantJSON call.
type RequestParams struct {
	APIURL         string
	APIKey         string
	APIPath        string
	Model          string
	SystemPrompt   string
	UserPrompt     string
	Schema         map[string]any
	Images         []ImageInput
	TimeoutSeconds int
	MaxTokens      int
	Temperature    float64
}

// ProbeResult captures the normalized outcome of an Assistant connectivity probe.
type ProbeResult struct {
	Status     string
	Message    string
	Model      string
	DurationMs int
	StatusCode int
}

// Client executes AI Assistant structured JSON requests and endpoint probes.
type Client struct {
	cfgStore *config.Store
	pool     *httpx.ClientPool
}

// NewClient constructs an assistant Client.
func NewClient(cfgStore *config.Store, pool *httpx.ClientPool) *Client {
	if pool == nil && cfgStore != nil {
		pool = httpx.NewClientPool(cfgStore.Load())
	}
	return &Client{
		cfgStore: cfgStore,
		pool:     pool,
	}
}

// NormalizeAPIPath normalizes the assistant API path to /v1/chat/completions or /v1/responses.
func NormalizeAPIPath(raw string) string {
	return apipaths.NormalizeAssistantAPIPath(raw, apipaths.ChatCompletionsAPIPath)
}

// ValidateEndpoint normalizes and SSRF-validates the configured assistant endpoint.
func ValidateEndpoint(ctx context.Context, apiURL, apiPath string) (string, error) {
	trimmed := strings.TrimSpace(apiURL)
	if trimmed == "" {
		return "", errors.New("AI Assistant endpoint URL is not configured")
	}
	normBase, err := validators.NormalizeUpstreamBaseURL(trimmed)
	if err != nil {
		return "", err
	}
	normPath := NormalizeAPIPath(apiPath)
	endpoint := apipaths.BuildUpstreamURL(normBase, normPath)
	if _, err := httpx.PrepareOutgoingURL(endpoint, func(u string) error {
		return validators.ValidateUpstreamURL(ctx, u, false, nil)
	}); err != nil {
		return "", err
	}
	return endpoint, nil
}

func buildSystemInstruction(sysPrompt string, schema map[string]any) string {
	base := strings.TrimSpace(sysPrompt)
	if len(schema) == 0 {
		return base
	}
	schemaBytes, err := utils.MarshalNoEscapeHTML(schema)
	if err != nil {
		return base
	}
	instr := "Respond with a single valid JSON object matching this schema (no markdown fences or extra commentary):\n" + string(schemaBytes)
	if base == "" {
		return instr
	}
	return base + "\n\n" + instr
}

func buildPayload(params RequestParams, apiPath string) map[string]any {
	sysInstr := buildSystemInstruction(params.SystemPrompt, params.Schema)
	maxTokens := params.MaxTokens
	if maxTokens <= 0 {
		maxTokens = 900
	}

	if apiPath == apipaths.ResponsesAPIPath {
		contentParts := make([]map[string]any, 0, 1+len(params.Images)*2)
		if strings.TrimSpace(params.UserPrompt) != "" {
			contentParts = append(contentParts, map[string]any{
				"type": "input_text",
				"text": params.UserPrompt,
			})
		}
		for _, img := range params.Images {
			if strings.TrimSpace(img.Label) != "" {
				contentParts = append(contentParts, map[string]any{
					"type": "input_text",
					"text": img.Label,
				})
			}
			contentParts = append(contentParts, map[string]any{
				"type":      "input_image",
				"image_url": img.DataURL,
			})
		}
		payload := map[string]any{
			"model":             params.Model,
			"input":             []map[string]any{{"role": "user", "content": contentParts}},
			"max_output_tokens": maxTokens,
			"temperature":       params.Temperature,
			"stream":            false,
		}
		if sysInstr != "" {
			payload["instructions"] = sysInstr
		}
		return payload
	}

	var userContent any = params.UserPrompt
	if len(params.Images) > 0 {
		parts := make([]map[string]any, 0, 1+len(params.Images)*2)
		if strings.TrimSpace(params.UserPrompt) != "" {
			parts = append(parts, map[string]any{
				"type": "text",
				"text": params.UserPrompt,
			})
		}
		for _, img := range params.Images {
			if strings.TrimSpace(img.Label) != "" {
				parts = append(parts, map[string]any{
					"type": "text",
					"text": img.Label,
				})
			}
			parts = append(parts, map[string]any{
				"type":      "image_url",
				"image_url": map[string]any{"url": img.DataURL},
			})
		}
		userContent = parts
	}

	messages := make([]map[string]any, 0, 2)
	if sysInstr != "" {
		messages = append(messages, map[string]any{"role": "system", "content": sysInstr})
	}
	messages = append(messages, map[string]any{"role": "user", "content": userContent})
	return map[string]any{
		"model":       params.Model,
		"messages":    messages,
		"max_tokens":  maxTokens,
		"temperature": params.Temperature,
		"stream":      false,
	}
}

func extractAssistantText(decoded map[string]any) string {
	if outText, ok := decoded["output_text"].(string); ok && strings.TrimSpace(outText) != "" {
		return outText
	}
	if outArr, ok := decoded["output"].([]any); ok {
		var parts []string
		for _, item := range outArr {
			itemMap, ok := item.(map[string]any)
			if !ok {
				continue
			}
			contentList, ok := itemMap["content"].([]any)
			if !ok {
				continue
			}
			for _, part := range contentList {
				pm, ok := part.(map[string]any)
				if !ok {
					continue
				}
				if txt, ok := pm["text"].(string); ok && txt != "" {
					parts = append(parts, txt)
				}
			}
		}
		if len(parts) > 0 {
			return strings.Join(parts, "\n")
		}
	}
	if choices, ok := decoded["choices"].([]any); ok && len(choices) > 0 {
		first, _ := choices[0].(map[string]any)
		msgObj, _ := first["message"].(map[string]any)
		switch c := msgObj["content"].(type) {
		case string:
			return c
		case []any:
			var parts []string
			for _, part := range c {
				pm, ok := part.(map[string]any)
				if !ok {
					continue
				}
				if txt, ok := pm["text"].(string); ok && txt != "" {
					parts = append(parts, txt)
				}
			}
			return strings.Join(parts, "\n")
		}
	}
	return ""
}

func stripMarkdownFences(raw string) string {
	cleaned := strings.TrimSpace(raw)
	cleaned = codeFenceStartRe.ReplaceAllString(cleaned, "")
	cleaned = codeFenceEndRe.ReplaceAllString(cleaned, "")
	return strings.TrimSpace(cleaned)
}

func isTruncatedResponse(decoded map[string]any) bool {
	if status, _ := decoded["status"].(string); status == "incomplete" {
		return true
	}
	if choices, ok := decoded["choices"].([]any); ok && len(choices) > 0 {
		first, _ := choices[0].(map[string]any)
		if fr, _ := first["finish_reason"].(string); fr == "length" {
			return true
		}
	}
	return false
}

func upstreamErrorMessage(raw []byte, statusCode int, secret string) string {
	var decoded map[string]any
	if json.Unmarshal(raw, &decoded) == nil {
		if errObj, ok := decoded["error"].(map[string]any); ok {
			if msg, ok := errObj["message"].(string); ok && strings.TrimSpace(msg) != "" {
				return fmt.Sprintf("AI Assistant upstream returned HTTP %d: %s", statusCode, redaction.RedactSensitiveText(strings.TrimSpace(msg), secret))
			}
		}
		if msg, ok := decoded["message"].(string); ok && strings.TrimSpace(msg) != "" {
			return fmt.Sprintf("AI Assistant upstream returned HTTP %d: %s", statusCode, redaction.RedactSensitiveText(strings.TrimSpace(msg), secret))
		}
	}
	return fmt.Sprintf("AI Assistant upstream returned HTTP %d", statusCode)
}

// RequestAssistantJSON posts a single non-streaming JSON-object request to the configured Assistant endpoint.
func (c *Client) RequestAssistantJSON(ctx context.Context, params RequestParams) (map[string]any, string, int, error) {
	cfg := (*config.Config)(nil)
	if c.cfgStore != nil {
		cfg = c.cfgStore.Load()
	}
	timeoutSec := params.TimeoutSeconds
	if timeoutSec <= 0 {
		timeoutSec = 60
		if cfg != nil && cfg.PromptOptimizerTimeoutSeconds > 0 {
			timeoutSec = cfg.PromptOptimizerTimeoutSeconds
		}
	}
	maxRespBytes := int64(4 * 1024 * 1024)
	if cfg != nil && cfg.AIAssistantMaxResponseMB > 0 {
		maxRespBytes = int64(cfg.AIAssistantMaxResponseMB) * 1024 * 1024
	}

	normPath := NormalizeAPIPath(params.APIPath)
	endpointURL, err := ValidateEndpoint(ctx, params.APIURL, normPath)
	if err != nil {
		return nil, "", 0, err
	}
	targetURL, err := httpx.PrepareOutgoingURL(endpointURL, func(u string) error {
		return validators.ValidateUpstreamURL(ctx, u, false, nil)
	})
	if err != nil {
		return nil, "", 0, err
	}

	payload := buildPayload(params, normPath)
	bodyBytes, err := utils.MarshalNoEscapeHTML(payload)
	if err != nil {
		return nil, "", 0, err
	}

	if c.pool == nil {
		return nil, "", 0, errors.New("assistant HTTP client pool is not configured")
	}
	httpClient, err := c.pool.Get(httpx.TimeoutUpstream, "", true)
	if err != nil {
		return nil, "", 0, err
	}

	reqCtx, cancel := context.WithTimeout(ctx, time.Duration(timeoutSec)*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, targetURL, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, "", 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	if params.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+params.APIKey)
	}

	started := time.Now()
	resp, err := httpClient.Do(req)
	if err != nil {
		if reqCtx.Err() == context.DeadlineExceeded || os.IsTimeout(err) {
			return nil, "", 0, &TimeoutError{Message: "AI Assistant request timed out", Err: err}
		}
		return nil, "", 0, &Error{
			Status:  http.StatusBadGateway,
			Message: "AI Assistant connection error: " + redaction.RedactSensitiveText(err.Error(), params.APIKey),
			Err:     err,
		}
	}
	defer resp.Body.Close()
	durationMs := int(time.Since(started).Milliseconds())

	rawResp, rerr := io.ReadAll(io.LimitReader(resp.Body, maxRespBytes+1))
	if rerr != nil {
		if reqCtx.Err() == context.DeadlineExceeded || os.IsTimeout(rerr) {
			return nil, "", 0, &TimeoutError{Message: "AI Assistant request timed out", Err: rerr}
		}
		return nil, "", 0, &Error{
			Status:  http.StatusBadGateway,
			Message: "AI Assistant connection error: " + redaction.RedactSensitiveText(rerr.Error(), params.APIKey),
			Err:     rerr,
		}
	}
	if int64(len(rawResp)) > maxRespBytes {
		return nil, "", 0, &Error{
			Status:  http.StatusBadGateway,
			Message: fmt.Sprintf("AI Assistant response exceeded %d bytes", maxRespBytes),
		}
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, "", 0, &Error{
			Status:  resp.StatusCode,
			Message: upstreamErrorMessage(rawResp, resp.StatusCode, params.APIKey),
		}
	}

	var decoded map[string]any
	if err := json.Unmarshal(rawResp, &decoded); err != nil {
		return nil, "", 0, &Error{
			Status:  http.StatusBadGateway,
			Message: "AI Assistant returned non-JSON response",
			Err:     err,
		}
	}

	if isTruncatedResponse(decoded) {
		return nil, "", 0, &Error{
			Status:  http.StatusBadGateway,
			Message: "AI Assistant response was truncated by its token limit; shorten the input or try again",
		}
	}

	text := extractAssistantText(decoded)
	if strings.TrimSpace(text) == "" {
		return nil, "", 0, &Error{
			Status:  http.StatusBadGateway,
			Message: "AI Assistant returned empty response",
		}
	}

	cleaned := stripMarkdownFences(text)
	var result map[string]any
	if err := json.Unmarshal([]byte(cleaned), &result); err != nil || result == nil {
		return nil, "", 0, &Error{
			Status:  http.StatusBadGateway,
			Message: "AI Assistant did not return a valid JSON object",
			Err:     err,
		}
	}

	modelUsed := params.Model
	if m, _ := decoded["model"].(string); strings.TrimSpace(m) != "" {
		modelUsed = strings.TrimSpace(m)
	}
	return result, modelUsed, durationMs, nil
}

// ProbeEndpoint checks connectivity against the AI Assistant endpoint without releasing exceptions.
func (c *Client) ProbeEndpoint(ctx context.Context, apiURL, apiKey, apiPath, model string, timeoutSeconds int) ProbeResult {
	started := time.Now()
	_, modelUsed, durMs, err := c.RequestAssistantJSON(ctx, RequestParams{
		APIURL:         apiURL,
		APIKey:         apiKey,
		APIPath:        apiPath,
		Model:          model,
		SystemPrompt:   "Return valid JSON only.",
		UserPrompt:     `Connectivity test. Return {"ok": true}.`,
		Schema:         map[string]any{"ok": "boolean"},
		TimeoutSeconds: timeoutSeconds,
		MaxTokens:      32,
		Temperature:    0.0,
	})
	if err == nil {
		return ProbeResult{
			Status:     "ok",
			Message:    fmt.Sprintf("AI Assistant responded successfully with model %s", modelUsed),
			Model:      modelUsed,
			DurationMs: durMs,
			StatusCode: http.StatusOK,
		}
	}

	var toErr *TimeoutError
	if errors.As(err, &toErr) {
		dur := timeoutSeconds * 1000
		if dur <= 0 {
			dur = int(time.Since(started).Milliseconds())
		}
		return ProbeResult{
			Status:     "error",
			Message:    toErr.Message,
			Model:      model,
			DurationMs: dur,
			StatusCode: http.StatusGatewayTimeout,
		}
	}

	var upErr *Error
	if errors.As(err, &upErr) {
		code := upErr.Status
		if code == 0 {
			code = http.StatusBadGateway
		}
		return ProbeResult{
			Status:     "error",
			Message:    upErr.Message,
			Model:      model,
			DurationMs: int(time.Since(started).Milliseconds()),
			StatusCode: code,
		}
	}

	return ProbeResult{
		Status:     "error",
		Message:    redaction.RedactSensitiveText(err.Error(), apiKey),
		Model:      model,
		DurationMs: 0,
		StatusCode: http.StatusBadRequest,
	}
}
