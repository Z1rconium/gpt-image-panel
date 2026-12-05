package gallery

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/validate"
)

var aliasDisallowedPrefixRe = regexp.MustCompile(`(?i)^(?:round-[0-9]+|第?[0-9]+轮图)`)

// GalleryFavoriteRequest mirrors backend/app/schemas/gallery.py:GalleryFavoriteRequest.
type GalleryFavoriteRequest struct {
	Favorite bool `json:"favorite"`
}

// GallerySelectionFilterRequest mirrors backend/app/schemas/gallery.py:GallerySelectionFilterRequest.
type GallerySelectionFilterRequest struct {
	Prompt       *string `json:"prompt"`
	Model        *string `json:"model"`
	Preset       *string `json:"preset"`
	Size         *string `json:"size"`
	DateFrom     *string `json:"date_from"`
	DateTo       *string `json:"date_to"`
	Favorite     *bool   `json:"favorite"`
	MaskOnly     *bool   `json:"mask_only"`
	CollectionID *string `json:"collection_id"`
}

// GallerySelectionTokenRequest mirrors GallerySelectionTokenRequest.
type GallerySelectionTokenRequest struct {
	Filters GallerySelectionFilterRequest `json:"filters"`
}

// GallerySelectionTokenResponse mirrors GallerySelectionTokenResponse.
type GallerySelectionTokenResponse struct {
	SelectionToken string `json:"selection_token"`
	Count          int    `json:"count"`
	ExpiresAt      string `json:"expires_at"`
}

// GalleryBatchRequest mirrors GalleryBatchRequest.
type GalleryBatchRequest struct {
	IDs            []string `json:"ids"`
	SelectionToken *string  `json:"selection_token"`
}

// GalleryBatchFavoriteRequest mirrors GalleryBatchFavoriteRequest.
type GalleryBatchFavoriteRequest struct {
	IDs            []string `json:"ids"`
	SelectionToken *string  `json:"selection_token"`
	Favorite       bool     `json:"favorite"`
}

// GalleryBatchResponse mirrors GalleryBatchResponse.
type GalleryBatchResponse struct {
	Status         string   `json:"status"`
	Count          int      `json:"count"`
	FileCount      int      `json:"file_count"`
	RequestedCount int      `json:"requested_count"`
	UpdatedCount   int      `json:"updated_count"`
	MissingCount   int      `json:"missing_count"`
	MissingIDs     []string `json:"missing_ids"`
}

// GalleryCollectionCreateRequest mirrors GalleryCollectionCreateRequest.
type GalleryCollectionCreateRequest struct {
	Name string `json:"name"`
}

// GalleryCollectionUpdateRequest mirrors GalleryCollectionUpdateRequest with tri-state AssetAliasSet tracking.
type GalleryCollectionUpdateRequest struct {
	Name          *string
	IsDefault     *bool
	AssetAlias    *string
	AssetAliasSet bool
}

// GalleryCollectionOrderRequest mirrors GalleryCollectionOrderRequest.
type GalleryCollectionOrderRequest struct {
	IDs []string `json:"ids"`
}

// GalleryCollectionItemsOrderRequest mirrors GalleryCollectionItemsOrderRequest.
type GalleryCollectionItemsOrderRequest struct {
	IDs []string `json:"ids"`
}

// GalleryCollectionItemsResponse mirrors GalleryCollectionItemsResponse.
type GalleryCollectionItemsResponse struct {
	Collection   GalleryCollection `json:"collection"`
	ChangedCount int               `json:"changed_count"`
}

// GalleryExportRequest mirrors GalleryExportRequest.
type GalleryExportRequest struct {
	IDs            []string `json:"ids"`
	SelectionToken *string  `json:"selection_token"`
	CollectionID   *string  `json:"collection_id"`
}

// GallerySyncRequest mirrors GallerySyncRequest.
type GallerySyncRequest struct {
	FullReconcile bool `json:"full_reconcile"`
	DryRun        bool `json:"dry_run"`
}

