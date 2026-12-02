package assistant

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/apipaths"
	coreerrors "github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/errors"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/imagemodels"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/redaction"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/utils"
	assistantclient "github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/assistant"
	assistantschema "github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/assistant"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/generation"
	settingsschema "github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/settings"
)

func targetLanguageLabel(lang string) string {
	switch strings.TrimSpace(lang) {
	case "zh-CN":
		return "zh-CN"
	case "same":
		return "same as the user's input prompt"
	default:
		return "en"
	}
}

func marshalCompact(v any) string {
	b, err := utils.MarshalNoEscapeHTML(v)
	if err != nil {
		return "{}"
	}
	return string(b)
}

func optStrVal(p *string) string {
	if p == nil {
		return ""
	}
	return strings.TrimSpace(*p)
}

func coerceInt(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		return int(n), true
	case float64:
		return int(n), true
	default:
		return 0, false
	}
}

// AssistantHealth probes AI Assistant connectivity using saved or draft settings (always HTTP 200 payload).
func (s *Service) AssistantHealth(ctx context.Context, draft *settingsschema.AIAssistantSettingsRequest) assistantschema.AssistantHealthResponse {
	rt, _, err := s.ResolveRuntime(ctx, false, false, draft)
	if err != nil {
		code := http.StatusBadRequest
		detail := err.Error()
		var domErr *coreerrors.DomainError
		if errors.As(err, &domErr) {
			if domErr.Status > 0 {
				code = domErr.Status
			}
			if strings.TrimSpace(domErr.Detail) != "" {
				detail = domErr.Detail
			}
		}
		return assistantschema.AssistantHealthResponse{
			Status:     "error",
			Message:    detail,
			Model:      s.EffectiveHealthModel(ctx),
			DurationMs: 0,
			StatusCode: &code,
		}
	}

	probe := s.client.ProbeEndpoint(ctx, rt.APIURL, rt.APIKey, rt.APIPath, rt.Model, rt.TimeoutSeconds)
	sc := probe.StatusCode
	return assistantschema.AssistantHealthResponse{
		Status:     probe.Status,
		Message:    probe.Message,
		Model:      probe.Model,
		DurationMs: probe.DurationMs,
		StatusCode: &sc,
	}
}

// RewritePrompt rewrites or refines an image prompt via the AI Assistant.
func (s *Service) RewritePrompt(ctx context.Context, req assistantschema.AssistantPromptRewriteRequest) (assistantschema.AssistantPromptRewriteResponse, error) {
	rt, _, err := s.ResolveRuntime(ctx, false, false, nil)
	if err != nil {
		return assistantschema.AssistantPromptRewriteResponse{}, err
	}
	res, modelUsed, durMs, err := s.requestJSON(ctx, rt, assistantclient.RequestParams{
		SystemPrompt: "You are an expert AI image-prompt editor. Rewrite the prompt clearly and return only valid JSON matching the schema.",
		UserPrompt: marshalCompact(map[string]any{
			"task":            "rewrite_prompt",
			"prompt":          req.Prompt,
			"instruction":     req.Instruction,
			"target_language": targetLanguageLabel(req.TargetLanguage),
			"api_path":        optStrVal(req.APIPath),
			"model":           optStrVal(req.Model),
			"size":            optStrVal(req.Size),
			"quality":         optStrVal(req.Quality),
			"output_format":   optStrVal(req.OutputFormat),
		}),
		Schema: map[string]any{
			"rewritten_prompt": "string",
			"warnings":         []string{"string"},
		},
		MaxTokens:   1000,
		Temperature: 0.4,
	})
	if err != nil {
		return assistantschema.AssistantPromptRewriteResponse{}, err
	}
	rewritten := clampText(res["rewritten_prompt"], imagemodels.MaxPromptChars)
	if rewritten == "" {
		return assistantschema.AssistantPromptRewriteResponse{}, &coreerrors.DomainError{
			Status: http.StatusBadGateway,
			Detail: "AI Assistant returned an empty rewritten prompt",
		}
	}
	return assistantschema.AssistantPromptRewriteResponse{
		RewrittenPrompt: rewritten,
		Warnings:        normalizeWarnings(res["warnings"]),
		Model:           modelUsed,
		DurationMs:      durMs,
	}, nil
}

