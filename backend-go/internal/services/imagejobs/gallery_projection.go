package imagejobs

import (
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/cdn"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/media"
	galleryschema "github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/gallery"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/generation"
)

func GalleryEntryJobImage(cfg *config.Config, entry *galleryschema.GalleryEntry) generation.GenerateJobImage {
	imgURL := ""
	if entry.ImageURL != nil && *entry.ImageURL != "" {
		imgURL = *entry.ImageURL
	} else if u, ok := media.ImageURLForFilename(cfg, entry.Filename, time.Now().UTC()); ok && u != "" {
		imgURL = u
	} else {
		imgURL = "/api/image/" + cdn.QuotePathSegment(entry.Filename)
	}
	diags := append([]string(nil), entry.Diagnostics...)
	if diags == nil {
		diags = []string{}
	}
	return generation.GenerateJobImage{
		ImageID:            entry.ID,
		ImageURL:           imgURL,
		Filename:           entry.Filename,
		ImageWidth:         entry.ImageWidth,
		ImageHeight:        entry.ImageHeight,
		SentPrompt:         entry.SentPrompt,
		RevisedPrompt:      entry.RevisedPrompt,
		ReportedSize:       entry.ReportedSize,
		ReportedQuality:    entry.ReportedQuality,
		UpstreamDurationMs: entry.UpstreamDurationMs,
		ChromaStatus:       entry.ChromaStatus,
		Diagnostics:        diags,
		PasteBack:          entry.PasteBack,
		PasteBackScale:     entry.PasteBackScale,
	}
}

// GalleryEntryJobResult builds the full persisted result object stored in image_job_units.result_json.

func GalleryEntryJobResult(cfg *config.Config, entry *galleryschema.GalleryEntry) map[string]any {
	img := GalleryEntryJobImage(cfg, entry)
	return map[string]any{
		"image_id":             img.ImageID,
		"image_url":            img.ImageURL,
		"filename":             img.Filename,
		"image_width":          entry.ImageWidth,
		"image_height":         entry.ImageHeight,
		"sent_prompt":          entry.SentPrompt,
		"revised_prompt":       entry.RevisedPrompt,
		"reported_size":        entry.ReportedSize,
		"reported_quality":     entry.ReportedQuality,
		"upstream_duration_ms": entry.UpstreamDurationMs,
		"chroma_status":        entry.ChromaStatus,
		"diagnostics":          img.Diagnostics,
		"paste_back":           entry.PasteBack,
		"paste_back_scale":     entry.PasteBackScale,
		"prompt":               entry.Prompt,
		"size":                 entry.Size,
		"model":                entry.Model,
		"quality":              entry.Quality,
		"output_format":        entry.OutputFormat,
		"output_compression":   entry.OutputCompression,
		"background":           entry.Background,
		"response_format":      entry.ResponseFormat,
		"api_path":             entry.APIPath,
		"api_preset_name":      entry.APIPresetName,
		"completed_at":         entry.CompletedAt,
	}
}

// RebuildRequest reconstructs a unit's validated GenerateRequest or EditRequest with n=1 and without _provider_snapshot.

func RebuildRequest(operation string, payload map[string]any) (*generation.GenerateRequest, *generation.EditRequest, error) {
	reqData := make(map[string]any, len(payload)+1)
	for k, v := range payload {
		if k == "_provider_snapshot" {
			continue
		}
		reqData[k] = v
	}
	reqData["n"] = 1
	if operation == "edit" {
		editReq, err := generation.ParseEditObject(reqData)
		if err != nil {
			return nil, nil, err
		}
		return &editReq.GenerateRequest, editReq, nil
	}
	genReq, err := generation.ParseGenerateObject(reqData)
	if err != nil {
		return nil, nil, err
	}
	return genReq, nil, nil
}

// GetPresetForUnit resolves the live preset record for unit by id, name, or active fallback.
// It also returns the loaded settings payload so callers can reuse it without a second load.
