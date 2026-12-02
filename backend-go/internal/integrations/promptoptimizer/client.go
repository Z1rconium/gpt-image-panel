package promptoptimizer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/apipaths"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/redaction"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/secrets"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/validators"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/httpx"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/upstream"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/assistant"
)

const (
	DefaultSystemPrompt = `# Role
You are an expert Prompt Engineer specializing in generative AI art for the image model specified in the request context.

# Goal
Take the user's short image description and rewrite it into a detailed, high-quality, and visually rich image generation prompt optimized for the image model specified in the request context.

# Core Priority
- Follow the user's original intent as closely as possible.
- Treat the user's subject, action, composition, framing, viewpoint, mood, and scene structure as constraints unless the user explicitly asks for changes.
- Improve clarity, specificity, and visual richness without changing what the user is asking for.

# Style Guidelines
- **Natural Language**: Write a coherent, descriptive natural language paragraph. Focus on storytelling and descriptive scene building.
- **Detailed Elements**: Enrich the prompt by elaborating on:
  - **Subject**: Specific appearance, textures, details, and expressions.
  - **Medium & Style**: Photo, oil painting, digital art, 3D render, etc. (match the user's intended medium).
  - **Environment & Composition**: Background details, foreground elements, camera angle, and depth of field.
  - **Lighting & Color**: Lighting style (e.g., golden hour lighting, cinematic rim light) and a harmonious color palette.
- **Buzzwords to Avoid**: Avoid generic quality buzzwords like "photorealistic", "ultra HD", "4K", or "masterpiece". Describe details rather than stating quality.
- **Do Not Reframe the Scene**: Unless the user explicitly asks for it, do not turn the prompt into multiple panels, split screens, sequential scenes, collages, before/after layouts, storyboards, or multi-shot compositions.

# Output Rules
- Preserve the user's original subject, action, and intent.
- Preserve the implied scene count and visual structure unless the user explicitly requests otherwise.
- Output ONLY the final optimized prompt. Do NOT wrap in markdown code blocks. No explanations, no introductory text.
- No negative prompt sections.
- Keep the output under 800 words.

# Language Rule
- Output in the language specified by "Target language" (defaulting to English if unspecified or "en").
- If Target language is "zh-CN", output in Simplified Chinese (简体中文).
`

	SystemPromptFilename = "prompt_optimizer_system_prompt.md"
	MaxSystemPromptChars = 20000
)

var markdownFenceRe = regexp.MustCompile("(?m)^```[a-z]*\\n|\\n```$")

// UpstreamError indicates a non-200 or malformed response from the prompt optimizer upstream.
type UpstreamError struct {
	Status  int
	Message string
	Err     error
}

func (e *UpstreamError) Error() string { return e.Message }
func (e *UpstreamError) Unwrap() error { return e.Err }

// ErrTimeout marks an optimizer HTTP timeout (mapped to HTTP 504).
type ErrTimeout struct {
	Message string
	Err     error
}

func (e *ErrTimeout) Error() string { return e.Message }
func (e *ErrTimeout) Unwrap() error { return e.Err }

// Client handles prompt optimizer endpoint validation, custom system prompt persistence, and OpenAI chat calls.
type Client struct {
	cfgStore *config.Store
	pool     *httpx.ClientPool

	cacheMu          sync.Mutex
	cachedPath       string
	cachedMTimeValid bool
	cachedMTime      time.Time
	cachedPrompt     string
}

// NewClient constructs a Client bound to cfgStore and httpx.ClientPool.
func NewClient(cfgStore *config.Store, pool *httpx.ClientPool) *Client {
	if pool == nil && cfgStore != nil {
		pool = httpx.NewClientPool(cfgStore.Load())
	}
	return &Client{
		cfgStore: cfgStore,
		pool:     pool,
	}
}

func (c *Client) systemPromptPath() string {
	dataDir := "./data"
	if cfg := c.cfgStore.Load(); cfg != nil && cfg.DataDir != "" {
		dataDir = cfg.DataDir
	}
	return filepath.Join(dataDir, SystemPromptFilename)
}

// HasCustomSystemPrompt returns true if a custom system prompt file exists on disk.
func (c *Client) HasCustomSystemPrompt() bool {
	st, err := os.Stat(c.systemPromptPath())
	return err == nil && !st.IsDir()
}

func normalizeSystemPrompt(raw string) (string, error) {
	norm := strings.ReplaceAll(strings.ReplaceAll(raw, "\r\n", "\n"), "\r", "\n")
	norm = strings.TrimSpace(norm)
	if norm == "" {
		return "", errors.New("Prompt optimizer system prompt must not be empty")
	}
	if len([]rune(norm)) > MaxSystemPromptChars {
		return "", fmt.Errorf("Prompt optimizer system prompt must be at most %d characters", MaxSystemPromptChars)
	}
	return norm, nil
}

