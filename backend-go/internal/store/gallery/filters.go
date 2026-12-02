package gallery

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

const galleryFTSMinQueryLength = 3

// ErrInvalidDateFilter indicates a gallery date_from/date_to filter could not be parsed.
var ErrInvalidDateFilter = errors.New("Gallery date filters must use YYYY-MM-DD or ISO datetime")

// Filters holds normalized gallery query filter criteria.
type Filters struct {
	Prompt       string
	Model        string
	Preset       string
	Size         string
	DateFrom     string
	DateTo       string
	Favorite     *int
	MaskOnly     *int
	CollectionID string
}

// LikeContainsParam escapes SQL LIKE wildcards (\, %, _) and wraps in %...%.
func LikeContainsParam(value string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return "%" + r.Replace(value) + "%"
}

// FTSPhraseQuery escapes double quotes for FTS5 phrase matching.
func FTSPhraseQuery(value string) string {
	escaped := strings.ReplaceAll(value, `"`, `""`)
	return `"` + escaped + `"`
}

// NormalizeGalleryFilterBool normalizes tri-state boolean filter inputs.
func NormalizeGalleryFilterBool(value any) *int {
	if value == nil {
		return nil
	}
	one := 1
	zero := 0
	switch v := value.(type) {
	case bool:
		if v {
			return &one
		}
		return &zero
	case int:
		if v != 0 {
			return &one
		}
		return &zero
	case int64:
		if v != 0 {
			return &one
		}
		return &zero
	case float64:
		if v != 0 {
			return &one
		}
		return &zero
	case string:
		norm := strings.ToLower(strings.TrimSpace(v))
		switch norm {
		case "":
			return nil
		case "1", "true", "yes", "y", "on", "favorite", "favorited":
			return &one
		case "0", "false", "no", "n", "off", "unfavorite", "unfavorited":
			return &zero
		default:
			return nil
		}
	default:
		return nil
	}
}

func formatPythonUTCISO(t time.Time) string {
	u := t.UTC()
	if u.Nanosecond() == 0 {
		return u.Format("2006-01-02T15:04:05+00:00")
	}
	return u.Format("2006-01-02T15:04:05.000000+00:00")
}

// NormalizeGalleryDateFilter mirrors backend/app/services/gallery_common.py:normalize_gallery_date_filter.
func NormalizeGalleryDateFilter(value *string, endOfDay bool) (string, error) {
	if value == nil {
		return "", nil
	}
	raw := strings.TrimSpace(*value)
	if raw == "" {
		return "", nil
	}
	if len(raw) == 10 {
		d, err := time.Parse("2006-01-02", raw)
		if err != nil {
			return "", ErrInvalidDateFilter
		}
		if endOfDay {
			d = time.Date(d.Year(), d.Month(), d.Day(), 23, 59, 59, 999999000, time.UTC)
		} else {
			d = time.Date(d.Year(), d.Month(), d.Day(), 0, 0, 0, 0, time.UTC)
		}
		return formatPythonUTCISO(d), nil
	}

	normalized := strings.ReplaceAll(raw, "Z", "+00:00")
	for _, layout := range []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02T15:04:05.999999999-07:00",
		"2006-01-02T15:04:05-07:00",
		"2006-01-02T15:04:05.999999999",
		"2006-01-02T15:04:05",
		"2006-01-02 15:04:05.999999999-07:00",
		"2006-01-02 15:04:05-07:00",
		"2006-01-02 15:04:05.999999999",
		"2006-01-02 15:04:05",
	} {
		if parsed, err := time.Parse(layout, normalized); err == nil {
			// If layout had no offset, time.Parse assigns UTC; convert to UTC isoformat.
			return formatPythonUTCISO(parsed), nil
		}
	}
	return "", ErrInvalidDateFilter
}

// BuildGalleryFilterWhere builds the SQL WHERE clause and positional args matching Python _build_gallery_filter_where.
func BuildGalleryFilterWhere(filters *Filters, ftsAvailable bool) (string, []any) {
	if filters == nil {
		return "", nil
	}

	var clauses []string
	var params []any

	prompt := strings.TrimSpace(filters.Prompt)
	if prompt != "" {
		if ftsAvailable && len([]rune(prompt)) >= galleryFTSMinQueryLength {
			clauses = append(clauses, "rowid IN ( SELECT rowid FROM gallery_entries_fts WHERE gallery_entries_fts MATCH ? )")
			params = append(params, FTSPhraseQuery(prompt))
		} else {
			clauses = append(clauses, `prompt COLLATE NOCASE LIKE ? ESCAPE '\'`)
			params = append(params, LikeContainsParam(prompt))
		}
	}

	for _, pair := range []struct {
		val string
		col string
	}{
		{strings.TrimSpace(filters.Model), "model"},
		{strings.TrimSpace(filters.Preset), "api_preset_name"},
		{strings.TrimSpace(filters.Size), "size"},
	} {
		if pair.val != "" {
			clauses = append(clauses, pair.col+" = ?")
			params = append(params, pair.val)
		}
	}

	if filters.Favorite != nil {
		clauses = append(clauses, "favorite = ?")
		params = append(params, *filters.Favorite)
	}
	if filters.MaskOnly != nil && *filters.MaskOnly == 1 {
		clauses = append(clauses, "mask_coverage IS NOT NULL")
	}
	if cid := strings.TrimSpace(filters.CollectionID); cid != "" {
		clauses = append(clauses, "id IN (SELECT image_id FROM gallery_collection_items WHERE collection_id = ?)")
		params = append(params, cid)
	}
	if df := strings.TrimSpace(filters.DateFrom); df != "" {
		clauses = append(clauses, "created_at >= ?")
		params = append(params, df)
	}
	if dt := strings.TrimSpace(filters.DateTo); dt != "" {
		clauses = append(clauses, "created_at <= ?")
		params = append(params, dt)
	}

	if len(clauses) == 0 {
		return "", nil
	}
	return " WHERE " + strings.Join(clauses, " AND "), params
}

// GalleryQueryKeyFromComponents computes the SHA-256 query_key matching Python _gallery_query_key_from_components
// so Go and Python share gallery_page_anchors rows.
func GalleryQueryKeyFromComponents(whereSQL string, params []any) string {
	strParams := make([]string, len(params))
	for i, p := range params {
		if p == nil {
			strParams[i] = ""
		} else {
			strParams[i] = fmt.Sprint(p)
		}
	}
	payload := struct {
		Params []string `json:"params"`
		Sort   string   `json:"sort"`
		Where  string   `json:"where"`
	}{
		Params: strParams,
		Sort:   "sort_seq_desc_id_desc",
		Where:  strings.Join(strings.Fields(whereSQL), " "),
	}
	encoded, _ := json.Marshal(payload)
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}
