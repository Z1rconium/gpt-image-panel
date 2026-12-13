package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/apipaths"
	coreerrors "github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/errors"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/redaction"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/secrets"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/validators"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/httpx"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/llmclient"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/upstream"
	assistantschema "github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/assistant"
)

const (
	// DefaultPromptOptimizerSystemPrompt is the built-in system prompt used when no custom file exists.
	DefaultPromptOptimizerSystemPrompt = `# Role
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

	PromptOptimizerSystemPromptFilename = "prompt_optimizer_system_prompt.md"
	MaxPromptOptimizerSystemPromptChars = 20000
)

var optimizerMarkdownFenceRe = regexp.MustCompile("(?m)^```[a-z]*\\n|\\n```$")

func (s *Service) optimizerSystemPromptPath() string {
	dataDir := "./data"
	if s.cfgStore != nil {
		if cfg := s.cfgStore.Load(); cfg != nil && cfg.DataDir != "" {
			dataDir = cfg.DataDir
		}
	}
	return filepath.Join(dataDir, PromptOptimizerSystemPromptFilename)
}

// HasCustomOptimizerSystemPrompt returns true if a custom system prompt file exists on disk.
func (s *Service) HasCustomOptimizerSystemPrompt() bool {
	st, err := os.Stat(s.optimizerSystemPromptPath())
	return err == nil && !st.IsDir()
}

func normalizeOptimizerSystemPrompt(raw string) (string, error) {
	norm := strings.ReplaceAll(strings.ReplaceAll(raw, "\r\n", "\n"), "\r", "\n")
	norm = strings.TrimSpace(norm)
	if norm == "" {
		return "", errors.New("Prompt optimizer system prompt must not be empty")
	}
	if len([]rune(norm)) > MaxPromptOptimizerSystemPromptChars {
		return "", fmt.Errorf("Prompt optimizer system prompt must be at most %d characters", MaxPromptOptimizerSystemPromptChars)
	}
	return norm, nil
}

// LoadOptimizerSystemPrompt reads the cached or persisted system prompt or returns DefaultPromptOptimizerSystemPrompt.
func (s *Service) LoadOptimizerSystemPrompt() string {
	p := s.optimizerSystemPromptPath()
	info, err := os.Stat(p)
	if err != nil {
		s.promptCacheMu.Lock()
		if s.cachedPromptPath == p && !s.cachedPromptMTimeValid && s.cachedPrompt != "" {
			res := s.cachedPrompt
			s.promptCacheMu.Unlock()
			return res
		}
		s.cachedPromptPath = p
		s.cachedPromptMTimeValid = false
		s.cachedPrompt = DefaultPromptOptimizerSystemPrompt
		s.promptCacheMu.Unlock()
		return DefaultPromptOptimizerSystemPrompt
	}

	s.promptCacheMu.Lock()
	if s.cachedPromptPath == p && s.cachedPromptMTimeValid && s.cachedPromptMTime.Equal(info.ModTime()) && s.cachedPrompt != "" {
		res := s.cachedPrompt
		s.promptCacheMu.Unlock()
		return res
	}
	s.promptCacheMu.Unlock()

	raw, rerr := os.ReadFile(p)
	if rerr != nil {
		return DefaultPromptOptimizerSystemPrompt
	}
	norm, nerr := normalizeOptimizerSystemPrompt(string(raw))
	if nerr != nil {
		norm = DefaultPromptOptimizerSystemPrompt
	}
	s.promptCacheMu.Lock()
	s.cachedPromptPath = p
	s.cachedPromptMTimeValid = true
	s.cachedPromptMTime = info.ModTime()
	s.cachedPrompt = norm
	s.promptCacheMu.Unlock()
	return norm
}

// SaveOptimizerSystemPrompt atomically writes a validated system prompt markdown file.
func (s *Service) SaveOptimizerSystemPrompt(raw string) (string, error) {
	norm, err := normalizeOptimizerSystemPrompt(raw)
	if err != nil {
		return "", coreerrors.New(http.StatusBadRequest, err.Error())
	}
	p := s.optimizerSystemPromptPath()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(filepath.Dir(p), "."+PromptOptimizerSystemPromptFilename+".*.tmp")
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
		s.promptCacheMu.Lock()
		s.cachedPromptPath = p
		s.cachedPromptMTimeValid = true
		s.cachedPromptMTime = info.ModTime()
		s.cachedPrompt = norm
		s.promptCacheMu.Unlock()
	}
	return norm, nil
}

// GetOptimizerSystemPrompt returns the effective prompt optimizer system prompt response.
func (s *Service) GetOptimizerSystemPrompt() assistantschema.PromptOptimizerSystemPromptResponse {
	return assistantschema.PromptOptimizerSystemPromptResponse{
		SystemPrompt:        s.LoadOptimizerSystemPrompt(),
		DefaultSystemPrompt: DefaultPromptOptimizerSystemPrompt,
		Customized:          s.HasCustomOptimizerSystemPrompt(),
	}
}

// UpdateOptimizerSystemPrompt saves and returns the updated prompt optimizer system prompt response.
func (s *Service) UpdateOptimizerSystemPrompt(req *assistantschema.PromptOptimizerSystemPromptRequest) (assistantschema.PromptOptimizerSystemPromptResponse, error) {
	saved, err := s.SaveOptimizerSystemPrompt(req.SystemPrompt)
	if err != nil {
		return assistantschema.PromptOptimizerSystemPromptResponse{}, err
	}
	return assistantschema.PromptOptimizerSystemPromptResponse{
		SystemPrompt:        saved,
		DefaultSystemPrompt: DefaultPromptOptimizerSystemPrompt,
		Customized:          s.HasCustomOptimizerSystemPrompt(),
	}, nil
}

func validateOptimizerEndpointWithPool(ctx context.Context, pool *httpx.ClientPool, apiURL string) (string, error) {
	trimmed := strings.TrimSpace(apiURL)
	if trimmed == "" {
		return "", errors.New("Prompt optimizer endpoint URL is not configured")
	}
	normBase, err := validators.NormalizeUpstreamBaseURL(trimmed)
	if err != nil {
		return "", err
	}
	endpoint := apipaths.BuildOptimizerEndpointURL(normBase)
	return pool.PrepareUpstreamURL(ctx, endpoint, false)
}

func optimizerTargetLanguageInstruction(lang string) string {
	switch strings.TrimSpace(lang) {
	case "zh-CN":
		return "zh-CN"
	case "same":
		return "same as user's input language"
	default:
		return "en"
	}
}

func buildOptimizerUserPrompt(req *assistantschema.PromptOptimizeRequest) string {
	orUnspecified := func(p *string) string {
		if p == nil || strings.TrimSpace(*p) == "" {
			return "unspecified"
		}
		return strings.TrimSpace(*p)
	}
	lines := []string{
		"Target language: " + optimizerTargetLanguageInstruction(req.TargetLanguage),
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
	cleaned := optimizerMarkdownFenceRe.ReplaceAllString(text, "")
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

type optimizerParams struct {
	APIURL         string
	TargetURL      string
	APIKey         string
	Model          string
	Request        *assistantschema.PromptOptimizeRequest
	SystemPrompt   string
	TimeoutSeconds int
	MaxOutputChars int
	Temperature    float64
	MaxTokens      int
}

func (s *Service) resolveOptimizerRuntime(
	ctx context.Context,
	includeCredentials bool,
) (apiURL, model string, timeoutSec int, apiKey string, err error) {
	if s.settings == nil {
		return "", "", 0, "", coreerrors.New(http.StatusInternalServerError, "settings store is not configured")
	}
	st, err := s.settings.LoadSettingsVerified(ctx)
	if err != nil {
		return "", "", 0, "", err
	}
	if !st.AIAssistant.Enabled {
		return "", "", 0, "", coreerrors.New(http.StatusBadRequest, "Prompt optimizer is not enabled")
	}
	rawURL := strings.TrimSpace(st.PromptOptimizer.APIURL)
	if rawURL == "" {
		return "", "", 0, "", coreerrors.New(http.StatusBadRequest, "Prompt optimizer endpoint URL is not configured")
	}
	var cfg *config.Config
	if s.cfgStore != nil {
		cfg = s.cfgStore.Load()
	}
	var key string
	if includeCredentials {
		reg, rerr := secrets.NewRegistry(cfg, nil)
		if rerr != nil {
			return "", "", 0, "", coreerrors.New(http.StatusBadRequest, rerr.Error())
		}
		normURL, _ := validators.NormalizeUpstreamBaseURL(rawURL)
		resolved, kerr := reg.ResolveSecretReference(st.PromptOptimizer.APIKey, secrets.PurposePromptOptimizer, normURL, "Prompt optimizer API Key")
		if kerr != nil {
			return "", "", 0, "", coreerrors.New(http.StatusBadRequest, kerr.Error())
		}
		key = resolved
		if strings.TrimSpace(key) == "" {
			return "", "", 0, "", coreerrors.New(http.StatusBadRequest, "Prompt optimizer API key is not configured")
		}
	}
	validated, verr := validateOptimizerEndpointWithPool(ctx, s.pool, rawURL)
	if verr != nil {
		return "", "", 0, "", coreerrors.New(http.StatusBadRequest, verr.Error())
	}
	if validated == "" {
		validated = rawURL
	}
	modelName := strings.TrimSpace(st.PromptOptimizer.Model)
	tSec := st.PromptOptimizer.TimeoutSeconds
	if tSec <= 0 {
		tSec = 60
	}
	return validated, modelName, tSec, key, nil
}

func (s *Service) optimizeWithParams(ctx context.Context, params optimizerParams) (string, string, int, error) {
	var cfg *config.Config
	if s.cfgStore != nil {
		cfg = s.cfgStore.Load()
	}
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

	targetURL := strings.TrimSpace(params.TargetURL)
	if targetURL == "" {
		var verr error
		targetURL, verr = validateOptimizerEndpointWithPool(ctx, s.pool, params.APIURL)
		if verr != nil {
			return "", "", 0, coreerrors.New(http.StatusBadRequest, verr.Error())
		}
	}

	sysPrompt := params.SystemPrompt
	if strings.TrimSpace(sysPrompt) == "" {
		sysPrompt = DefaultPromptOptimizerSystemPrompt
	} else {
		normSys, serr := normalizeOptimizerSystemPrompt(sysPrompt)
		if serr != nil {
			return "", "", 0, coreerrors.New(http.StatusBadRequest, serr.Error())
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
			{"role": "user", "content": buildOptimizerUserPrompt(params.Request)},
		},
		"temperature": params.Temperature,
		"max_tokens":  maxTokens,
		"stream":      false,
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return "", "", 0, err
	}

	decoded, durationMs, err := s.llm.PostJSON(ctx, llmclient.JSONRequestParams{
		TargetURL:        targetURL,
		APIKey:           params.APIKey,
		Body:             bodyBytes,
		TimeoutKind:      httpx.TimeoutPromptOptimizer,
		TimeoutSeconds:   timeoutSec,
		MaxResponseBytes: maxRespBytes,
		Label:            "Optimizer",
	})
	if err != nil {
		return "", "", 0, err
	}

	choices, _ := decoded["choices"].([]any)
	if len(choices) == 0 {
		return "", "", 0, &llmclient.Error{Status: http.StatusBadGateway, Message: "Optimizer response missing choices[0].message.content"}
	}
	first, _ := choices[0].(map[string]any)
	msgObj, _ := first["message"].(map[string]any)
	content, ok := msgObj["content"].(string)
	if !ok {
		return "", "", 0, &llmclient.Error{Status: http.StatusBadGateway, Message: "Optimizer response missing choices[0].message.content"}
	}
	if strings.TrimSpace(content) == "" {
		return "", "", 0, &llmclient.Error{Status: http.StatusBadGateway, Message: "Optimizer returned empty content"}
	}
	if fr, _ := first["finish_reason"].(string); fr == "length" {
		return "", "", 0, &llmclient.Error{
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

// OptimizePrompt rewrites or optimizes a user prompt using the configured prompt optimizer endpoint.
func (s *Service) OptimizePrompt(ctx context.Context, req *assistantschema.PromptOptimizeRequest) (assistantschema.PromptOptimizeResponse, error) {
	targetURL, model, timeoutSec, apiKey, err := s.resolveOptimizerRuntime(ctx, true)
	if err != nil {
		return assistantschema.PromptOptimizeResponse{}, err
	}
	opt, modelUsed, durationMs, err := s.optimizeWithParams(ctx, optimizerParams{
		TargetURL:      targetURL,
		APIKey:         apiKey,
		Model:          model,
		Request:        req,
		SystemPrompt:   s.LoadOptimizerSystemPrompt(),
		TimeoutSeconds: timeoutSec,
	})
	if err != nil {
		var toErr *llmclient.TimeoutError
		if errors.As(err, &toErr) {
			msg := strings.Replace(toErr.Message, "Optimizer ", "Prompt optimizer ", 1)
			return assistantschema.PromptOptimizeResponse{}, &coreerrors.DomainError{Status: http.StatusGatewayTimeout, Detail: msg, Err: err}
		}
		var upErr *llmclient.Error
		if errors.As(err, &upErr) {
			return assistantschema.PromptOptimizeResponse{}, &coreerrors.DomainError{Status: http.StatusBadGateway, Detail: upErr.Message, Err: err}
		}
		var domErr *coreerrors.DomainError
		if errors.As(err, &domErr) {
			return assistantschema.PromptOptimizeResponse{}, err
		}
		return assistantschema.PromptOptimizeResponse{}, &coreerrors.DomainError{Status: http.StatusBadGateway, Detail: "Prompt optimizer failed", Err: err}
	}
	return assistantschema.PromptOptimizeResponse{
		OptimizedPrompt: opt,
		Model:           modelUsed,
		DurationMs:      durationMs,
	}, nil
}

// PromptOptimizerHealth probes the configured prompt optimizer endpoint and always returns an HTTP-200 health payload.
func (s *Service) PromptOptimizerHealth(ctx context.Context, useCredentials bool) assistantschema.PromptOptimizerHealthResponse {
	defModel := s.EffectiveHealthModel(ctx)
	targetURL, model, timeoutSec, apiKey, rErr := s.resolveOptimizerRuntime(ctx, useCredentials)
	if rErr != nil {
		code := http.StatusBadRequest
		detail := rErr.Error()
		var domErr *coreerrors.DomainError
		if errors.As(rErr, &domErr) {
			if domErr.Status > 0 {
				code = domErr.Status
			}
			if strings.TrimSpace(domErr.Detail) != "" {
				detail = domErr.Detail
			}
		}
		return assistantschema.PromptOptimizerHealthResponse{
			Status:     "error",
			Message:    detail,
			Model:      defModel,
			DurationMs: 0,
			StatusCode: &code,
		}
	}

	started := time.Now()
	_, modelUsed, durMs, err := s.optimizeWithParams(ctx, optimizerParams{
		TargetURL:      targetURL,
		APIKey:         apiKey,
		Model:          model,
		Request:        &assistantschema.PromptOptimizeRequest{Prompt: "Connectivity test", TargetLanguage: "en"},
		SystemPrompt:   DefaultPromptOptimizerSystemPrompt,
		TimeoutSeconds: timeoutSec,
		MaxOutputChars: 1,
		Temperature:    0.0,
		MaxTokens:      1,
	})
	if err == nil {
		okCode := http.StatusOK
		return assistantschema.PromptOptimizerHealthResponse{
			Status:     "ok",
			Message:    fmt.Sprintf("Prompt optimizer responded successfully with model %s", modelUsed),
			Model:      modelUsed,
			DurationMs: durMs,
			StatusCode: &okCode,
		}
	}
	var toErr *llmclient.TimeoutError
	if errors.As(err, &toErr) {
		toCode := http.StatusGatewayTimeout
		dur := timeoutSec * 1000
		if dur <= 0 {
			dur = int(time.Since(started).Milliseconds())
		}
		return assistantschema.PromptOptimizerHealthResponse{
			Status:     "error",
			Message:    strings.Replace(toErr.Message, "Optimizer ", "Prompt optimizer ", 1),
			Model:      model,
			DurationMs: dur,
			StatusCode: &toCode,
		}
	}
	var upErr *llmclient.Error
	if errors.As(err, &upErr) {
		status, msg := upstream.ClassifyProbeStatus(http.MethodPost, upErr.Status)
		if status == "error" {
			msg = upErr.Message
		}
		code := upErr.Status
		if code == 0 {
			code = http.StatusBadGateway
		}
		return assistantschema.PromptOptimizerHealthResponse{
			Status:     status,
			Message:    msg,
			Model:      model,
			DurationMs: int(time.Since(started).Milliseconds()),
			StatusCode: &code,
		}
	}
	badReq := http.StatusBadRequest
	return assistantschema.PromptOptimizerHealthResponse{
		Status:     "error",
		Message:    redaction.RedactSensitiveText(err.Error(), apiKey),
		Model:      model,
		DurationMs: 0,
		StatusCode: &badReq,
	}
}