// CheckPrompt scores and critiques an image prompt before generation.
func (s *Service) CheckPrompt(ctx context.Context, req assistantschema.AssistantPromptCheckRequest) (assistantschema.AssistantPromptCheckResponse, error) {
	rt, _, err := s.ResolveRuntime(ctx, false, false, nil)
	if err != nil {
		return assistantschema.AssistantPromptCheckResponse{}, err
	}
	res, modelUsed, durMs, err := s.requestJSON(ctx, rt, assistantclient.RequestParams{
		SystemPrompt: "You review image generation prompts for clarity, feasibility, and parameter fit. Return valid JSON only.",
		UserPrompt: marshalCompact(map[string]any{
			"task":          "check_prompt",
			"prompt":        req.Prompt,
			"api_path":      optStrVal(req.APIPath),
			"model":         optStrVal(req.Model),
			"size":          optStrVal(req.Size),
			"quality":       optStrVal(req.Quality),
			"output_format": optStrVal(req.OutputFormat),
		}),
		Schema: map[string]any{
			"score":   "integer 0..100",
			"summary": "string",
			"issues": []map[string]any{{
				"severity":   "error | warning | info",
				"message":    "string",
				"suggestion": "string",
			}},
			"warnings": []string{"string"},
		},
		MaxTokens:   900,
		Temperature: 0.2,
	})
	if err != nil {
		return assistantschema.AssistantPromptCheckResponse{}, err
	}

	score := 70
	if sv, ok := coerceInt(res["score"]); ok {
		score = max(0, min(100, sv))
	}
	summary := clampText(res["summary"], MaxDescriptionChars)
	issues := make([]assistantschema.AssistantPromptCheckIssue, 0)
	if rawIssues, ok := res["issues"].([]any); ok {
		for _, item := range rawIssues {
			if len(issues) >= 10 {
				break
			}
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			msg := clampText(m["message"], MaxListItemChars)
			if msg == "" {
				continue
			}
			sev := strings.ToLower(clampText(m["severity"], 20))
			if sev != "error" && sev != "warning" && sev != "info" {
				sev = "warning"
			}
			issues = append(issues, assistantschema.AssistantPromptCheckIssue{
				Severity:   sev,
				Message:    msg,
				Suggestion: clampText(m["suggestion"], MaxListItemChars),
			})
		}
	}

	return assistantschema.AssistantPromptCheckResponse{
		Score:      score,
		Summary:    summary,
		Issues:     issues,
		Warnings:   normalizeWarnings(res["warnings"]),
		Model:      modelUsed,
		DurationMs: durMs,
	}, nil
}

