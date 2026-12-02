package providermapping

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

const (
	MaxPathTokens    = 12
	MaxTemplateDepth = 6
	MaxTemplateNodes = 200
)

// TemplateVariables lists the supported template placeholder variables.
var TemplateVariables = map[string]bool{
	"complexity":        true,
	"frame_count":       true,
	"frame_duration_ms": true,
	"prompt":            true,
	"model":             true,
	"n":                 true,
	"width":             true,
	"height":            true,
	"size":              true,
	"quality":           true,
	"output_format":     true,
	"background":        true,
	"safety_identifier": true,
}

var (
	placeholderRe      = regexp.MustCompile(`\{\{\s*([A-Za-z_][A-Za-z0-9_]*)\s*\}\}`)
	wholePlaceholderRe = regexp.MustCompile(`^\s*\{\{\s*([A-Za-z_][A-Za-z0-9_]*)\s*\}\}\s*$`)
	pathTokenRe        = regexp.MustCompile(`^(?:\.([A-Za-z_][A-Za-z0-9_\-]*)|\[(\d{1,4})\]|\[(\*)\])`)
)

// Error represents a provider mapping validation or rendering failure.
type Error struct {
	Message string
}

func (e *Error) Error() string { return e.Message }

// PathToken represents one step in a safe JSONPath expression.
type PathToken struct {
	Key        string
	Index      int
	IsIndex    bool
	IsWildcard bool
}

// ParseJSONPath parses a restricted JSONPath subset ($.a.b[0], [*]).
func ParseJSONPath(path string) ([]PathToken, error) {
	text := strings.TrimSpace(path)
	if !strings.HasPrefix(text, "$") {
		return nil, &Error{Message: fmt.Sprintf("path must start with '$': '%s'", path)}
	}
	var tokens []PathToken
	pos := 1
	for pos < len(text) {
		loc := pathTokenRe.FindStringSubmatchIndex(text[pos:])
		if loc == nil {
			return nil, &Error{Message: fmt.Sprintf("unsupported path syntax: '%s'", path)}
		}
		if loc[2] != -1 {
			tokens = append(tokens, PathToken{Key: text[pos+loc[2] : pos+loc[3]]})
		} else if loc[4] != -1 {
			idx, _ := strconv.Atoi(text[pos+loc[4] : pos+loc[5]])
			tokens = append(tokens, PathToken{Index: idx, IsIndex: true})
		} else {
			tokens = append(tokens, PathToken{IsWildcard: true})
		}
		pos += loc[1]
	}
	if len(tokens) > MaxPathTokens {
		return nil, &Error{Message: fmt.Sprintf("path is too deep: '%s'", path)}
	}
	return tokens, nil
}

// SelectAll returns every value matched by path against data.
func SelectAll(data any, path string) ([]any, error) {
	tokens, err := ParseJSONPath(path)
	if err != nil {
		return nil, err
	}
	current := []any{data}
	for _, tok := range tokens {
		var following []any
		for _, node := range current {
			switch {
			case tok.IsWildcard:
				if arr, ok := node.([]any); ok {
					following = append(following, arr...)
				}
			case tok.IsIndex:
				if arr, ok := node.([]any); ok && tok.Index >= 0 && tok.Index < len(arr) {
					following = append(following, arr[tok.Index])
				}
			default:
				if obj, ok := node.(map[string]any); ok {
					if v, exists := obj[tok.Key]; exists {
						following = append(following, v)
					}
				}
			}
		}
		current = following
	}
	if current == nil {
		return []any{}, nil
	}
	return current, nil
}

// SelectFirst returns the first value matched by path, or nil if none.
func SelectFirst(data any, path string) (any, error) {
	vals, err := SelectAll(data, path)
	if err != nil {
		return nil, err
	}
	if len(vals) == 0 {
		return nil, nil
	}
	return vals[0], nil
}