// GalleryExportJobStatus mirrors GalleryExportJobStatus.
type GalleryExportJobStatus struct {
	JobID          string  `json:"job_id"`
	Status         string  `json:"status"`
	Stage          *string `json:"stage"`
	Message        *string `json:"message"`
	Progress       int     `json:"progress"`
	Filename       *string `json:"filename"`
	DownloadURL    *string `json:"download_url"`
	RequestedCount int     `json:"requested_count"`
	ProcessedCount int     `json:"processed_count"`
	ExportedCount  int     `json:"exported_count"`
	MissingCount   int     `json:"missing_count"`
	BytesTotal     int64   `json:"bytes_total"`
	BytesWritten   int64   `json:"bytes_written"`
	CreatedAt      *string `json:"created_at"`
	UpdatedAt      *string `json:"updated_at"`
	Error          *string `json:"error"`
}

// GallerySyncJobStatus mirrors GallerySyncJobStatus.
type GallerySyncJobStatus struct {
	JobID                string  `json:"job_id"`
	Status               string  `json:"status"`
	Stage                *string `json:"stage"`
	Message              *string `json:"message"`
	Progress             int     `json:"progress"`
	CreatedAt            *string `json:"created_at"`
	UpdatedAt            *string `json:"updated_at"`
	Error                *string `json:"error"`
	TotalCount           int64   `json:"total_count"`
	ComparedCount        int64   `json:"compared_count"`
	UploadedCount        int64   `json:"uploaded_count"`
	PendingUploadCount   int64   `json:"pending_upload_count"`
	SkippedExistingCount int64   `json:"skipped_existing_count"`
	MissingLocalCount    int64   `json:"missing_local_count"`
	FailedCount          int64   `json:"failed_count"`
	BytesTotal           int64   `json:"bytes_total"`
	BytesUploaded        int64   `json:"bytes_uploaded"`
	DryRun               bool    `json:"dry_run"`
	CheckpointFilename   *string `json:"checkpoint_filename"`
}

// GalleryImportJobStatus mirrors GalleryImportJobStatus.
type GalleryImportJobStatus struct {
	JobID          string  `json:"job_id"`
	Status         string  `json:"status"`
	Stage          *string `json:"stage"`
	Message        *string `json:"message"`
	Progress       int     `json:"progress"`
	RequestedCount int     `json:"requested_count"`
	ProcessedCount int     `json:"processed_count"`
	ImportedCount  int     `json:"imported_count"`
	SkippedCount   int     `json:"skipped_count"`
	CreatedAt      *string `json:"created_at"`
	UpdatedAt      *string `json:"updated_at"`
	Error          *string `json:"error"`
}

// NormalizeCollectionName collapses whitespace and checks 1..60 rune length.
func NormalizeCollectionName(value string) (string, error) {
	name := strings.Join(strings.Fields(value), " ")
	if name == "" {
		return "", errors.New("Collection name must not be empty")
	}
	if len([]rune(name)) > 60 {
		return "", errors.New("Collection name must be at most 60 characters")
	}
	return name, nil
}

func isValidAliasChar(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsNumber(r) || r == '_' || r == '-'
}

// NormalizeAssetAlias trims, validates <=32 runes and identifier characters, and forbids round-* prefixes.
func NormalizeAssetAlias(value *string) (*string, error) {
	if value == nil {
		return nil, nil
	}
	alias := strings.TrimSpace(*value)
	if alias == "" {
		return nil, nil
	}
	if len([]rune(alias)) > 32 {
		return nil, errors.New("Asset alias must be at most 32 characters")
	}
	for _, r := range alias {
		if !isValidAliasChar(r) {
			return nil, errors.New("Asset alias may only contain letters, numbers, underscores, and hyphens")
		}
	}
	if aliasDisallowedPrefixRe.MatchString(alias) {
		return nil, errors.New("Asset alias must not conflict with round references")
	}
	return &alias, nil
}

