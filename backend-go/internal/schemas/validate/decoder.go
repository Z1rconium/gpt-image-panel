package validate

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// ValidationIssue represents one Pydantic-compatible validation error entry.
type ValidationIssue struct {
	Loc []string
	Msg string
}

// ValidationErrors collects one or more issues and formats FastAPI's HTTP 422 detail.
type ValidationErrors struct {
	Issues []ValidationIssue
}

func (e *ValidationErrors) Error() string {
	return e.Detail()
}

// Add appends a validation issue at loc.
func (e *ValidationErrors) Add(msg string, loc ...string) {
	e.Issues = append(e.Issues, ValidationIssue{Loc: loc, Msg: msg})
}

// HasErrors reports whether any issues were collected.
func (e *ValidationErrors) HasErrors() bool {
	return len(e.Issues) > 0
}

// Detail formats issues identically to backend/app/api/errors.py:_request_validation_detail.
func (e *ValidationErrors) Detail() string {
	parts := make([]string, 0, len(e.Issues))
	for _, issue := range e.Issues {
		loc := strings.Join(issue.Loc, ".")
		if loc != "" {
			parts = append(parts, fmt.Sprintf("%s - %s", loc, issue.Msg))
		} else {
			parts = append(parts, issue.Msg)
		}
	}
	if len(parts) == 0 {
		return "Request validation failed"
	}
	return strings.Join(parts, "; ")
}

// DecodeJSONObject decodes a single JSON object using json.Number for exact integer parsing.
func DecodeJSONObject(raw []byte) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var obj map[string]any
	if err := dec.Decode(&obj); err != nil {
		return nil, err
	}
	if dec.More() {
		return nil, fmt.Errorf("trailing tokens")
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, fmt.Errorf("trailing tokens")
	}
	if obj == nil {
		return nil, fmt.Errorf("expected JSON object")
	}
	return obj, nil
}

// CheckAllowedFields rejects unknown keys in deterministic sorted order (extra="forbid").
func CheckAllowedFields(obj map[string]any, allowed map[string]struct{}, prefix []string, errs *ValidationErrors) {
	keys := make([]string, 0, len(obj))
	for k := range obj {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if _, ok := allowed[k]; !ok {
			loc := append(append([]string{}, prefix...), k)
			errs.Add("Extra inputs are not permitted", loc...)
		}
	}
}

// AsString validates a JSON string value.
func AsString(v any, loc []string, errs *ValidationErrors) (string, bool) {
	s, ok := v.(string)
	if !ok {
		errs.Add("Input should be a valid string", loc...)
		return "", false
	}
	return s, true
}

// AsStrictInt parses an integer matching Pydantic v2 StrictInt (rejects strings, floats, booleans).
func AsStrictInt(v any, loc []string, errs *ValidationErrors) (int64, bool) {
	switch x := v.(type) {
	case int:
		return int64(x), true
	case int64:
		return x, true
	case json.Number:
		s := x.String()
		if !strings.ContainsAny(s, ".eE") {
			if i, err := strconv.ParseInt(s, 10, 64); err == nil {
				return i, true
			}
		}
		errs.Add("Input should be a valid integer", loc...)
		return 0, false
	default:
		errs.Add("Input should be a valid integer", loc...)
		return 0, false
	}
}

// AsIntLax parses an integer matching Pydantic v2 lax int coercion.
func AsIntLax(v any, loc []string, errs *ValidationErrors) (int64, bool) {
	switch x := v.(type) {
	case int:
		return int64(x), true
	case int64:
		return x, true
	case float64:
		if math.Trunc(x) == x {
			return int64(x), true
		}
		errs.Add("Input should be a valid integer", loc...)
		return 0, false
	case json.Number:
		s := x.String()
		if i, err := strconv.ParseInt(s, 10, 64); err == nil {
			return i, true
		}
		if f, err := strconv.ParseFloat(s, 64); err == nil && math.Trunc(f) == f {
			return int64(f), true
		}
		errs.Add("Input should be a valid integer", loc...)
		return 0, false
	case string:
		i, err := strconv.ParseInt(strings.TrimSpace(x), 10, 64)
		if err != nil {
			errs.Add("Input should be a valid integer, unable to parse string as an integer", loc...)
			return 0, false
		}
		return i, true
	default:
		errs.Add("Input should be a valid integer", loc...)
		return 0, false
	}
}