func collectVars(node any, out map[string]bool) {
	switch v := node.(type) {
	case string:
		for _, m := range placeholderRe.FindAllStringSubmatch(v, -1) {
			out[m[1]] = true
		}
	case map[string]any:
		for _, child := range v {
			collectVars(child, out)
		}
	case []any:
		for _, child := range v {
			collectVars(child, out)
		}
	}
}

// ExtractTemplateVariables returns sorted unique placeholder names appearing in node.
func ExtractTemplateVariables(node any) []string {
	set := make(map[string]bool)
	collectVars(node, set)
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// ValidateTemplateShape rejects templates that exceed depth/node caps or have placeholder keys.
func ValidateTemplateShape(node any) error {
	count := 0
	var visit func(any, int) error
	visit = func(val any, depth int) error {
		count++
		if depth > MaxTemplateDepth {
			return &Error{Message: "request template is nested too deeply"}
		}
		if count > MaxTemplateNodes {
			return &Error{Message: "request template is too large"}
		}
		switch v := val.(type) {
		case map[string]any:
			for k, child := range v {
				if placeholderRe.MatchString(k) {
					return &Error{Message: "placeholders are only allowed in values, not keys"}
				}
				if err := visit(child, depth+1); err != nil {
					return err
				}
			}
		case []any:
			for _, child := range v {
				if err := visit(child, depth+1); err != nil {
					return err
				}
			}
		case nil, string, bool, int, int64, float64, json.Number:
		default:
			return &Error{Message: "request template may only contain JSON values"}
		}
		return nil
	}
	return visit(node, 0)
}

type omitSentinel struct{}

var omitValue = omitSentinel{}

func lookupVar(variables map[string]any, name string, allowed map[string]bool, optional bool) (any, error) {
	if !allowed[name] {
		return nil, &Error{Message: fmt.Sprintf("unknown template variable: %s", name)}
	}
	val, ok := variables[name]
	if !ok || val == nil {
		if optional {
			return omitValue, nil
		}
		return nil, &Error{Message: fmt.Sprintf("template variable '%s' has no value for this request", name)}
	}
	return val, nil
}

func renderNode(node any, variables map[string]any, allowed map[string]bool) (any, error) {
	switch v := node.(type) {
	case string:
		if whole := wholePlaceholderRe.FindStringSubmatch(v); whole != nil {
			return lookupVar(variables, whole[1], allowed, true)
		}
		var replaceErr error
		out := placeholderRe.ReplaceAllStringFunc(v, func(match string) string {
			if replaceErr != nil {
				return match
			}
			sub := placeholderRe.FindStringSubmatch(match)
			val, err := lookupVar(variables, sub[1], allowed, false)
			if err != nil {
				replaceErr = err
				return match
			}
			return fmt.Sprint(val)
		})
		if replaceErr != nil {
			return nil, replaceErr
		}
		return out, nil
	case map[string]any:
		kept := make(map[string]any, len(v))
		for k, child := range v {
			r, err := renderNode(child, variables, allowed)
			if err != nil {
				return nil, err
			}
			if r != omitValue {
				kept[k] = r
			}
		}
		if len(kept) == 0 && len(v) > 0 {
			return omitValue, nil
		}
		return kept, nil
	case []any:
		kept := make([]any, 0, len(v))
		for _, child := range v {
			r, err := renderNode(child, variables, allowed)
			if err != nil {
				return nil, err
			}
			if r != omitValue {
				kept = append(kept, r)
			}
		}
		if len(kept) == 0 && len(v) > 0 {
			return omitValue, nil
		}
		return kept, nil
	default:
		return node, nil
	}
}

// RenderTemplate substitutes placeholders in node using variables.
func RenderTemplate(node any, variables map[string]any, allowed map[string]bool) (any, error) {
	if allowed == nil {
		allowed = TemplateVariables
	}
	r, err := renderNode(node, variables, allowed)
	if err != nil {
		return nil, err
	}
	if r == omitValue {
		return map[string]any{}, nil
	}
	return r, nil
}