// PromptVariants generates diverse alternative prompt variations.
func (s *Service) PromptVariants(ctx context.Context, req assistantschema.AssistantPromptVariantsRequest) (assistantschema.AssistantPromptVariantsResponse, error) {
	rt, _, err := s.ResolveRuntime(ctx, false, false, nil)
	if err != nil {
		return assistantschema.AssistantPromptVariantsResponse{}, err
	}
	res, modelUsed, durMs, err := s.requestJSON(ctx, rt, assistantclient.RequestParams{
		SystemPrompt: fmt.Sprintf("You create %d distinct image prompt variations preserving core intent while exploring composition, lighting, or mood. Return valid JSON only.", req.Count),
		UserPrompt: marshalCompact(map[string]any{
			"task":            "prompt_variants",
			"prompt":          req.Prompt,
			"instruction":     req.Instruction,
			"count":           req.Count,
			"target_language": targetLanguageLabel(req.TargetLanguage),
			"api_path":        optStrVal(req.APIPath),
			"model":           optStrVal(req.Model),
			"size":            optStrVal(req.Size),
			"quality":         optStrVal(req.Quality),
			"output_format":   optStrVal(req.OutputFormat),
		}),
		Schema: map[string]any{
			"variants": []map[string]any{{
				"title":  "string",
				"prompt": "string",
				"angle":  "string",
			}},
			"warnings": []string{"string"},
		},
		MaxTokens:   1400,
		Temperature: 0.7,
	})
	if err != nil {
		return assistantschema.AssistantPromptVariantsResponse{}, err
	}

	variants := make([]assistantschema.AssistantPromptVariant, 0, req.Count)
	if rawVars, ok := res["variants"].([]any); ok {
		for idx, item := range rawVars {
			if len(variants) >= req.Count {
				break
			}
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			p := clampText(m["prompt"], imagemodels.MaxPromptChars)
			if p == "" {
				continue
			}
			title := clampText(m["title"], MaxTitleChars)
			if title == "" {
				title = fmt.Sprintf("Variant %d", idx+1)
			}
			variants = append(variants, assistantschema.AssistantPromptVariant{
				Title:  title,
				Prompt: p,
				Angle:  clampText(m["angle"], MaxAngleChars),
			})
		}
	}
	if len(variants) == 0 {
		return assistantschema.AssistantPromptVariantsResponse{}, &coreerrors.DomainError{
			Status: http.StatusBadGateway,
			Detail: "AI Assistant returned no prompt variants",
		}
	}
	return assistantschema.AssistantPromptVariantsResponse{
		Variants:   variants,
		Warnings:   normalizeWarnings(res["warnings"]),
		Model:      modelUsed,
		DurationMs: durMs,
	}, nil
}

// RecommendGenerateParams recommends image generation parameters bounded by the target API path capabilities.
func (s *Service) RecommendGenerateParams(ctx context.Context, req assistantschema.AssistantRecommendParamsRequest) (assistantschema.AssistantRecommendParamsResponse, error) {
	rt, _, err := s.ResolveRuntime(ctx, false, false, nil)
	if err != nil {
		return assistantschema.AssistantRecommendParamsResponse{}, err
	}
	cfg := (*config.Config)(nil)
	if s.cfgStore != nil {
		cfg = s.cfgStore.Load()
	}
	apiPath := apipaths.DefaultAPIPath
	if req.APIPath != nil && strings.TrimSpace(*req.APIPath) != "" {
		apiPath = apipaths.NormalizeAPIPath(*req.APIPath, cfg)
	}

	res, modelUsed, durMs, err := s.requestJSON(ctx, rt, assistantclient.RequestParams{
		SystemPrompt: "You recommend practical image generation parameters based on the prompt and target endpoint capabilities. Return valid JSON only.",
		UserPrompt: marshalCompact(map[string]any{
			"task":                  "recommend_generate_params",
			"prompt":                req.Prompt,
			"api_path":              apiPath,
			"current_model":         optStrVal(req.CurrentModel),
			"current_size":          optStrVal(req.CurrentSize),
			"current_quality":       optStrVal(req.CurrentQuality),
			"current_output_format": optStrVal(req.CurrentOutputFormat),
			"current_n":             req.CurrentN,
		}),
		Schema: map[string]any{
			"model_name":    "string | null",
			"size":          "string | null",
			"quality":       "string | null",
			"output_format": "string | null",
			"n":             "integer | null",
			"rationale":     "string",
			"warnings":      []string{"string"},
		},
		MaxTokens:   700,
		Temperature: 0.2,
	})
	if err != nil {
		return assistantschema.AssistantRecommendParamsResponse{}, err
	}

	warnings := normalizeWarnings(res["warnings"])
	var modelName, recSize, recQuality, recFmt *string
	var recN *int

	if m := clampText(res["model_name"], 200); m != "" {
		modelName = &m
	}
	supportsSize := apiPath != apipaths.ChatCompletionsAPIPath
	supportsQuality := apiPath != apipaths.ChatCompletionsAPIPath
	supportsFormat := apiPath == apipaths.DefaultAPIPath
	maxN := 1
	if apiPath == apipaths.DefaultAPIPath {
		maxN = 10
	}

	if rawSize := clampText(res["size"], 40); rawSize != "" {
		if !supportsSize {
			warnings = append(warnings, fmt.Sprintf("Endpoint %s does not support custom image size", apiPath))
		} else if normSize, serr := generation.ValidateImageSize(rawSize, false); serr == nil {
			recSize = &normSize
		}
	}
	if rawQual := clampText(res["quality"], 40); rawQual != "" {
		if !supportsQuality {
			warnings = append(warnings, fmt.Sprintf("Endpoint %s does not support quality selection", apiPath))
		} else if containsString(generation.AllowedQualities, rawQual) {
			recQuality = &rawQual
		}
	}
	if rawFmt := clampText(res["output_format"], 40); rawFmt != "" {
		if !supportsFormat {
			warnings = append(warnings, fmt.Sprintf("Endpoint %s does not support output_format selection", apiPath))
		} else if containsString(generation.AllowedOutputFormats, rawFmt) {
			recFmt = &rawFmt
		}
	}
	if nv, ok := coerceInt(res["n"]); ok {
		if maxN == 1 && nv > 1 {
			one := 1
			recN = &one
			warnings = append(warnings, fmt.Sprintf("Endpoint %s only supports n=1; clamped recommendation", apiPath))
		} else if nv >= 1 && nv <= maxN {
			clamped := nv
			recN = &clamped
		}
	}
	if len(warnings) > MaxWarningItems {
		warnings = warnings[:MaxWarningItems]
	}

	return assistantschema.AssistantRecommendParamsResponse{
		ModelName:    modelName,
		Size:         recSize,
		Quality:      recQuality,
		OutputFormat: recFmt,
		N:            recN,
		Rationale:    clampText(res["rationale"], MaxDescriptionChars),
		Warnings:     warnings,
		Model:        modelUsed,
		DurationMs:   durMs,
	}, nil
}

