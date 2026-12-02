package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strings"

	coreerrors "github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/errors"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/imagemodels"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/imaging"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/media"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/utils"
	assistantclient "github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/assistant"
	assistantschema "github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/assistant"
	galleryschema "github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/gallery"
	gallerystore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/gallery"
)

const imagePromptTargetRubric = `Analyze only the visible pixels in the attached image and reconstruct a faithful generation prompt.
Include: subject identity and action, overall color palette and color relationships, dominant and accent colors, artistic medium and rendering style, line quality, surface/material textures, composition and spatial relationships, lighting and mood.
If the image depicts a recognizable named character, mascot, or public figure, or an identifiable character from anime, manga, comics, games, film, or television, name the character and the source work or franchise directly in the prompt so downstream generators preserve identity, as visual content identification rather than as attribution of the input image's source. If the identity is uncertain, do not guess—describe the exact visual attributes instead.
Use high information density with concrete, visual wording as a single prompt in the requested language.
Do not invent unseen brands, artist names, exact camera or lens settings, or background stories. Do not create a separate negative prompt. Return valid JSON only.`

func imagePromptSystemPrompt(targetLang string) string {
	langInstr := "Write the prompt in English."
	if strings.TrimSpace(targetLang) == "zh-CN" {
		langInstr = "Write the prompt in Simplified Chinese (zh-CN)."
	}
	return langInstr + "\n\n" + imagePromptTargetRubric
}

func normalizeAnalysisMap(raw any) map[string]any {
	m, ok := raw.(map[string]any)
	if !ok {
		return map[string]any{}
	}
	return map[string]any{
		"subjects":    normalizeStringList(m["subjects"], 12, 200),
		"style":       clampText(m["style"], 500),
		"composition": clampText(m["composition"], 800),
		"lighting":    clampText(m["lighting"], 500),
		"colors":      normalizeStringList(m["colors"], 12, 120),
	}
}

func visionPreviewPayload(p imaging.VisionPreviewResult) map[string]any {
	return map[string]any{
		"mime_type":        p.MimeType,
		"width":            p.Width,
		"height":           p.Height,
		"source_width":     p.SourceWidth,
		"source_height":    p.SourceHeight,
		"source_has_alpha": p.SourceHasAlpha,
		"bytes":            p.Bytes,
	}
}

func previewDataURL(p imaging.VisionPreviewResult) string {
	return "data:" + p.MimeType + ";base64," + p.B64
}

func isSVGEntry(entry *galleryschema.GalleryEntry) bool {
	if entry == nil {
		return false
	}
	if strings.HasSuffix(strings.ToLower(strings.TrimSpace(entry.Filename)), ".svg") {
		return true
	}
	if entry.OutputFormat != nil && strings.EqualFold(strings.TrimSpace(*entry.OutputFormat), "svg") {
		return true
	}
	return false
}

func (s *Service) prepareGalleryPreview(ctx context.Context, imageID string) (*galleryschema.GalleryEntry, imaging.VisionPreviewResult, error) {
	entry, err := s.gallery.GetGalleryEntry(ctx, imageID)
	if err != nil {
		return nil, imaging.VisionPreviewResult{}, err
	}
	if entry == nil {
		return nil, imaging.VisionPreviewResult{}, &coreerrors.DomainError{
			Status: http.StatusNotFound,
			Detail: "Gallery entry not found",
		}
	}
	if isSVGEntry(entry) {
		return nil, imaging.VisionPreviewResult{}, &coreerrors.DomainError{
			Status: http.StatusBadRequest,
			Detail: "SVG images are not supported by vision assistant",
		}
	}
	imagesDir := ""
	if s.cfgStore != nil {
		if cfg := s.cfgStore.Load(); cfg != nil {
			imagesDir = cfg.ImagesDir
		}
	}
	imgPath, ok := media.SafeImagePath(imagesDir, entry.Filename)
	if !ok {
		return nil, imaging.VisionPreviewResult{}, &coreerrors.DomainError{
			Status: http.StatusNotFound,
			Detail: "Gallery image file not found",
		}
	}
	if info, serr := os.Stat(imgPath); serr != nil || !info.Mode().IsRegular() {
		return nil, imaging.VisionPreviewResult{}, &coreerrors.DomainError{
			Status: http.StatusNotFound,
			Detail: "Gallery image file not found",
		}
	}
	preview, err := s.visionPreviews.PreparePreviewFromPath(ctx, imgPath)
	if err != nil {
		return nil, imaging.VisionPreviewResult{}, err
	}
	return entry, preview, nil
}