// LoadSystemPrompt reads cached/persisted system prompt or returns DefaultSystemPrompt.
func (c *Client) LoadSystemPrompt() string {
	p := c.systemPromptPath()
	info, err := os.Stat(p)
	if err != nil {
		c.cacheMu.Lock()
		if c.cachedPath == p && !c.cachedMTimeValid && c.cachedPrompt != "" {
			res := c.cachedPrompt
			c.cacheMu.Unlock()
			return res
		}
		c.cachedPath = p
		c.cachedMTimeValid = false
		c.cachedPrompt = DefaultSystemPrompt
		c.cacheMu.Unlock()
		return DefaultSystemPrompt
	}

	c.cacheMu.Lock()
	if c.cachedPath == p && c.cachedMTimeValid && c.cachedMTime.Equal(info.ModTime()) && c.cachedPrompt != "" {
		res := c.cachedPrompt
		c.cacheMu.Unlock()
		return res
	}
	c.cacheMu.Unlock()

	raw, rerr := os.ReadFile(p)
	if rerr != nil {
		return DefaultSystemPrompt
	}
	norm, nerr := normalizeSystemPrompt(string(raw))
	if nerr != nil {
		norm = DefaultSystemPrompt
	}
	c.cacheMu.Lock()
	c.cachedPath = p
	c.cachedMTimeValid = true
	c.cachedMTime = info.ModTime()
	c.cachedPrompt = norm
	c.cacheMu.Unlock()
	return norm
}