func containsString(haystack []string, needle string) bool {
	for _, item := range haystack {
		if item == needle {
			return true
		}
	}
	return false
}

// DiagnoseJob summarizes a generation/edit failure without leaking raw prompts or secrets.
func (s *Service) DiagnoseJob(ctx context.Context, jobID string) (assistantschema.AssistantJobDiagnoseResponse, error) {
	job, err := s.imageJobs.GetGenerateJob(ctx, jobID)
	if err != nil {
		return assistantschema.AssistantJobDiagnoseResponse{}, err
	}
	if job == nil {
		return assistantschema.AssistantJobDiagnoseResponse{}, &coreerrors.DomainError{
			Status: http.StatusNotFound,
			Detail: "Generation job not found",
		}
	}

	rt, _, err := s.ResolveRuntime(ctx, false, false, nil)
	if err != nil {
		return assistantschema.AssistantJobDiagnoseResponse{}, err
	}

	var secretVals []string
	if s.cfgStore != nil {
		if cfg := s.cfgStore.Load(); cfg != nil {
			secretVals = cfg.ActiveSecretValues()
		}
	}
	redactPtr := func(p *string) *string {
		if p == nil || strings.TrimSpace(*p) == "" {
			return p
		}
		v := redaction.RedactSensitiveText(*p, secretVals...)
		return &v
	}

	safeJob := map[string]any{
		"job_id":          job.JobID,
		"status":          job.Status,
		"stage":           job.Stage,
		"message":         redactPtr(job.Message),
		"operation":       job.Operation,
		"size":            job.Size,
		"quality":         job.Quality,
		"output_format":   job.OutputFormat,
		"api_path":        job.APIPath,
		"api_preset_name": job.APIPresetName,
		"created_at":      job.CreatedAt,
		"updated_at":      job.UpdatedAt,
		"completed_at":    job.CompletedAt,
		"error":           redactPtr(job.Error),
	}

	res, modelUsed, durMs, err := s.requestJSON(ctx, rt, assistantclient.RequestParams{
		SystemPrompt: "You diagnose failed or stalled image generation jobs from redacted job telemetry. Never invent secrets or hidden prompts. Return valid JSON only.",
		UserPrompt: marshalCompact(map[string]any{
			"task":     "diagnose_job",
			"safe_job": safeJob,
		}),
		Schema: map[string]any{
			"summary":             "string",
			"likely_causes":       []string{"string"},
			"recommended_actions": []string{"string"},
			"warnings":            []string{"string"},
		},
		MaxTokens:   900,
		Temperature: 0.2,
	})
	if err != nil {
		return assistantschema.AssistantJobDiagnoseResponse{}, err
	}

	summary := clampText(res["summary"], MaxDescriptionChars)
	if summary == "" {
		summary = "Job diagnostics completed."
	}
	return assistantschema.AssistantJobDiagnoseResponse{
		Summary:            summary,
		LikelyCauses:       normalizeStringList(res["likely_causes"], MaxListItems, MaxListItemChars),
		RecommendedActions: normalizeStringList(res["recommended_actions"], MaxListItems, MaxListItemChars),
		Warnings:           normalizeWarnings(res["warnings"]),
		Model:              modelUsed,
		DurationMs:         durMs,
		SafeJob:            safeJob,
	}, nil
}

