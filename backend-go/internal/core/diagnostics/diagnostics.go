package diagnostics

import (
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/redaction"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/utils"
)

const (
	MaxUnitDiagnosticBytes = 64 * 1024
	maxRecords             = 12
	maxRecordBytes         = MaxUnitDiagnosticBytes / 8
	maxStringChars         = 2000
	maxArrayItems          = 20
	maxDepth               = 8
	omittedImageMarker     = "[image data omitted]"
)

var (
	sensitiveKeyRe = regexp.MustCompile(`(?i)(authorization|api[-_]?key|apikey|secret|token|password|passwd|cookie|credential)`)
	base64LikeRe   = regexp.MustCompile(`^[A-Za-z0-9+/=\s]{512,}$`)
)

// UnitDiagnostics collects bounded, redacted diagnostic records for one unit execution attempt.
type UnitDiagnostics struct {
	maxBytes     int
	code         string
	records      []map[string]any
	recovery     map[string]any
	secretValues []string
	nowFn        func() time.Time
}

// New creates a UnitDiagnostics recorder with maxBytes (default 64KB, minimum 1024).
func New(maxBytes int) *UnitDiagnostics {
	if maxBytes <= 0 {
		maxBytes = MaxUnitDiagnosticBytes
	}
	if maxBytes < 1024 {
		maxBytes = 1024
	}
	return &UnitDiagnostics{
		maxBytes: maxBytes,
		recovery: make(map[string]any),
		nowFn:    func() time.Time { return time.Now().UTC() },
	}
}

// AddSecrets registers secret credential values to scrub from all diagnostic strings.
func (d *UnitDiagnostics) AddSecrets(values ...string) {
	if d == nil {
		return
	}
	seen := make(map[string]bool, len(d.secretValues)+len(values))
	var combined []string
	for _, v := range d.secretValues {
		if v != "" && !seen[v] {
			seen[v] = true
			combined = append(combined, v)
		}
	}
	for _, v := range values {
		if v != "" && !seen[v] {
			seen[v] = true
			combined = append(combined, v)
		}
	}
	sort.SliceStable(combined, func(i, j int) bool {
		return len(combined[i]) > len(combined[j])
	})
	d.secretValues = combined
}

func (d *UnitDiagnostics) redact(v any) string {
	s := fmt.Sprint(v)
	return redaction.RedactSensitiveText(s, d.secretValues...)
}

// Code returns the diagnostic code if set.
func (d *UnitDiagnostics) Code() string {
	if d == nil {
		return ""
	}
	return d.code
}

// HasRecords reports whether any diagnostic code, stages, or recovery info was recorded.
func (d *UnitDiagnostics) HasRecords() bool {
	if d == nil {
		return false
	}
	return d.code != "" || len(d.records) > 0 || len(d.recovery) > 0
}

// SetCode sets the primary diagnostic code once.
func (d *UnitDiagnostics) SetCode(code string) {
	if d == nil || code == "" || d.code != "" {
		return
	}
	r := d.redact(code)
	if len(r) > 128 {
		r = r[:128]
	}
	d.code = r
}

// SetRecovery merges bounded recovery fields into diagnostics.
func (d *UnitDiagnostics) SetRecovery(fields map[string]any) {
	if d == nil || len(fields) == 0 {
		return
	}
	var omitted []string
	bounded := d.boundedValue(fields, maxDepth-1, &omitted)
	if m, ok := bounded.(map[string]any); ok {
		for k, v := range m {
			d.recovery[k] = v
		}
	}
}

// RecordHTTP appends an HTTP phase record.
func (d *UnitDiagnostics) RecordHTTP(
	phase, method, urlStr string,
	status *int,
	snapshot any,
	mappingPath, errStr string,
	extra map[string]any,
) {
	if d == nil {
		return
	}
	httpInfo := map[string]any{
		"method": truncateChars(d.redact(strings.ToUpper(method)), maxStringChars),
		"url":    truncateChars(d.redact(urlStr), maxStringChars),
	}
	if status != nil {
		httpInfo["status"] = *status
	}
	rec := map[string]any{
		"phase": truncateChars(d.redact(phase), maxStringChars),
		"at":    utils.UTCNow(d.nowFn()),
		"http":  httpInfo,
	}
	d.finishRecord(rec, snapshot, mappingPath, errStr, extra)
}

// RecordEvent appends a non-HTTP diagnostic event record.
func (d *UnitDiagnostics) RecordEvent(
	phase, message string,
	mappingPath, errStr string,
	snapshot any,
	extra map[string]any,
) {
	if d == nil {
		return
	}
	rec := map[string]any{
		"phase":   truncateChars(d.redact(phase), maxStringChars),
		"at":      utils.UTCNow(d.nowFn()),
		"message": truncateChars(d.redact(message), maxStringChars),
	}
	d.finishRecord(rec, snapshot, mappingPath, errStr, extra)
}

func truncateChars(s string, maxChars int) string {
	r := []rune(s)
	if len(r) <= maxChars {
		return s
	}
	return string(r[:maxChars])
}