func decodeShortIDList(v any, field string, minItems, maxItems int, requireNonEmptyTrimmed, allowDuplicates bool, errs *validate.ValidationErrors) ([]string, bool) {
	arr, ok := v.([]any)
	if !ok {
		errs.Add("Input should be a valid list", field)
		return nil, false
	}
	rawIDs := make([]string, 0, len(arr))
	itemErrs := false
	for i, item := range arr {
		loc := []string{field, fmt.Sprintf("%d", i)}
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
	if itemErrs {
		return nil, false
	}
	if maxItems > 0 && len(rawIDs) > maxItems {
		errs.Add(fmt.Sprintf("List should have at most %d items after validation, not %d", maxItems, len(rawIDs)), field)
		return nil, false
	}
	if requireNonEmptyTrimmed {
		cleaned := make([]string, 0, len(rawIDs))
		for _, id := range rawIDs {
			trimmed := strings.TrimSpace(id)
			if trimmed != "" {
				cleaned = append(cleaned, trimmed)
			}
		}
		if len(cleaned) == 0 {
			errs.Add("ids must include at least one gallery entry id", field)
			return nil, false
		}
		rawIDs = cleaned
	}
	if minItems > 0 && len(rawIDs) < minItems {
		errs.Add(fmt.Sprintf("List should have at least %d item after validation, not %d", minItems, len(rawIDs)), field)
		return nil, false
	}
	if !allowDuplicates {
		seen := make(map[string]struct{}, len(rawIDs))
		for _, id := range rawIDs {
			if _, dup := seen[id]; dup {
				errs.Add("ids must not contain duplicates", field)
				return nil, false
			}
			seen[id] = struct{}{}
		}
	}
	return rawIDs, true
}

func decodeSelectionToken(obj map[string]any, errs *validate.ValidationErrors) *string {
	v, ok := obj["selection_token"]
	if !ok || v == nil {
		return nil
	}
	s, ok := validate.AsString(v, []string{"selection_token"}, errs)
	if !ok {
		return nil
	}
	if !validate.CheckStringBounds(s, 1, 128, nil, []string{"selection_token"}, errs) {
		return nil
	}
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return nil
	}
	return &trimmed
}

// DecodeGalleryFavoriteRequest strictly validates PATCH /api/gallery/{id}/favorite.
func DecodeGalleryFavoriteRequest(raw []byte) (GalleryFavoriteRequest, *validate.ValidationErrors) {
	errs := validate.NewJSONErrors(raw)
	obj, err := validate.DecodeJSONObject(raw)
	if err != nil {
		errs.Add("Input should be a valid dictionary or object to extract fields from")
		return GalleryFavoriteRequest{}, errs
	}
	var req GalleryFavoriteRequest
	if v, ok := obj["favorite"]; !ok {
		errs.Add("Field required", "favorite")
	} else if b, ok := validate.AsBoolLax(v, []string{"favorite"}, errs); ok {
		req.Favorite = b
	}
	validate.CheckAllowedFields(obj, map[string]struct{}{"favorite": {}}, nil, errs)
	if errs.HasErrors() {
		return GalleryFavoriteRequest{}, errs
	}
	return req, nil
}

var selectionFilterAllowedFields = map[string]struct{}{
	"prompt":        {},
	"model":         {},
	"preset":        {},
	"size":          {},
	"date_from":     {},
	"date_to":       {},
	"favorite":      {},
	"mask_only":     {},
	"collection_id": {},
}