// AsBoolLax parses a boolean matching Pydantic v2 lax bool coercion.
func AsBoolLax(v any, loc []string, errs *ValidationErrors) (bool, bool) {
	switch x := v.(type) {
	case bool:
		return x, true
	case json.Number:
		if x.String() == "1" {
			return true, true
		}
		if x.String() == "0" {
			return false, true
		}
		errs.Add("Input should be a valid boolean", loc...)
		return false, false
	case string:
		switch strings.ToLower(strings.TrimSpace(x)) {
		case "1", "true", "yes", "on", "t", "y":
			return true, true
		case "0", "false", "no", "off", "f", "n":
			return false, true
		default:
			errs.Add("Input should be a valid boolean, unable to interpret input", loc...)
			return false, false
		}
	default:
		errs.Add("Input should be a valid boolean", loc...)
		return false, false
	}
}

// CheckStringBounds enforces rune length and optional regex bounds with Pydantic v2 wording.
func CheckStringBounds(s string, minLen, maxLen int, pattern *regexp.Regexp, loc []string, errs *ValidationErrors) bool {
	n := len([]rune(s))
	if minLen > 0 && n < minLen {
		unit := "characters"
		if minLen == 1 {
			unit = "character"
		}
		errs.Add(fmt.Sprintf("String should have at least %d %s", minLen, unit), loc...)
		return false
	}
	if maxLen > 0 && n > maxLen {
		unit := "characters"
		if maxLen == 1 {
			unit = "character"
		}
		errs.Add(fmt.Sprintf("String should have at most %d %s", maxLen, unit), loc...)
		return false
	}
	if pattern != nil && !pattern.MatchString(s) {
		errs.Add(fmt.Sprintf("String should match pattern '%s'", pattern.String()), loc...)
		return false
	}
	return true
}

// CheckIntBounds enforces inclusive integer bounds with Pydantic v2 wording.
func CheckIntBounds(v, minV, maxV int64, hasMin, hasMax bool, loc []string, errs *ValidationErrors) bool {
	if hasMin && v < minV {
		errs.Add(fmt.Sprintf("Input should be greater than or equal to %d", minV), loc...)
		return false
	}
	if hasMax && v > maxV {
		errs.Add(fmt.Sprintf("Input should be less than or equal to %d", maxV), loc...)
		return false
	}
	return true
}

// CheckLiteral validates s against allowed literal strings.
func CheckLiteral(s string, allowed []string, loc []string, errs *ValidationErrors) bool {
	for _, item := range allowed {
		if s == item {
			return true
		}
	}
	quoted := make([]string, len(allowed))
	for i, v := range allowed {
		quoted[i] = "'" + v + "'"
	}
	if len(quoted) == 1 {
		errs.Add("Input should be "+quoted[0], loc...)
	} else {
		errs.Add("Input should be "+strings.Join(quoted[:len(quoted)-1], ", ")+" or "+quoted[len(quoted)-1], loc...)
	}
	return false
}

// ParseQueryInt parses an integer query parameter with FastAPI/Pydantic bounds.
func ParseQueryInt(values url.Values, name string, def int64, minV, maxV int64, hasMin, hasMax bool, errs *ValidationErrors) int64 {
	if !values.Has(name) {
		return def
	}
	raw := values.Get(name)
	parsed, ok := AsIntLax(raw, []string{"query", name}, errs)
	if !ok {
		return def
	}
	if !CheckIntBounds(parsed, minV, maxV, hasMin, hasMax, []string{"query", name}, errs) {
		return def
	}
	return parsed
}

// ParseQueryBool parses a boolean query parameter with FastAPI/Pydantic lax coercion.
func ParseQueryBool(values url.Values, name string, def bool, errs *ValidationErrors) bool {
	if !values.Has(name) {
		return def
	}
	raw := values.Get(name)
	parsed, ok := AsBoolLax(raw, []string{"query", name}, errs)
	if !ok {
		return def
	}
	return parsed
}

// ParseQueryOptionalBool parses an optional boolean query parameter (nil when absent or empty string if FastAPI treats empty).
func ParseQueryOptionalBool(values url.Values, name string, errs *ValidationErrors) *bool {
	if !values.Has(name) {
		return nil
	}
	raw := values.Get(name)
	if raw == "" {
		return nil
	}
	parsed, ok := AsBoolLax(raw, []string{"query", name}, errs)
	if !ok {
		return nil
	}
	return &parsed
}

// ParseQueryOptionalString parses an optional string query parameter with max rune length.
func ParseQueryOptionalString(values url.Values, name string, maxLen int, errs *ValidationErrors) *string {
	if !values.Has(name) {
		return nil
	}
	raw := values.Get(name)
	if maxLen > 0 && !CheckStringBounds(raw, 0, maxLen, nil, []string{"query", name}, errs) {
		return nil
	}
	return &raw
}