// PlanEdit crafts an image editing prompt and source requirements matching backend/app/services/assistant_text.py.
func (s *Service) PlanEdit(ctx context.Context, req assistantschema.AssistantEditPlanRequest) (assistantschema.AssistantEditPlanResponse, error) {
	rt, _, err := s.ResolveRuntime(ctx, false, false, nil)
	if err != nil {
		return assistantschema.AssistantEditPlanResponse{}, err
	}
	res, modelUsed, durMs, err := s.requestJSON(ctx, rt, assistantclient.RequestParams{
		SystemPrompt: "You plan image edits. Produce an edit prompt and source requirements. " +
			"When has_mask is true, only the fully transparent mask region is edited: " +
			"describe changes confined to that region and treat everything else as fixed. " +
			"The plan is advisory only and should not assume submission.",
		UserPrompt: marshalCompact(map[string]any{
			"task":           "plan_edit",
			"goal":           req.Goal,
			"source_count":   req.SourceCount,
			"has_mask":       req.HasMask,
			"current_prompt": req.CurrentPrompt,
			"target_size":    req.TargetSize,
		}),
		Schema: map[string]any{
			"edit_prompt":         "string",
			"source_requirements": []string{"string"},
			"suggested_size":      "string|null",
			"warnings":            []string{"string"},
			"confidence":          0.0,
			"next_action":         "confirm|revise|add_sources",
		},
		MaxTokens:   700,
		Temperature: 0.25,
	})
	if err != nil {
		return assistantschema.AssistantEditPlanResponse{}, err
	}
	nextAction := clampText(res["next_action"], 32)
	switch nextAction {
	case "confirm", "revise", "add_sources":
	default:
		nextAction = "confirm"
	}
	conf := 0.0
	switch v := res["confidence"].(type) {
	case float64:
		conf = v
	case int:
		conf = float64(v)
	}
	if conf < 0 {
		conf = 0
	} else if conf > 1 {
		conf = 1
	}
	var suggestedSize *string
	if ss := clampText(res["suggested_size"], 40); ss != "" {
		suggestedSize = &ss
	}
	return assistantschema.AssistantEditPlanResponse{
		EditPrompt:         clampText(res["edit_prompt"], imagemodels.MaxPromptChars),
		SourceRequirements: normalizeStringList(res["source_requirements"], MaxListItems, MaxListItemChars),
		SuggestedSize:      suggestedSize,
		Confidence:         conf,
		NextAction:         nextAction,
		Warnings:           normalizeWarnings(res["warnings"]),
		Model:              modelUsed,
		DurationMs:         durMs,
	}, nil
}