func decodeSelectionFilterObject(obj map[string]any, prefix []string, errs *validate.ValidationErrors) GallerySelectionFilterRequest {
	var f GallerySelectionFilterRequest
	optStr := func(key string, maxLen int, target **string) {
		v, ok := obj[key]
		if !ok || v == nil {
			return
		}
		loc := append(append([]string{}, prefix...), key)
		if s, ok := validate.AsString(v, loc, errs); ok {
			if validate.CheckStringBounds(s, 0, maxLen, nil, loc, errs) {
				*target = &s
			}
		}
	}
	optStr("prompt", 4000, &f.Prompt)
	optStr("model", 200, &f.Model)
	optStr("preset", 200, &f.Preset)
	optStr("size", 64, &f.Size)
	optStr("date_from", 64, &f.DateFrom)
	optStr("date_to", 64, &f.DateTo)
	optStr("collection_id", 128, &f.CollectionID)
	if v, ok := obj["favorite"]; ok && v != nil {
		loc := append(append([]string{}, prefix...), "favorite")
		if b, ok := validate.AsBoolLax(v, loc, errs); ok {
			f.Favorite = &b
		}
	}
	if v, ok := obj["mask_only"]; ok && v != nil {
		loc := append(append([]string{}, prefix...), "mask_only")
		if b, ok := validate.AsBoolLax(v, loc, errs); ok {
			f.MaskOnly = &b
		}
	}
	validate.CheckAllowedFields(obj, selectionFilterAllowedFields, prefix, errs)
	return f
}

// DecodeGallerySelectionTokenRequest strictly validates POST /api/gallery/batch/selection-tokens.
func DecodeGallerySelectionTokenRequest(raw []byte) (GallerySelectionTokenRequest, *validate.ValidationErrors) {
	errs := validate.NewJSONErrors(raw)
	obj, err := validate.DecodeJSONObject(raw)
	if err != nil {
		errs.Add("Input should be a valid dictionary or object to extract fields from")
		return GallerySelectionTokenRequest{}, errs
	}
	var req GallerySelectionTokenRequest
	if v, ok := obj["filters"]; ok && v != nil {
		subObj, ok := v.(map[string]any)
		if !ok {
			errs.Add("Input should be a valid dictionary or object to extract fields from", "filters")
		} else {
			req.Filters = decodeSelectionFilterObject(subObj, []string{"filters"}, errs)
		}
	}
	validate.CheckAllowedFields(obj, map[string]struct{}{"filters": {}}, nil, errs)
	if errs.HasErrors() {
		return GallerySelectionTokenRequest{}, errs
	}
	return req, nil
}

// DecodeGalleryBatchRequest strictly validates GalleryBatchRequest (ids XOR selection_token).
func DecodeGalleryBatchRequest(raw []byte) (GalleryBatchRequest, *validate.ValidationErrors) {
	errs := validate.NewJSONErrors(raw)
	obj, err := validate.DecodeJSONObject(raw)
	if err != nil {
		errs.Add("Input should be a valid dictionary or object to extract fields from")
		return GalleryBatchRequest{}, errs
	}
	req := decodeBatchCommon(obj, errs)
	validate.CheckAllowedFields(obj, map[string]struct{}{"ids": {}, "selection_token": {}}, nil, errs)
	if errs.HasErrors() {
		return GalleryBatchRequest{}, errs
	}
	return req, nil
}

func decodeBatchCommon(obj map[string]any, errs *validate.ValidationErrors) GalleryBatchRequest {
	var req GalleryBatchRequest
	if v, ok := obj["ids"]; ok && v != nil {
		if ids, ok := decodeShortIDList(v, "ids", 0, 1000, true, false, errs); ok {
			req.IDs = ids
		}
	}
	req.SelectionToken = decodeSelectionToken(obj, errs)
	if !errs.HasErrors() {
		hasIDs := len(req.IDs) > 0
		hasTok := req.SelectionToken != nil && *req.SelectionToken != ""
		if hasIDs == hasTok {
			errs.Add("Provide exactly one of ids or selection_token")
		}
	}
	return req
}

