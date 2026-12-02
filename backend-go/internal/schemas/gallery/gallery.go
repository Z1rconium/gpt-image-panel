package gallery

import (
	"fmt"
	"strings"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/validate"
)

// GalleryEntry mirrors backend/app/schemas/gallery.py:GalleryEntry with identical field order and nullability.
type GalleryEntry struct {
	ID                 string   `json:"id"`
	Prompt             string   `json:"prompt"`
	Size               string   `json:"size"`
	Filename           string   `json:"filename"`
	ImageURL           *string  `json:"image_url"`
	ThumbnailFilename  *string  `json:"thumbnail_filename"`
	ThumbnailURL       *string  `json:"thumbnail_url"`
	ThumbnailStatus    string   `json:"thumbnail_status"`
	CreatedAt          string   `json:"created_at"`
	CompletedAt        *string  `json:"completed_at"`
	ImageWidth         *int     `json:"image_width"`
	ImageHeight        *int     `json:"image_height"`
	SentPrompt         *string  `json:"sent_prompt"`
	RevisedPrompt      *string  `json:"revised_prompt"`
	ReportedSize       *string  `json:"reported_size"`
	ReportedQuality    *string  `json:"reported_quality"`
	UpstreamDurationMs *int     `json:"upstream_duration_ms"`
	ChromaStatus       *string  `json:"chroma_status"`
	Diagnostics        []string `json:"diagnostics"`
	Model              *string  `json:"model"`
	Quality            *string  `json:"quality"`
	OutputFormat       *string  `json:"output_format"`
	OutputCompression  *int     `json:"output_compression"`
	Complexity         *string  `json:"complexity"`
	FrameCount         *int     `json:"frame_count"`
	FrameDurationMs    *int     `json:"frame_duration_ms"`
	MarkupApplied      *bool    `json:"markup_applied"`
	Background         *string  `json:"background"`
	ResponseFormat     *string  `json:"response_format"`
	SafetyIdentifier   *string  `json:"safety_identifier"`
	N                  *int     `json:"n"`
	APIPath            *string  `json:"api_path"`
	APIPresetName      *string  `json:"api_preset_name"`
	Duration           *string  `json:"duration"`
	Favorite           bool     `json:"favorite"`
	Bytes              *int64   `json:"bytes"`
	MaskCoverage       *float64 `json:"mask_coverage"`
	PasteBack          *string  `json:"paste_back"`
	PasteBackScale     *float64 `json:"paste_back_scale"`
}

// GalleryThumbnailState mirrors GalleryThumbnailState.
type GalleryThumbnailState struct {
	ID                string  `json:"id"`
	ThumbnailFilename *string `json:"thumbnail_filename"`
	ThumbnailURL      *string `json:"thumbnail_url"`
	ThumbnailStatus   string  `json:"thumbnail_status"`
}

// GalleryFilterOptions mirrors GalleryFilterOptions.
type GalleryFilterOptions struct {
	Models  []string `json:"models"`
	Presets []string `json:"presets"`
	Sizes   []string `json:"sizes"`
}

// GalleryResponse mirrors GalleryResponse.
type GalleryResponse struct {
	Total         int                  `json:"total"`
	TotalBytes    int64                `json:"total_bytes"`
	Page          int                  `json:"page"`
	PageSize      int                  `json:"page_size"`
	TotalPages    int                  `json:"total_pages"`
	HasPrev       bool                 `json:"has_prev"`
	HasNext       bool                 `json:"has_next"`
	NextCursor    *string              `json:"next_cursor"`
	PrevCursor    *string              `json:"prev_cursor"`
	Images        []GalleryEntry       `json:"images"`
	FilterOptions GalleryFilterOptions `json:"filter_options"`
}

// GalleryCollection mirrors GalleryCollection.
type GalleryCollection struct {
	ID            string  `json:"id"`
	Name          string  `json:"name"`
	AssetAlias    *string `json:"asset_alias"`
	Position      int     `json:"position"`
	IsDefault     bool    `json:"is_default"`
	ImageCount    int     `json:"image_count"`
	CoverImageID  *string `json:"cover_image_id"`
	CoverFilename *string `json:"cover_filename"`
	CreatedAt     string  `json:"created_at"`
	UpdatedAt     string  `json:"updated_at"`
}