func (d *UnitDiagnostics) boundedValue(val any, depth int, omitted *[]string) any {
	if depth > maxDepth {
		*omitted = append(*omitted, "nested value depth limit")
		return "[depth limit]"
	}
	switch v := val.(type) {
	case nil, bool, int, int64, float64:
		return v
	case json.Number:
		return v
	case string:
		red := d.redact(v)
		if strings.HasPrefix(red, "data:image/") || (len(red) > maxStringChars && base64LikeRe.MatchString(red)) {
			*omitted = append(*omitted, fmt.Sprintf("binary payload (%d chars)", len(red)))
			return omittedImageMarker
		}
		if len([]rune(red)) > maxStringChars {
			*omitted = append(*omitted, fmt.Sprintf("%d string chars", len([]rune(red))-maxStringChars))
			return truncateChars(red, maxStringChars) + "...[truncated]"
		}
		return red
	case map[string]any:
		keys := make([]string, 0, len(v))
		for k := range v {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		res := make(map[string]any, min(len(keys), maxArrayItems))
		for i, k := range keys {
			if i >= maxArrayItems {
				*omitted = append(*omitted, fmt.Sprintf("%d dict entries", i+1-maxArrayItems))
				res["_omitted"] = fmt.Sprintf("%d more entries", len(keys)-maxArrayItems)
				break
			}
			bk := truncateChars(d.redact(k), maxStringChars)
			if sensitiveKeyRe.MatchString(k) {
				res[bk] = "[REDACTED]"
				continue
			}
			res[bk] = d.boundedValue(v[k], depth+1, omitted)
		}
		return res
	case []any:
		lim := min(len(v), maxArrayItems)
		items := make([]any, 0, lim+1)
		for i := 0; i < lim; i++ {
			items = append(items, d.boundedValue(v[i], depth+1, omitted))
		}
		if len(v) > maxArrayItems {
			*omitted = append(*omitted, fmt.Sprintf("%d list items", len(v)-maxArrayItems))
			items = append(items, fmt.Sprintf("[%d more items omitted]", len(v)-maxArrayItems))
		}
		return items
	default:
		return truncateChars(d.redact(v), maxStringChars)
	}
}

func encodeBytesLen(v any) int {
	b, err := utils.MarshalNoEscapeHTML(v)
	if err != nil {
		return 0
	}
	return len(b)
}

func (d *UnitDiagnostics) finishRecord(rec map[string]any, snapshot any, mappingPath, errStr string, extra map[string]any) {
	var omitted []string
	if mappingPath != "" {
		rec["mapping_path"] = truncateChars(d.redact(mappingPath), maxStringChars)
	}
	if errStr != "" {
		rec["error"] = truncateChars(d.redact(errStr), maxStringChars)
	}
	if len(extra) > 0 {
		rec["extra"] = d.boundedValue(extra, 0, &omitted)
	}
	if snapshot != nil {
		rec["snapshot"] = d.boundedValue(snapshot, 0, &omitted)
	}
	if len(omitted) > 0 {
		lim := min(len(omitted), maxArrayItems)
		rec["omitted"] = omitted[:lim]
	}
	if encodeBytesLen(rec) > maxRecordBytes {
		delete(rec, "snapshot")
		rec["truncated"] = true
	}
	if encodeBytesLen(rec) > maxRecordBytes {
		delete(rec, "extra")
		if m, ok := rec["message"].(string); ok {
			rec["message"] = truncateChars(m, 500)
		}
		if e, ok := rec["error"].(string); ok {
			rec["error"] = truncateChars(e, 500)
		}
	}
	if encodeBytesLen(rec) > maxRecordBytes {
		rec = map[string]any{
			"phase":     truncateChars(fmt.Sprint(rec["phase"]), 100),
			"at":        rec["at"],
			"truncated": true,
		}
	}
	d.records = append(d.records, rec)
	if len(d.records) > maxRecords {
		d.records = d.records[len(d.records)-maxRecords:]
	}
}

// Payload returns a bounded JSON-ready diagnostic summary.
func (d *UnitDiagnostics) Payload() map[string]any {
	if d == nil {
		return map[string]any{"stages": []map[string]any{}}
	}
	stages := make([]map[string]any, len(d.records))
	for i, r := range d.records {
		stages[i] = maps.Clone(r)
	}
	payload := map[string]any{
		"stages": stages,
	}
	if d.code != "" {
		payload["code"] = d.code
	}
	if len(d.recovery) > 0 {
		payload["recovery"] = maps.Clone(d.recovery)
	}
	if encodeBytesLen(payload) > d.maxBytes {
		for _, r := range stages {
			delete(r, "snapshot")
			r["truncated"] = true
			if encodeBytesLen(payload) <= d.maxBytes {
				break
			}
		}
	}
	for len(stages) > 1 && encodeBytesLen(payload) > d.maxBytes {
		stages = stages[1:]
		payload["stages"] = stages
	}
	if encodeBytesLen(payload) > d.maxBytes {
		payload["stages"] = []map[string]any{}
		delete(payload, "recovery")
		payload["truncated"] = true
	}
	return payload
}