// DecodeGalleryBatchFavoriteRequest strictly validates PATCH /api/gallery/batch/favorite.
func DecodeGalleryBatchFavoriteRequest(raw []byte) (GalleryBatchFavoriteRequest, *validate.ValidationErrors) {
	errs := validate.NewJSONErrors(raw)
	obj, err := validate.DecodeJSONObject(raw)
	if err != nil {
		errs.Add("Input should be a valid dictionary or object to extract fields from")
		return GalleryBatchFavoriteRequest{}, errs
	}
	base := decodeBatchCommon(obj, errs)
	var fav bool
	if v, ok := obj["favorite"]; !ok {
		errs.Add("Field required", "favorite")
	} else if b, ok := validate.AsBoolLax(v, []string{"favorite"}, errs); ok {
		fav = b
	}
	validate.CheckAllowedFields(obj, map[string]struct{}{"ids": {}, "selection_token": {}, "favorite": {}}, nil, errs)
	if errs.HasErrors() {
		return GalleryBatchFavoriteRequest{}, errs
	}
	return GalleryBatchFavoriteRequest{
		IDs:            base.IDs,
		SelectionToken: base.SelectionToken,
		Favorite:       fav,
	}, nil
}

// DecodeGalleryCollectionCreateRequest strictly validates POST /api/gallery/collections.
func DecodeGalleryCollectionCreateRequest(raw []byte) (GalleryCollectionCreateRequest, *validate.ValidationErrors) {
	errs := validate.NewJSONErrors(raw)
	obj, err := validate.DecodeJSONObject(raw)
	if err != nil {
		errs.Add("Input should be a valid dictionary or object to extract fields from")
		return GalleryCollectionCreateRequest{}, errs
	}
	var req GalleryCollectionCreateRequest
	if v, ok := obj["name"]; !ok {
		errs.Add("Field required", "name")
	} else if s, ok := validate.AsString(v, []string{"name"}, errs); ok {
		if validate.CheckStringBounds(s, 0, 200, nil, []string{"name"}, errs) {
			norm, nerr := NormalizeCollectionName(s)
			if nerr != nil {
				errs.Add(nerr.Error(), "name")
			} else {
				req.Name = norm
			}
		}
	}
	validate.CheckAllowedFields(obj, map[string]struct{}{"name": {}}, nil, errs)
	if errs.HasErrors() {
		return GalleryCollectionCreateRequest{}, errs
	}
	return req, nil
}

// DecodeGalleryCollectionUpdateRequest strictly validates PATCH /api/gallery/collections/{id}.
func DecodeGalleryCollectionUpdateRequest(raw []byte) (GalleryCollectionUpdateRequest, *validate.ValidationErrors) {
	errs := validate.NewJSONErrors(raw)
	obj, err := validate.DecodeJSONObject(raw)
	if err != nil {
		errs.Add("Input should be a valid dictionary or object to extract fields from")
		return GalleryCollectionUpdateRequest{}, errs
	}
	var req GalleryCollectionUpdateRequest
	if v, ok := obj["name"]; ok && v != nil {
		if s, ok := validate.AsString(v, []string{"name"}, errs); ok {
			if validate.CheckStringBounds(s, 0, 200, nil, []string{"name"}, errs) {
				norm, nerr := NormalizeCollectionName(s)
				if nerr != nil {
					errs.Add(nerr.Error(), "name")
				} else {
					req.Name = &norm
				}
			}
		}
	}
	if v, ok := obj["is_default"]; ok && v != nil {
		if b, ok := validate.AsBoolLax(v, []string{"is_default"}, errs); ok {
			req.IsDefault = &b
		}
	}
	if v, ok := obj["asset_alias"]; ok {
		req.AssetAliasSet = true
		if v != nil {
			if s, ok := validate.AsString(v, []string{"asset_alias"}, errs); ok {
				trimmed := strings.TrimSpace(s)
				if validate.CheckStringBounds(trimmed, 0, 32, nil, []string{"asset_alias"}, errs) {
					norm, nerr := NormalizeAssetAlias(&trimmed)
					if nerr != nil {
						errs.Add(nerr.Error(), "asset_alias")
					} else {
						req.AssetAlias = norm
					}
				}
			}
		}
	}
	validate.CheckAllowedFields(obj, map[string]struct{}{"name": {}, "is_default": {}, "asset_alias": {}}, nil, errs)
	if errs.HasErrors() {
		return GalleryCollectionUpdateRequest{}, errs
	}
	return req, nil
}