// GetGalleryMetadata returns persisted AI metadata for imageID (or an empty metadata scaffold when absent).
func (s *Service) GetGalleryMetadata(ctx context.Context, imageID string) (assistantschema.AssistantGalleryMetadataResponse, error) {
	entry, err := s.gallery.GetGalleryEntry(ctx, imageID)
	if err != nil {
		return assistantschema.AssistantGalleryMetadataResponse{}, err
	}
	if entry == nil {
		return assistantschema.AssistantGalleryMetadataResponse{}, &coreerrors.DomainError{
			Status: http.StatusNotFound,
			Detail: "Gallery entry not found",
		}
	}
	row, err := s.gallery.GetAIMetadata(ctx, imageID)
	if err != nil {
		return assistantschema.AssistantGalleryMetadataResponse{}, err
	}
	if row == nil {
		return assistantschema.AssistantGalleryMetadataResponse{
			ImageID:  imageID,
			Analysis: map[string]any{},
		}, nil
	}
	analysis := map[string]any{}
	if strings.TrimSpace(row.AnalysisJSON) != "" {
		var parsed map[string]any
		if json.Unmarshal([]byte(row.AnalysisJSON), &parsed) == nil && parsed != nil {
			analysis = parsed
		}
	}
	return assistantschema.AssistantGalleryMetadataResponse{
		ImageID:     imageID,
		Description: row.Description,
		Prompt:      row.Prompt,
		Analysis:    analysis,
		Model:       row.Model,
		CreatedAt:   row.CreatedAt,
		UpdatedAt:   row.UpdatedAt,
	}, nil
}

// DescribeGalleryImage describes visible content for a gallery image without persisting metadata.
func (s *Service) DescribeGalleryImage(ctx context.Context, imageID string) (assistantschema.AssistantGalleryImageResponse, error) {
	rt, _, err := s.ResolveRuntime(ctx, true, false, nil)
	if err != nil {
		return assistantschema.AssistantGalleryImageResponse{}, err
	}
	_, preview, err := s.prepareGalleryPreview(ctx, imageID)
	if err != nil {
		return assistantschema.AssistantGalleryImageResponse{}, err
	}

	res, modelUsed, durMs, err := s.requestJSON(ctx, rt, assistantclient.RequestParams{
		SystemPrompt: "Describe the attached image preview concisely and accurately from its visible pixels only. Return valid JSON only.",
		UserPrompt: marshalCompact(map[string]any{
			"task":    "describe_gallery_image",
			"preview": visionPreviewPayload(preview),
		}),
		Schema: map[string]any{
			"description": "string",
			"warnings":    []string{"string"},
		},
		Images:      []assistantclient.ImageInput{{DataURL: previewDataURL(preview)}},
		MaxTokens:   700,
		Temperature: 0.2,
	})
	if err != nil {
		return assistantschema.AssistantGalleryImageResponse{}, err
	}
	desc := clampText(res["description"], MaxDescriptionChars)
	if desc == "" {
		return assistantschema.AssistantGalleryImageResponse{}, &coreerrors.DomainError{
			Status: http.StatusBadGateway,
			Detail: "AI Assistant returned an empty image description",
		}
	}
	return assistantschema.AssistantGalleryImageResponse{
		ImageID:     imageID,
		Description: desc,
		Prompt:      "",
		Analysis:    map[string]any{},
		Model:       modelUsed,
		DurationMs:  durMs,
		Persisted:   false,
	}, nil
}