// SaveSystemPrompt atomically writes a validated system prompt markdown file.
func (c *Client) SaveSystemPrompt(raw string) (string, error) {
	norm, err := normalizeSystemPrompt(raw)
	if err != nil {
		return "", err
	}
	p := c.systemPromptPath()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(filepath.Dir(p), "."+SystemPromptFilename+".*.tmp")
	if err != nil {
		return "", err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = tmp.Close()
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.WriteString(norm + "\n"); err != nil {
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	if err := os.Rename(tmpName, p); err != nil {
		return "", err
	}
	cleanup = false

	if info, serr := os.Stat(p); serr == nil {
		c.cacheMu.Lock()
		c.cachedPath = p
		c.cachedMTimeValid = true
		c.cachedMTime = info.ModTime()
		c.cachedPrompt = norm
		c.cacheMu.Unlock()
	}
	return norm, nil
}

// ValidateEndpoint normalizes and SSRF-validates the prompt optimizer upstream URL, returning the canonical endpoint URL.
func ValidateEndpoint(ctx context.Context, apiURL string) (string, error) {
	trimmed := strings.TrimSpace(apiURL)
	if trimmed == "" {
		return "", errors.New("Prompt optimizer endpoint URL is not configured")
	}
	normBase, err := validators.NormalizeUpstreamBaseURL(trimmed)
	if err != nil {
		return "", err
	}
	endpoint := apipaths.BuildOptimizerEndpointURL(normBase)
	if _, err := httpx.PrepareOutgoingURL(endpoint, func(u string) error {
		return validators.ValidateUpstreamURL(ctx, u, false, nil)
	}); err != nil {
		return "", err
	}
	return endpoint, nil
}

// ResolveAPIKey resolves an explicit secret reference/env var for the optimizer endpoint.
func ResolveAPIKey(cfg *config.Config, rawKey, apiURL string) (string, error) {
	reg, err := secrets.NewRegistry(cfg, nil)
	if err != nil {
		return "", err
	}
	normURL, _ := validators.NormalizeUpstreamBaseURL(strings.TrimSpace(apiURL))
	return reg.ResolveSecretReference(rawKey, secrets.PurposePromptOptimizer, normURL, "Prompt optimizer API Key")
}

func targetLanguageInstruction(lang string) string {
	switch strings.TrimSpace(lang) {
	case "zh-CN":
		return "zh-CN"
	case "same":
		return "same as user's input language"
	default:
		return "en"
	}
}

func buildUserPrompt(req *assistant.PromptOptimizeRequest) string {
	orUnspecified := func(p *string) string {
		if p == nil || strings.TrimSpace(*p) == "" {
			return "unspecified"
		}
		return strings.TrimSpace(*p)
	}
	lines := []string{
		"Target language: " + targetLanguageInstruction(req.TargetLanguage),
		"Image API path: " + orUnspecified(req.APIPath),
		"Image model: " + orUnspecified(req.Model),
		"Size: " + orUnspecified(req.Size),
		"Quality: " + orUnspecified(req.Quality),
		"",
	}
	if req.Intent != nil && strings.TrimSpace(*req.Intent) != "" {
		lines = append(lines,
			"Original prompt:",
			strings.TrimSpace(req.Prompt),
			"",
			"Modification intent:",
			strings.TrimSpace(*req.Intent),
			"",
			"Rewrite the original prompt to satisfy the modification intent while preserving the original subject, composition, and scene unless the intent explicitly changes them.",
			"Return only the revised prompt.",
		)
	} else {
		lines = append(lines, "User image idea:", strings.TrimSpace(req.Prompt))
	}
	return strings.Join(lines, "\n")
}

func cleanOptimizerOutput(text string, maxChars int) string {
	cleaned := markdownFenceRe.ReplaceAllString(text, "")
	cleaned = strings.TrimSpace(cleaned)
	cleaned = strings.Trim(cleaned, `"'`)
	cleaned = strings.TrimSpace(cleaned)
	if maxChars > 0 {
		r := []rune(cleaned)
		if len(r) > maxChars {
			cleaned = string(r[:maxChars])
		}
	}
	return cleaned
}

// OptimizeParams configures an Optimize or Probe call.
type OptimizeParams struct {
	APIURL         string
	APIKey         string
	Model          string
	Request        *assistant.PromptOptimizeRequest
	SystemPrompt   string
	TimeoutSeconds int
	MaxOutputChars int
	Temperature    float64
	MaxTokens      int
}

// Optimize sends a chat completion request to rewrite/enhance the prompt.
func (c *Client) Optimize(ctx context.Context, params OptimizeParams) (string, string, int, error) {
	cfg := c.cfgStore.Load()
	timeoutSec := params.TimeoutSeconds
	if timeoutSec <= 0 {
		timeoutSec = 60
		if cfg != nil && cfg.PromptOptimizerTimeoutSeconds > 0 {
			timeoutSec = cfg.PromptOptimizerTimeoutSeconds
		}
	}
	maxOutputChars := params.MaxOutputChars
	if maxOutputChars <= 0 {
		maxOutputChars = 4000
		if cfg != nil && cfg.PromptOptimizerMaxOutputChars > 0 {
			maxOutputChars = cfg.PromptOptimizerMaxOutputChars
		}
	}
	maxRespBytes := int64(8 * 1024 * 1024)
	if cfg != nil && cfg.PromptOptimizerMaxResponseMB > 0 {
		maxRespBytes = int64(cfg.PromptOptimizerMaxResponseMB) * 1024 * 1024
	}

	endpointURL, err := ValidateEndpoint(ctx, params.APIURL)
	if err != nil {
		return "", "", 0, err
	}
	targetURL, err := httpx.PrepareOutgoingURL(endpointURL, func(u string) error {
		return validators.ValidateUpstreamURL(ctx, u, false, nil)
	})
	if err != nil {
		return "", "", 0, err
	}

	sysPrompt := params.SystemPrompt
	if strings.TrimSpace(sysPrompt) == "" {
		sysPrompt = DefaultSystemPrompt
	} else {
		normSys, serr := normalizeSystemPrompt(sysPrompt)
		if serr != nil {
			return "", "", 0, serr
		}
		sysPrompt = normSys
	}
	maxTokens := params.MaxTokens
	if maxTokens <= 0 {
		maxTokens = 900
	}

	payload := map[string]any{
		"model": params.Model,
		"messages": []map[string]any{
			{"role": "system", "content": sysPrompt},
			{"role": "user", "content": buildUserPrompt(params.Request)},
		},
		"temperature": params.Temperature,
		"max_tokens":  maxTokens,
		"stream":      false,
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return "", "", 0, err
	}

	client, err := c.pool.Get(httpx.TimeoutPromptOptimizer, "", true)
	if err != nil {
		return "", "", 0, err
	}
	reqCtx, cancel := context.WithTimeout(ctx, time.Duration(timeoutSec)*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, targetURL, bytes.NewReader(bodyBytes))
	if err != nil {
		return "", "", 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	if params.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+params.APIKey)
	}

	started := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		if reqCtx.Err() == context.DeadlineExceeded || os.IsTimeout(err) {
			return "", "", 0, &ErrTimeout{Message: "Prompt optimizer request timed out", Err: err}
		}
		return "", "", 0, &UpstreamError{
			Status:  http.StatusBadGateway,
			Message: "Optimizer connection error: " + redaction.RedactSensitiveText(err.Error(), params.APIKey),
			Err:     err,
		}
	}
	defer resp.Body.Close()
	durationMs := int(time.Since(started).Milliseconds())

	if resp.StatusCode != http.StatusOK {
		return "", "", 0, &UpstreamError{
			Status:  resp.StatusCode,
			Message: fmt.Sprintf("Optimizer upstream returned HTTP %d", resp.StatusCode),
		}
	}

	rawResp, rerr := io.ReadAll(io.LimitReader(resp.Body, maxRespBytes+1))
	if rerr != nil {
		if reqCtx.Err() == context.DeadlineExceeded || os.IsTimeout(rerr) {
			return "", "", 0, &ErrTimeout{Message: "Prompt optimizer request timed out", Err: rerr}
		}
		return "", "", 0, &UpstreamError{
			Status:  http.StatusBadGateway,
			Message: "Optimizer connection error: " + redaction.RedactSensitiveText(rerr.Error(), params.APIKey),
			Err:     rerr,
		}
	}
	if int64(len(rawResp)) > maxRespBytes {
		return "", "", 0, &UpstreamError{
			Status:  http.StatusBadGateway,
			Message: fmt.Sprintf("Optimizer response exceeds size limit (%d bytes)", maxRespBytes),
		}
	}

	var decoded map[string]any
	if err := json.Unmarshal(rawResp, &decoded); err != nil {
		return "", "", 0, &UpstreamError{Status: http.StatusBadGateway, Message: "Optimizer returned non-JSON response", Err: err}
	}

	choices, _ := decoded["choices"].([]any)
	if len(choices) == 0 {
		return "", "", 0, &UpstreamError{Status: http.StatusBadGateway, Message: "Optimizer response missing choices[0].message.content"}
	}
	first, _ := choices[0].(map[string]any)
	msgObj, _ := first["message"].(map[string]any)
	content, ok := msgObj["content"].(string)
	if !ok {
		return "", "", 0, &UpstreamError{Status: http.StatusBadGateway, Message: "Optimizer response missing choices[0].message.content"}
	}
	if strings.TrimSpace(content) == "" {
		return "", "", 0, &UpstreamError{Status: http.StatusBadGateway, Message: "Optimizer returned empty content"}
	}
	if fr, _ := first["finish_reason"].(string); fr == "length" {
		return "", "", 0, &UpstreamError{
			Status:  http.StatusBadGateway,
			Message: "Optimizer output was truncated by its token limit; shorten the prompt or increase the output budget",
		}
	}

	modelUsed := params.Model
	if m, _ := decoded["model"].(string); strings.TrimSpace(m) != "" {
		modelUsed = m
	}
	return cleanOptimizerOutput(content, maxOutputChars), modelUsed, durationMs, nil
}