// GalleryCollectionReferencesResponse mirrors GalleryCollectionReferencesResponse.
type GalleryCollectionReferencesResponse struct {
	Collection         GalleryCollection `json:"collection"`
	Images             []GalleryEntry    `json:"images"`
	ItemIDs            []string          `json:"item_ids"`
	TotalCount         int               `json:"total_count"`
	SkippedUnsupported int               `json:"skipped_unsupported"`
}

// GalleryImageCollectionsResponse mirrors GalleryImageCollectionsResponse.
type GalleryImageCollectionsResponse struct {
	ImageID       string   `json:"image_id"`
	CollectionIDs []string `json:"collection_ids"`
}

// GallerySearchRequest mirrors GallerySearchRequest.
type GallerySearchRequest struct {
	Prompt               *string
	Model                *string
	Preset               *string
	Size                 *string
	DateFrom             *string
	DateTo               *string
	Favorite             *bool
	MaskOnly             *bool
	CollectionID         *string
	Page                 int
	PageSize             int
	IncludeTotalBytes    bool
	IncludeCounts        bool
	IncludeFilterOptions bool
	Cursor               *string
	Direction            string
}

// GalleryThumbnailStatusRequest mirrors GalleryThumbnailStatusRequest.
type GalleryThumbnailStatusRequest struct {
	IDs []string
}

// DecodeGallerySearchRequest strictly validates POST /api/gallery/search payloads.
func DecodeGallerySearchRequest(raw []byte) (GallerySearchRequest, *validate.ValidationErrors) {
	errs := &validate.ValidationErrors{}
	obj, err := validate.DecodeJSONObject(raw)
	if err != nil {
		errs.Add("Input should be a valid dictionary or object to extract fields from")
		return GallerySearchRequest{}, errs
	}

	req := GallerySearchRequest{
		Page:                 1,
		PageSize:             9,
		IncludeCounts:        true,
		IncludeFilterOptions: true,
		Direction:            "next",
	}

	optStr := func(key string, maxLen int, target **string) {
		v, ok := obj[key]
		if !ok || v == nil {
			return
		}
		if s, ok := validate.AsString(v, []string{key}, errs); ok {
			if validate.CheckStringBounds(s, 0, maxLen, nil, []string{key}, errs) {
				*target = &s
			}
		}
	}
	optStr("prompt", 4000, &req.Prompt)
	optStr("model", 200, &req.Model)
	optStr("preset", 200, &req.Preset)
	optStr("size", 64, &req.Size)
	optStr("date_from", 64, &req.DateFrom)
	optStr("date_to", 64, &req.DateTo)
	optStr("collection_id", 128, &req.CollectionID)
	optStr("cursor", 512, &req.Cursor)

	if v, ok := obj["favorite"]; ok && v != nil {
		if b, ok := validate.AsBoolLax(v, []string{"favorite"}, errs); ok {
			req.Favorite = &b
		}
	}
	if v, ok := obj["mask_only"]; ok && v != nil {
		if b, ok := validate.AsBoolLax(v, []string{"mask_only"}, errs); ok {
			req.MaskOnly = &b
		}
	}
	if v, ok := obj["page"]; ok && v != nil {
		if p, ok := validate.AsIntLax(v, []string{"page"}, errs); ok {
			if validate.CheckIntBounds(p, 1, 0, true, false, []string{"page"}, errs) {
				req.Page = int(p)
			}
		}
	}
	if v, ok := obj["page_size"]; ok && v != nil {
		if ps, ok := validate.AsIntLax(v, []string{"page_size"}, errs); ok {
			if validate.CheckIntBounds(ps, 1, 100, true, true, []string{"page_size"}, errs) {
				req.PageSize = int(ps)
			}
		}
	}
	if v, ok := obj["include_total_bytes"]; ok && v != nil {
		if b, ok := validate.AsBoolLax(v, []string{"include_total_bytes"}, errs); ok {
			req.IncludeTotalBytes = b
		}
	}
	if v, ok := obj["include_counts"]; ok && v != nil {
		if b, ok := validate.AsBoolLax(v, []string{"include_counts"}, errs); ok {
			req.IncludeCounts = b
		}
	}
	if v, ok := obj["include_filter_options"]; ok && v != nil {
		if b, ok := validate.AsBoolLax(v, []string{"include_filter_options"}, errs); ok {
			req.IncludeFilterOptions = b
		}
	}
	if v, ok := obj["direction"]; ok && v != nil {
		if s, ok := validate.AsString(v, []string{"direction"}, errs); ok {
			if validate.CheckStringBounds(s, 0, 8, nil, []string{"direction"}, errs) {
				req.Direction = s
			}
		}
	}

	allowed := map[string]struct{}{
		"prompt":                 {},
		"model":                  {},
		"preset":                 {},
		"size":                   {},
		"date_from":              {},
		"date_to":                {},
		"favorite":               {},
		"mask_only":              {},
		"collection_id":          {},
		"page":                   {},
		"page_size":              {},
		"include_total_bytes":    {},
		"include_counts":         {},
		"include_filter_options": {},
		"cursor":                 {},
		"direction":              {},
	}
	validate.CheckAllowedFields(obj, allowed, nil, errs)
	if errs.HasErrors() {
		return GallerySearchRequest{}, errs
	}
	return req, nil
}

