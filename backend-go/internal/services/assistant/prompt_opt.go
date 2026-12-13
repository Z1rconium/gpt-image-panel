package assistant

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/apipaths"
	coreerrors "github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/errors"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/imagemodels"
	assistantclient "github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/assistant"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/upstream"
	assistantschema "github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/assistant"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/generation"
	settingsstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/settings"
)

func generatedImageMimeType(raw []byte) string {
	ct := http.DetectContentType(raw)
	if strings.HasPrefix(ct, "image/") {
		return ct
	}
	return "image/png"
}

func generationAspectRatioSize(srcW, srcH int) string {
	if srcW <= 0 || srcH <= 0 {
		return "1024x1024"
	}
	ratio := float64(srcW) / float64(srcH)
	switch {
	case ratio >= 1.25:
		return "1536x1024"
	case ratio <= 0.8:
		return "1024x1536"
	default:
		return "1024x1024"
	}
}

// PromptFromUploadedImage reverses an uploaded image into a generation prompt without gallery persistence.
func (s *Service) PromptFromUploadedImage(
	ctx context.Context,
	imageBytes []byte,
	filename string,
	contentType string,
	targetLanguage string,
) (assistantschema.AssistantImagePromptResponse, error) {
	rt, _, err := s.ResolveRuntime(ctx, true, false, nil)
	if err != nil {
		return assistantschema.AssistantImagePromptResponse{}, err
	}
	preview, err := s.visionPreviews.PreparePreviewFromBytes(ctx, imageBytes, filename, contentType)
	if err != nil {
		return assistantschema.AssistantImagePromptResponse{}, err
	}
	lang := "en"
	if strings.TrimSpace(targetLanguage) == "zh-CN" {
		lang = "zh-CN"
	}

	res, modelUsed, durMs, err := s.requestJSON(ctx, rt, assistantclient.RequestParams{
		SystemPrompt: imagePromptSystemPrompt(lang),
		UserPrompt: marshalCompact(map[string]any{
			"task":            "uploaded_image_prompt",
			"target_language": lang,
			"preview":         visionPreviewPayload(preview),
		}),
		Schema: map[string]any{
			"prompt":   "string",
			"warnings": []string{"string"},
		},
		Images:      []assistantclient.ImageInput{{DataURL: previewDataURL(preview)}},
		MaxTokens:   1000,
		Temperature: 0.2,
	})
	if err != nil {
		return assistantschema.AssistantImagePromptResponse{}, err
	}
	prompt := clampText(res["prompt"], imagemodels.MaxPromptChars)
	if prompt == "" {
		return assistantschema.AssistantImagePromptResponse{}, &coreerrors.DomainError{
			Status: http.StatusBadGateway,
			Detail: "AI Assistant returned an empty image prompt",
		}
	}
	return assistantschema.AssistantImagePromptResponse{
		Prompt:     prompt,
		Warnings:   normalizeWarnings(res["warnings"]),
		Model:      modelUsed,
		DurationMs: durMs,
	}, nil
}