// Probe performs a minimal Connectivity test chat request against the optimizer endpoint.
func (c *Client) Probe(ctx context.Context, apiURL, apiKey, model string, timeoutSeconds int) assistant.PromptOptimizerHealthResponse {
	started := time.Now()
	_, modelUsed, durMs, err := c.Optimize(ctx, OptimizeParams{
		APIURL:         apiURL,
		APIKey:         apiKey,
		Model:          model,
		Request:        &assistant.PromptOptimizeRequest{Prompt: "Connectivity test", TargetLanguage: "en"},
		SystemPrompt:   DefaultSystemPrompt,
		TimeoutSeconds: timeoutSeconds,
		MaxOutputChars: 1,
		Temperature:    0.0,
		MaxTokens:      1,
	})
	if err == nil {
		okCode := http.StatusOK
		return assistant.PromptOptimizerHealthResponse{
			Status:     "ok",
			Message:    fmt.Sprintf("Prompt optimizer responded successfully with model %s", modelUsed),
			Model:      modelUsed,
			DurationMs: durMs,
			StatusCode: &okCode,
		}
	}
	var toErr *ErrTimeout
	if errors.As(err, &toErr) {
		toCode := http.StatusGatewayTimeout
		dur := timeoutSeconds * 1000
		if dur <= 0 {
			dur = int(time.Since(started).Milliseconds())
		}
		return assistant.PromptOptimizerHealthResponse{
			Status:     "error",
			Message:    toErr.Message,
			Model:      model,
			DurationMs: dur,
			StatusCode: &toCode,
		}
	}
	var upErr *UpstreamError
	if errors.As(err, &upErr) {
		status, msg := upstream.ClassifyProbeStatus(http.MethodPost, upErr.Status)
		if status == "error" {
			msg = upErr.Message
		}
		code := upErr.Status
		if code == 0 {
			code = http.StatusBadGateway
		}
		return assistant.PromptOptimizerHealthResponse{
			Status:     status,
			Message:    msg,
			Model:      model,
			DurationMs: int(time.Since(started).Milliseconds()),
			StatusCode: &code,
		}
	}
	badReq := http.StatusBadRequest
	return assistant.PromptOptimizerHealthResponse{
		Status:     "error",
		Message:    redaction.RedactSensitiveText(err.Error(), apiKey),
		Model:      model,
		DurationMs: 0,
		StatusCode: &badReq,
	}
}
