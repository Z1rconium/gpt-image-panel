package gallery

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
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
// likeEscaper escapes SQL LIKE wildcards (\, %, _); hoisted so the filter hot
// path does not rebuild the replacer trie on every request.
var likeEscaper = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)

func LikeContainsParam(value string) string {
	return "%" + likeEscaper.Replace(value) + "%"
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

func appendNonPromptFilterClauses(filters *Filters, clauses *[]string, params *[]any) {
	for _, pair := range []struct {
		val string
		col string
	}{
		{strings.TrimSpace(filters.Model), "model"},
		{strings.TrimSpace(filters.Preset), "api_preset_name"},
		{strings.TrimSpace(filters.Size), "size"},
	} {
		if pair.val != "" {
			*clauses = append(*clauses, pair.col+" = ?")
			*params = append(*params, pair.val)
		}
	}

	if filters.Favorite != nil {
		*clauses = append(*clauses, "favorite = ?")
		*params = append(*params, *filters.Favorite)
	}
	if filters.MaskOnly != nil && *filters.MaskOnly == 1 {
		*clauses = append(*clauses, "mask_coverage IS NOT NULL")
	}
	if cid := strings.TrimSpace(filters.CollectionID); cid != "" {
		*clauses = append(*clauses, "id IN (SELECT image_id FROM gallery_collection_items WHERE collection_id = ?)")
		*params = append(*params, cid)
	}
	if df := strings.TrimSpace(filters.DateFrom); df != "" {
		*clauses = append(*clauses, "created_at >= ?")
		*params = append(*params, df)
	}
	if dt := strings.TrimSpace(filters.DateTo); dt != "" {
		*clauses = append(*clauses, "created_at <= ?")
		*params = append(*params, dt)
	}
}

func isASCIIOrCaseless(s string) bool {
	for _, r := range s {
		if r >= 128 && unicode.ToLower(r) != unicode.ToUpper(r) {
			return false
		}
	}
	return true
}

func stride3Trigrams(s string) []string {
	runes := []rune(strings.TrimSpace(s))
	n := len(runes)
	if n < 3 {
		return nil
	}
	seen := make(map[string]struct{}, (n+2)/3+1)
	out := make([]string, 0, (n+2)/3+1)
	add := func(tri string) {
		key := strings.ToLower(tri)
		if _, ok := seen[key]; ok {
			return
		}
		seen[key] = struct{}{}
		out = append(out, tri)
	}
	for i := 0; i+3 <= n; i += 3 {
		add(string(runes[i : i+3]))
	}
	if (n-3)%3 != 0 {
		add(string(runes[n-3:]))
	}
	return out
}

func ftsStride3Query(s string) (string, bool) {
	trimmed := strings.TrimSpace(s)
	if len([]rune(trimmed)) < 4 || !isASCIIOrCaseless(trimmed) {
		return "", false
	}
	tris := stride3Trigrams(trimmed)
	if len(tris) == 0 {
		return "", false
	}
	parts := make([]string, len(tris))
	for i, t := range tris {
		parts[i] = `"` + strings.ReplaceAll(t, `"`, `""`) + `"`
	}
	return strings.Join(parts, " AND "), true
}

type galleryFilterPlan struct {
	canonicalWhereSQL   string
	canonicalParams     []any
	execWhereSQL        string
	execParams          []any
	baseWhereSQL        string
	baseParams          []any
	promptLikeParam     string
	canUseBoundedWindow bool
}

func buildGalleryFilterPlan(filters *Filters, ftsAvailable bool) galleryFilterPlan {
	canonicalWhereSQL, canonicalParams := BuildGalleryFilterWhere(filters, ftsAvailable)
	plan := galleryFilterPlan{
		canonicalWhereSQL: canonicalWhereSQL,
		canonicalParams:   canonicalParams,
		execWhereSQL:      canonicalWhereSQL,
		execParams:        canonicalParams,
	}
	if filters == nil {
		return plan
	}

	prompt := strings.TrimSpace(filters.Prompt)
	if prompt == "" {
		plan.baseWhereSQL = canonicalWhereSQL
		plan.baseParams = canonicalParams
		return plan
	}

	var baseClauses []string
	var baseParams []any
	appendNonPromptFilterClauses(filters, &baseClauses, &baseParams)
	if len(baseClauses) > 0 {
		plan.baseWhereSQL = " WHERE " + strings.Join(baseClauses, " AND ")
		plan.baseParams = baseParams
	}

	likeParam := LikeContainsParam(prompt)
	plan.promptLikeParam = likeParam
	plan.canUseBoundedWindow = ftsAvailable && len([]rune(prompt)) >= galleryFTSMinQueryLength && isASCIIOrCaseless(prompt)

	if ftsAvailable {
		if s3Query, ok := ftsStride3Query(prompt); ok {
			execClauses := make([]string, 0, len(baseClauses)+2)
			execClauses = append(execClauses,
				"rowid IN ( SELECT rowid FROM gallery_entries_fts WHERE gallery_entries_fts MATCH ? )",
				`prompt COLLATE NOCASE LIKE ? ESCAPE '\'`,
			)
			execClauses = append(execClauses, baseClauses...)
			execParams := make([]any, 0, len(baseParams)+2)
			execParams = append(execParams, s3Query, likeParam)
			execParams = append(execParams, baseParams...)
			plan.execWhereSQL = " WHERE " + strings.Join(execClauses, " AND ")
			plan.execParams = execParams
		}
	}
	return plan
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

	appendNonPromptFilterClauses(filters, &clauses, &params)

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