// DecodeIDOrderRequest strictly validates PUT /api/gallery/collections/order and /items/order.
func DecodeIDOrderRequest(raw []byte) ([]string, *validate.ValidationErrors) {
	errs := validate.NewJSONErrors(raw)
	obj, err := validate.DecodeJSONObject(raw)
	if err != nil {
		errs.Add("Input should be a valid dictionary or object to extract fields from")
		return nil, errs
	}
	ids := []string{}
	if v, ok := obj["ids"]; ok && v != nil {
		if decoded, ok := decodeShortIDList(v, "ids", 0, 1000, false, false, errs); ok {
			ids = decoded
		}
	}
	validate.CheckAllowedFields(obj, map[string]struct{}{"ids": {}}, nil, errs)
	if errs.HasErrors() {
		return nil, errs
	}
	return ids, nil
}

// DecodeGalleryExportRequest strictly validates optional POST /api/gallery/export-jobs body.
func DecodeGalleryExportRequest(raw []byte) (GalleryExportRequest, *validate.ValidationErrors) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return GalleryExportRequest{}, nil
	}
	errs := validate.NewJSONErrors(raw)
	obj, err := validate.DecodeJSONObject(raw)
	if err != nil {
		errs.Add("Input should be a valid dictionary or object to extract fields from")
		return GalleryExportRequest{}, errs
	}
	var req GalleryExportRequest
	if v, ok := obj["ids"]; ok && v != nil {
		if ids, ok := decodeShortIDList(v, "ids", 0, 1000, true, false, errs); ok {
			req.IDs = ids
		}
	}
	req.SelectionToken = decodeSelectionToken(obj, errs)
	if v, ok := obj["collection_id"]; ok && v != nil {
		if s, ok := validate.AsString(v, []string{"collection_id"}, errs); ok {
			if validate.CheckStringBounds(s, 1, 128, nil, []string{"collection_id"}, errs) {
				req.CollectionID = &s
			}
		}
	}
	validate.CheckAllowedFields(obj, map[string]struct{}{"ids": {}, "selection_token": {}, "collection_id": {}}, nil, errs)
	if !errs.HasErrors() {
		targets := 0
		if len(req.IDs) > 0 {
			targets++
		}
		if req.SelectionToken != nil && *req.SelectionToken != "" {
			targets++
		}
		if req.CollectionID != nil && *req.CollectionID != "" {
			targets++
		}
		if targets > 1 {
			errs.Add("Provide only one of ids, selection_token or collection_id")
		}
	}
	if errs.HasErrors() {
		return GalleryExportRequest{}, errs
	}
	return req, nil
}

// DecodeGallerySyncRequest strictly validates optional POST /api/gallery/sync-jobs body.
func DecodeGallerySyncRequest(raw []byte) (GallerySyncRequest, *validate.ValidationErrors) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return GallerySyncRequest{}, nil
	}
	errs := validate.NewJSONErrors(raw)
	obj, err := validate.DecodeJSONObject(raw)
	if err != nil {
		errs.Add("Input should be a valid dictionary or object to extract fields from")
		return GallerySyncRequest{}, errs
	}
	var req GallerySyncRequest
	if v, ok := obj["full_reconcile"]; ok && v != nil {
		if b, ok := validate.AsBoolLax(v, []string{"full_reconcile"}, errs); ok {
			req.FullReconcile = b
		}
	}
	if v, ok := obj["dry_run"]; ok && v != nil {
		if b, ok := validate.AsBoolLax(v, []string{"dry_run"}, errs); ok {
			req.DryRun = b
		}
	}
	validate.CheckAllowedFields(obj, map[string]struct{}{"full_reconcile": {}, "dry_run": {}}, nil, errs)
	if errs.HasErrors() {
		return GallerySyncRequest{}, errs
	}
	return req, nil
}