// OptimizeUploadedImagePrompt performs a trial image generation with the current prompt, compares trial vs target, and returns an improved prompt plus a temporary image preview.
func (s *Service) OptimizeUploadedImagePrompt(
	ctx context.Context,
	imageBytes []byte,
	filename string,
	contentType string,
	prompt string,
	targetLanguage string,
) (assistantschema.AssistantImagePromptOptimizeResponse, error) {
	rt, _, err := s.ResolveRuntime(ctx, true, false, nil)
	if err != nil {
		return assistantschema.AssistantImagePromptOptimizeResponse{}, err
	}
	targetPreview, err := s.visionPreviews.PreparePreviewFromBytes(ctx, imageBytes, filename, contentType)
	if err != nil {
		return assistantschema.AssistantImagePromptOptimizeResponse{}, err
	}

	st, err := s.settings.LoadSettingsVerified(ctx)
	if err != nil {
		return assistantschema.AssistantImagePromptOptimizeResponse{}, err
	}
	preset, ok := st.FindPreset(nil)
	if !ok {
		return assistantschema.AssistantImagePromptOptimizeResponse{}, &coreerrors.DomainError{
			Status: http.StatusBadRequest,
			Detail: "No active image generation preset configured",
		}
	}
	if apipaths.NormalizeProviderKind(preset.ProviderKind) == apipaths.ProviderKindAsyncJSON {
		return assistantschema.AssistantImagePromptOptimizeResponse{}, &coreerrors.DomainError{
			Status: http.StatusUnprocessableEntity,
			Detail: "Image prompt optimization is not supported for async_json presets",
		}
	}
	var cfg *config.Config
	if s.cfgStore != nil {
		cfg = s.cfgStore.Load()
	}
	resolved, kerr := settingsstore.ResolveExecutablePreset(cfg, preset, st.UpstreamSocks5Proxy, settingsstore.PresetResolveOptions{
		APIKeyLabel:    "API key",
		APIURLRequired: true,
		APIKeyRequired: true,
		IncludeProxy:   true,
		ProxyLabel:     "SOCKS5 proxy URL",
	})
	if kerr != nil {
		if errors.Is(kerr, settingsstore.ErrPresetAPIURLMissing) {
			return assistantschema.AssistantImagePromptOptimizeResponse{}, &coreerrors.DomainError{
				Status: http.StatusBadRequest,
				Detail: "Active API preset endpoint URL is not configured",
			}
		}
		if errors.Is(kerr, settingsstore.ErrPresetAPIKeyMissing) {
			return assistantschema.AssistantImagePromptOptimizeResponse{}, &coreerrors.DomainError{
				Status: http.StatusBadRequest,
				Detail: "Active API preset key is not configured",
			}
		}
		return assistantschema.AssistantImagePromptOptimizeResponse{}, &coreerrors.DomainError{
			Status: http.StatusUnprocessableEntity,
			Detail: kerr.Error(),
			Err:    kerr,
		}
	}

	apiPath := apipaths.NormalizeAPIPath(preset.APIPath, cfg)
	genModel := apipaths.NormalizeDefaultModel(preset.DefaultModel, apiPath, cfg)
	if genModel == "" {
		return assistantschema.AssistantImagePromptOptimizeResponse{}, &coreerrors.DomainError{
			Status: http.StatusBadRequest,
			Detail: "Active API preset default model is not configured",
		}
	}

	genReq, gerr := generation.NormalizeGenerateRequest(&generation.GenerateRequest{
		Prompt:       strings.TrimSpace(prompt),
		Model:        genModel,
		APIPath:      &apiPath,
		Size:         generationAspectRatioSize(targetPreview.SourceWidth, targetPreview.SourceHeight),
		Quality:      "auto",
		OutputFormat: "png",
		Background:   "auto",
		N:            1,
	}, "")
	if gerr != nil {
		return assistantschema.AssistantImagePromptOptimizeResponse{}, &coreerrors.DomainError{
			Status: http.StatusUnprocessableEntity,
			Detail: gerr.Error(),
			Err:    gerr,
		}
	}
	genStarted := time.Now()
	artifacts, gerr := s.upstreamSvc.CallImageGenerationAPI(
		ctx, resolved.APIURL, resolved.APIKey, apipaths.DefaultAPIPath, genReq,
		nil, resolved.ProxyURL, false, 0, false, nil, upstream.ExecutionHooks{},
	)
	if gerr != nil {
		var domErr *coreerrors.DomainError
		if errors.As(gerr, &domErr) {
			return assistantschema.AssistantImagePromptOptimizeResponse{}, domErr
		}
		return assistantschema.AssistantImagePromptOptimizeResponse{}, &coreerrors.DomainError{
			Status: http.StatusBadGateway,
			Detail: gerr.Error(),
			Err:    gerr,
		}
	}
	if len(artifacts) == 0 {
		return assistantschema.AssistantImagePromptOptimizeResponse{}, &coreerrors.DomainError{
			Status: http.StatusBadGateway,
			Detail: "No image data in upstream response",
		}
	}
	generatedBytes := artifacts[0].Bytes
	genDurationMs := int(time.Since(genStarted).Milliseconds())
	genMime := generatedImageMimeType(generatedBytes)
	genPreview, err := s.visionPreviews.PreparePreviewFromBytes(ctx, generatedBytes, "trial.png", genMime)
	if err != nil {
		return assistantschema.AssistantImagePromptOptimizeResponse{}, err
	}

	lang := "en"
	if strings.TrimSpace(targetLanguage) == "zh-CN" {
		lang = "zh-CN"
	}
	res, visionModel, cmpDurationMs, err := s.requestJSON(ctx, rt, assistantclient.RequestParams{
		SystemPrompt: "Compare the Target image (first image) against the Trial generated image (second image), explain key visual mismatches concisely, and return an improved prompt in the requested language that closes those gaps. Return valid JSON only.",
		UserPrompt: marshalCompact(map[string]any{
			"task":            "optimize_uploaded_image_prompt",
			"target_language": lang,
			"current_prompt":  prompt,
			"target_preview":  visionPreviewPayload(targetPreview),
			"trial_preview":   visionPreviewPayload(genPreview),
		}),
		Schema: map[string]any{
			"comparison_summary": "string",
			"prompt":             "string",
			"warnings":           []string{"string"},
		},
		Images: []assistantclient.ImageInput{
			{DataURL: previewDataURL(targetPreview), Label: "Target image (first image)"},
			{DataURL: previewDataURL(genPreview), Label: "Trial generated image (second image)"},
		},
		MaxTokens:   900,
		Temperature: 0.2,
	})
	if err != nil {
		return assistantschema.AssistantImagePromptOptimizeResponse{}, err
	}

	optPrompt := clampText(res["prompt"], imagemodels.MaxPromptChars)
	if optPrompt == "" {
		return assistantschema.AssistantImagePromptOptimizeResponse{}, &coreerrors.DomainError{
			Status: http.StatusBadGateway,
			Detail: "AI Assistant returned an empty optimized prompt",
		}
	}
	cmpSummary := clampText(res["comparison_summary"], MaxDescriptionChars)
	if cmpSummary == "" {
		return assistantschema.AssistantImagePromptOptimizeResponse{}, &coreerrors.DomainError{
			Status: http.StatusBadGateway,
			Detail: "AI Assistant returned an empty comparison summary",
		}
	}

	genW := genPreview.SourceWidth
	if genW <= 0 {
		genW = genPreview.Width
	}
	genH := genPreview.SourceHeight
	if genH <= 0 {
		genH = genPreview.Height
	}
	return assistantschema.AssistantImagePromptOptimizeResponse{
		Prompt:            optPrompt,
		ComparisonSummary: cmpSummary,
		Warnings:          normalizeWarnings(res["warnings"]),
		Model:             visionModel,
		DurationMs:        cmpDurationMs,
		TemporaryImage: assistantschema.AssistantTemporaryImage{
			B64:        base64.StdEncoding.EncodeToString(generatedBytes),
			MimeType:   genMime,
			Width:      genW,
			Height:     genH,
			Model:      genModel,
			DurationMs: genDurationMs,
		},
	}, nil
}