// DecodeGalleryThumbnailStatusRequest strictly validates POST /api/gallery/thumbnails/status payloads.
func DecodeGalleryThumbnailStatusRequest(raw []byte) (GalleryThumbnailStatusRequest, *validate.ValidationErrors) {
	errs := &validate.ValidationErrors{}
	obj, err := validate.DecodeJSONObject(raw)
	if err != nil {
		errs.Add("Input should be a valid dictionary or object to extract fields from")
		return GalleryThumbnailStatusRequest{}, errs
	}

	var req GalleryThumbnailStatusRequest
	if v, ok := obj["ids"]; !ok {
		errs.Add("Field required", "ids")
	} else {
		arr, ok := v.([]any)
		if !ok {
			errs.Add("Input should be a valid list", "ids")
		} else {
			rawIDs := make([]string, 0, len(arr))
			itemErrs := false
			for i, item := range arr {
				loc := []string{"ids", fmt.Sprintf("%d", i)}
				s, ok := validate.AsString(item, loc, errs)
				if !ok {
					itemErrs = true
					continue
				}
				if !validate.CheckStringBounds(s, 1, 128, nil, loc, errs) {
					itemErrs = true
					continue
				}
				rawIDs = append(rawIDs, s)
			}
			if !itemErrs {
				if len(rawIDs) < 1 {
					errs.Add("List should have at least 1 item after validation, not 0", "ids")
				} else if len(rawIDs) > 100 {
					errs.Add(fmt.Sprintf("List should have at most 100 items after validation, not %d", len(rawIDs)), "ids")
				} else {
					seen := make(map[string]struct{}, len(rawIDs))
					cleaned := make([]string, 0, len(rawIDs))
					dup := false
					for _, rawID := range rawIDs {
						trimmed := strings.TrimSpace(rawID)
						if trimmed == "" {
							continue
						}
						if _, exists := seen[trimmed]; exists {
							dup = true
							break
						}
						seen[trimmed] = struct{}{}
						cleaned = append(cleaned, trimmed)
					}
					if dup {
						errs.Add("ids must not contain duplicates", "ids")
					} else {
						req.IDs = cleaned
					}
				}
			}
		}
	}

	validate.CheckAllowedFields(obj, map[string]struct{}{"ids": {}}, nil, errs)
	if errs.HasErrors() {
		return GalleryThumbnailStatusRequest{}, errs
	}
	return req, nil
}