// PromptGalleryImage reconstructs a generation prompt from visible pixels only without persisting metadata.
func (s *Service) PromptGalleryImage(ctx context.Context, imageID, targetLanguage string) (assistantschema.AssistantGalleryImageResponse, error) {
	rt, _, err := s.ResolveRuntime(ctx, true, false, nil)
	if err != nil {
		return assistantschema.AssistantGalleryImageResponse{}, err
	}
	_, preview, err := s.prepareGalleryPreview(ctx, imageID)
	if err != nil {
		return assistantschema.AssistantGalleryImageResponse{}, err
	}

	lang := "en"
	if strings.TrimSpace(targetLanguage) == "zh-CN" {
		lang = "zh-CN"
	}
	res, modelUsed, durMs, err := s.requestJSON(ctx, rt, assistantclient.RequestParams{
		SystemPrompt: imagePromptSystemPrompt(lang),
		UserPrompt: marshalCompact(map[string]any{
			"task":            "prompt_gallery_image",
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
		return assistantschema.AssistantGalleryImageResponse{}, err
	}
	prompt := clampText(res["prompt"], imagemodels.MaxPromptChars)
	if prompt == "" {
		return assistantschema.AssistantGalleryImageResponse{}, &coreerrors.DomainError{
			Status: http.StatusBadGateway,
			Detail: "AI Assistant returned an empty image prompt",
		}
	}
	return assistantschema.AssistantGalleryImageResponse{
		ImageID:     imageID,
		Description: "",
		Prompt:      prompt,
		Analysis:    map[string]any{},
		Model:       modelUsed,
		DurationMs:  durMs,
		Persisted:   false,
	}, nil
}

// AnalyzeGalleryImage analyzes one gallery image using runtime resolution and persists gallery_ai_metadata.
func (s *Service) AnalyzeGalleryImage(ctx context.Context, imageID, targetLanguage string) (assistantschema.AssistantGalleryImageResponse, error) {
	rt, _, err := s.ResolveRuntime(ctx, true, false, nil)
	if err != nil {
		return assistantschema.AssistantGalleryImageResponse{}, err
	}
	return s.AnalyzeGalleryImageWithRuntime(ctx, rt, imageID, targetLanguage, true)
}

// AnalyzeGalleryImageWithRuntime runs structured vision analysis with a caller-supplied runtime.
func (s *Service) AnalyzeGalleryImageWithRuntime(
	ctx context.Context,
	rt AssistantRuntime,
	imageID string,
	targetLanguage string,
	persist bool,
) (assistantschema.AssistantGalleryImageResponse, error) {
	_, preview, err := s.prepareGalleryPreview(ctx, imageID)
	if err != nil {
		return assistantschema.AssistantGalleryImageResponse{}, err
	}

	lang := "en"
	if strings.TrimSpace(targetLanguage) == "zh-CN" {
		lang = "zh-CN"
	}
	res, modelUsed, durMs, err := s.requestJSON(ctx, rt, assistantclient.RequestParams{
		SystemPrompt: imagePromptSystemPrompt(lang) + "\nAlso provide a concise visual description and structured analysis fields.",
		UserPrompt: marshalCompact(map[string]any{
			"task":            "analyze_gallery_image",
			"target_language": lang,
			"preview":         visionPreviewPayload(preview),
		}),
		Schema: map[string]any{
			"description": "string",
			"prompt":      "string",
			"analysis": map[string]any{
				"subjects":    []string{"string"},
				"style":       "string",
				"composition": "string",
				"lighting":    "string",
				"colors":      []string{"string"},
			},
			"warnings": []string{"string"},
		},
		Images:      []assistantclient.ImageInput{{DataURL: previewDataURL(preview)}},
		MaxTokens:   1200,
		Temperature: 0.2,
	})
	if err != nil {
		return assistantschema.AssistantGalleryImageResponse{}, err
	}
	desc := clampText(res["description"], MaxDescriptionChars)
	prompt := clampText(res["prompt"], imagemodels.MaxPromptChars)
	if desc == "" || prompt == "" {
		return assistantschema.AssistantGalleryImageResponse{}, &coreerrors.DomainError{
			Status: http.StatusBadGateway,
			Detail: "AI Assistant returned an empty image prompt",
		}
	}
	analysis := normalizeAnalysisMap(res["analysis"])
	if persist {
		anaBytes, _ := utils.MarshalNoEscapeHTML(analysis)
		if err := s.gallery.UpsertAIMetadata(ctx, imageID, desc, prompt, string(anaBytes), modelUsed, s.now()); err != nil {
			if errors.Is(err, gallerystore.ErrGalleryEntryMissing) {
				return assistantschema.AssistantGalleryImageResponse{}, &coreerrors.DomainError{
					Status: http.StatusNotFound,
					Detail: "Gallery entry not found",
				}
			}
			return assistantschema.AssistantGalleryImageResponse{}, err
		}
	}
	return assistantschema.AssistantGalleryImageResponse{
		ImageID:     imageID,
		Description: desc,
		Prompt:      prompt,
		Analysis:    analysis,
		Model:       modelUsed,
		DurationMs:  durMs,
		Persisted:   persist,
	}, nil
}
