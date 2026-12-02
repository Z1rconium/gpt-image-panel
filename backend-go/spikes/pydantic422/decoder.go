package pydantic422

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

func (e *ValidationErrors) Add(msg string, loc ...string) {
	e.Issues = append(e.Issues, ValidationIssue{Loc: loc, Msg: msg})
}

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

func formatLiteralMsg(allowed []string) string {
	quoted := make([]string, len(allowed))
	for i, v := range allowed {
		quoted[i] = "'" + v + "'"
	}
	if len(quoted) == 1 {
		return "Input should be " + quoted[0]
	}
	return "Input should be " + strings.Join(quoted[:len(quoted)-1], ", ") + " or " + quoted[len(quoted)-1]
}

func decodeJSONObject(raw []byte) (map[string]any, error) {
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

func checkAllowedFields(obj map[string]any, allowed map[string]struct{}, prefix []string, errs *ValidationErrors) {
	// Deterministic key ordering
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

func asString(v any, loc []string, errs *ValidationErrors) (string, bool) {
	s, ok := v.(string)
	if !ok {
		errs.Add("Input should be a valid string", loc...)
		return "", false
	}
	return s, true
}

func asIntLax(v any, loc []string, errs *ValidationErrors) (int64, bool) {
	switch x := v.(type) {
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

func asBoolLax(v any, loc []string, errs *ValidationErrors) (bool, bool) {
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

func checkStringBounds(s string, minLen, maxLen int, pattern *regexp.Regexp, loc []string, errs *ValidationErrors) bool {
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

func checkIntBounds(v, minV, maxV int64, hasMin, hasMax bool, loc []string, errs *ValidationErrors) bool {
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

func checkLiteral(s string, allowed []string, loc []string, errs *ValidationErrors) bool {
	for _, item := range allowed {
		if s == item {
			return true
		}
	}
	errs.Add(formatLiteralMsg(allowed), loc...)
	return false
}

func validateImageSize(size string) (string, string) {
	if size == "auto" {
		return size, ""
	}
	parts := strings.SplitN(strings.ToLower(size), "x", 2)
	if len(parts) != 2 {
		return "", "size must be 'auto' or formatted as WIDTHxHEIGHT"
	}
	w, err1 := strconv.Atoi(parts[0])
	h, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil {
		return "", "size must be 'auto' or formatted as WIDTHxHEIGHT"
	}
	if w <= 0 || h <= 0 || w > 3840 || h > 3840 {
		return "", "size width and height must be positive, with max side <= 3840"
	}
	if w%16 != 0 || h%16 != 0 {
		return "", "size width and height must be multiples of 16"
	}
	aspect := float64(w) / float64(h)
	if float64(h)/float64(w) > aspect {
		aspect = float64(h) / float64(w)
	}
	if aspect > 3 {
		return "", "size aspect ratio must not exceed 3:1"
	}
	pixels := w * h
	if pixels > 8294400 {
		return "", "size total pixels must not exceed 8294400"
	}
	if pixels < 655360 {
		return "", "size total pixels must be at least 655360"
	}
	return fmt.Sprintf("%dx%d", w, h), ""
}

func validateModelGenerateOrEdit(raw []byte, isEdit bool) *ValidationErrors {
	obj, err := decodeJSONObject(raw)
	if err != nil {
		errs := &ValidationErrors{}
		errs.Add("Invalid JSON body")
		return errs
	}
	errs := &ValidationErrors{}
	allowed := map[string]struct{}{
		"prompt": {}, "size": {}, "model": {}, "n": {}, "quality": {},
		"output_format": {}, "complexity": {}, "frame_count": {}, "frame_duration_ms": {},
		"output_compression": {}, "background": {}, "response_format": {}, "webhook_url": {},
		"api_path": {}, "api_preset_id": {}, "stream": {}, "partial_images": {}, "safety_identifier": {},
	}
	if isEdit {
		allowed["paste_back"] = struct{}{}
	}

	// Defaults matching GenerateRequest
	nVal := int64(1)
	sizeVal := "auto"
	outFmt := "png"
	background := "auto"
	stream := false
	hasFrameCount := false
	hasFrameDur := false
	frameDur := int64(200)
	hasOutComp := false

	// prompt (required)
	if pv, ok := obj["prompt"]; !ok {
		errs.Add("Field required", "prompt")
	} else if s, ok := asString(pv, []string{"prompt"}, errs); ok {
		if checkStringBounds(s, 1, 32000, nil, []string{"prompt"}, errs) {
			if strings.TrimSpace(s) == "" {
				errs.Add("prompt must not be empty", "prompt")
			}
		}
	}

	if v, ok := obj["size"]; ok && v != nil {
		if s, ok := asString(v, []string{"size"}, errs); ok {
			if checkStringBounds(s, 0, 40, nil, []string{"size"}, errs) {
				sizeVal = s
			}
		}
	}
	if v, ok := obj["n"]; ok && v != nil {
		if n, ok := asIntLax(v, []string{"n"}, errs); ok {
			if checkIntBounds(n, 1, 10, true, true, []string{"n"}, errs) {
				nVal = n
			}
		}
	}
	if v, ok := obj["quality"]; ok && v != nil {
		if s, ok := asString(v, []string{"quality"}, errs); ok {
			checkLiteral(s, []string{"auto", "low", "medium", "high", "xhigh", "max"}, []string{"quality"}, errs)
		}
	}
	if v, ok := obj["output_format"]; ok && v != nil {
		if s, ok := asString(v, []string{"output_format"}, errs); ok {
			if checkLiteral(s, []string{"png", "jpeg", "webp", "svg", "gif"}, []string{"output_format"}, errs) {
				outFmt = s
			}
		}
	}
	if v, ok := obj["frame_count"]; ok && v != nil {
		hasFrameCount = true
		if fc, ok := asIntLax(v, []string{"frame_count"}, errs); ok {
			checkIntBounds(fc, 2, 64, true, true, []string{"frame_count"}, errs)
		}
	}
	if v, ok := obj["frame_duration_ms"]; ok && v != nil {
		hasFrameDur = true
		if fd, ok := asIntLax(v, []string{"frame_duration_ms"}, errs); ok {
			if checkIntBounds(fd, 20, 2000, true, true, []string{"frame_duration_ms"}, errs) {
				frameDur = fd
			}
		}
	}
	if v, ok := obj["output_compression"]; ok && v != nil {
		hasOutComp = true
		if oc, ok := asIntLax(v, []string{"output_compression"}, errs); ok {
			checkIntBounds(oc, 0, 100, true, true, []string{"output_compression"}, errs)
		}
	}
	if v, ok := obj["background"]; ok && v != nil {
		if s, ok := asString(v, []string{"background"}, errs); ok {
			if checkLiteral(s, []string{"auto", "opaque", "transparent", "chroma_green", "chroma_magenta"}, []string{"background"}, errs) {
				background = s
			}
		}
	}
	if v, ok := obj["stream"]; ok && v != nil {
		if b, ok := asBoolLax(v, []string{"stream"}, errs); ok {
			stream = b
		}
	}
	if isEdit {
		if v, ok := obj["paste_back"]; ok && v != nil {
			asBoolLax(v, []string{"paste_back"}, errs)
		}
	}

	checkAllowedFields(obj, allowed, nil, errs)
	if len(errs.Issues) > 0 {
		return errs
	}

	// Model validators
	if _, msg := validateImageSize(sizeVal); msg != "" {
		errs.Add(msg)
		return errs
	}
	if outFmt != "gif" && (hasFrameCount || hasFrameDur) {
		errs.Add("frame fields are GIF-only")
		return errs
	}
	if outFmt == "svg" || outFmt == "gif" {
		if stream || hasOutComp || strings.HasPrefix(background, "chroma_") {
			errs.Add("SVG/GIF does not support streaming, compression or chroma backgrounds")
			return errs
		}
		if outFmt == "svg" && nVal != 1 {
			errs.Add("SVG requires n=1")
			return errs
		}
		if outFmt == "gif" && frameDur%10 != 0 {
			errs.Add("frame_duration_ms must be a multiple of 10")
			return errs
		}
	}
	if isEdit {
		if outFmt == "svg" {
			errs.Add("SVG is generation-only")
			return errs
		}
		if background == "chroma_green" || background == "chroma_magenta" {
			errs.Add("Local chroma removal is only available for image generation")
			return errs
		}
	}
	return errs
}

func validateAccessRequest(raw []byte) *ValidationErrors {
	obj, _ := decodeJSONObject(raw)
	errs := &ValidationErrors{}
	allowed := map[string]struct{}{"access_key": {}, "turnstile_token": {}}
	if v, ok := obj["access_key"]; !ok {
		errs.Add("Field required", "access_key")
	} else if s, ok := asString(v, []string{"access_key"}, errs); ok {
		checkStringBounds(s, 1, 4096, nil, []string{"access_key"}, errs)
	}
	if v, ok := obj["turnstile_token"]; ok {
		if s, ok := asString(v, []string{"turnstile_token"}, errs); ok {
			checkStringBounds(s, 0, 4096, nil, []string{"turnstile_token"}, errs)
		}
	}
	checkAllowedFields(obj, allowed, nil, errs)
	return errs
}

func validateGallerySearchRequest(raw []byte) *ValidationErrors {
	obj, _ := decodeJSONObject(raw)
	errs := &ValidationErrors{}
	allowed := map[string]struct{}{
		"prompt": {}, "model": {}, "preset": {}, "size": {}, "date_from": {},
		"date_to": {}, "favorite": {}, "mask_only": {}, "collection_id": {},
		"page": {}, "page_size": {}, "include_total_bytes": {}, "include_counts": {},
		"include_filter_options": {}, "cursor": {}, "direction": {},
	}
	if v, ok := obj["page"]; ok && v != nil {
		if p, ok := asIntLax(v, []string{"page"}, errs); ok {
			checkIntBounds(p, 1, 0, true, false, []string{"page"}, errs)
		}
	}
	if v, ok := obj["page_size"]; ok && v != nil {
		if ps, ok := asIntLax(v, []string{"page_size"}, errs); ok {
			checkIntBounds(ps, 1, 100, true, true, []string{"page_size"}, errs)
		}
	}
	if v, ok := obj["direction"]; ok && v != nil {
		if s, ok := asString(v, []string{"direction"}, errs); ok {
			checkStringBounds(s, 0, 8, nil, []string{"direction"}, errs)
		}
	}
	checkAllowedFields(obj, allowed, nil, errs)
	return errs
}

func validateGalleryBatchRequest(raw []byte) *ValidationErrors {
	obj, _ := decodeJSONObject(raw)
	errs := &ValidationErrors{}
	allowed := map[string]struct{}{"ids": {}, "selection_token": {}}

	var ids []string
	if v, ok := obj["ids"]; ok && v != nil {
		arr, ok := v.([]any)
		if !ok {
			errs.Add("Input should be a valid list", "ids")
		} else {
			seen := map[string]struct{}{}
			dup := false
			for idx, item := range arr {
				s, ok := asString(item, []string{"ids", strconv.Itoa(idx)}, errs)
				if !ok {
					continue
				}
				if checkStringBounds(s, 1, 128, nil, []string{"ids", strconv.Itoa(idx)}, errs) {
					trimmed := strings.TrimSpace(s)
					if trimmed != "" {
						if _, exists := seen[trimmed]; exists {
							dup = true
						}
						seen[trimmed] = struct{}{}
						ids = append(ids, trimmed)
					}
				}
			}
			if len(errs.Issues) == 0 {
				if len(ids) == 0 {
					errs.Add("ids must include at least one gallery entry id", "ids")
				} else if dup {
					errs.Add("ids must not contain duplicates", "ids")
				}
			}
		}
	}
	var token string
	if v, ok := obj["selection_token"]; ok && v != nil {
		if s, ok := asString(v, []string{"selection_token"}, errs); ok {
			if checkStringBounds(s, 1, 128, nil, []string{"selection_token"}, errs) {
				token = strings.TrimSpace(s)
			}
		}
	}
	checkAllowedFields(obj, allowed, nil, errs)
	if len(errs.Issues) == 0 {
		hasIDs := len(ids) > 0
		hasTok := token != ""
		if hasIDs == hasTok {
			errs.Add("Provide exactly one of ids or selection_token")
		}
	}
	return errs
}

func validateGalleryCollectionCreateRequest(raw []byte) *ValidationErrors {
	obj, _ := decodeJSONObject(raw)
	errs := &ValidationErrors{}
	allowed := map[string]struct{}{"name": {}}
	if v, ok := obj["name"]; !ok {
		errs.Add("Field required", "name")
	} else if s, ok := asString(v, []string{"name"}, errs); ok {
		if checkStringBounds(s, 0, 200, nil, []string{"name"}, errs) {
			collapsed := strings.Join(strings.Fields(s), " ")
			if collapsed == "" {
				errs.Add("Collection name must not be empty", "name")
			} else if len([]rune(collapsed)) > 60 {
				errs.Add("Collection name must be at most 60 characters", "name")
			}
		}
	}
	checkAllowedFields(obj, allowed, nil, errs)
	return errs
}

func validatePromptSnippetCreateRequest(raw []byte) *ValidationErrors {
	obj, _ := decodeJSONObject(raw)
	errs := &ValidationErrors{}
	allowed := map[string]struct{}{"title": {}, "prompt": {}, "favorite": {}}
	for _, pair := range []struct {
		key    string
		maxLen int
	}{{"title", 160}, {"prompt", 32000}} {
		if v, ok := obj[pair.key]; !ok {
			errs.Add("Field required", pair.key)
		} else if s, ok := asString(v, []string{pair.key}, errs); ok {
			if checkStringBounds(s, 1, pair.maxLen, nil, []string{pair.key}, errs) {
				if strings.TrimSpace(s) == "" {
					errs.Add("value must not be empty", pair.key)
				}
			}
		}
	}
	if v, ok := obj["favorite"]; ok {
		asBoolLax(v, []string{"favorite"}, errs)
	}
	checkAllowedFields(obj, allowed, nil, errs)
	return errs
}

func validateAgentConversationCreateRequest(raw []byte) *ValidationErrors {
	obj, _ := decodeJSONObject(raw)
	errs := &ValidationErrors{}
	allowed := map[string]struct{}{"title": {}}
	if v, ok := obj["title"]; ok && v != nil {
		if s, ok := asString(v, []string{"title"}, errs); ok {
			checkStringBounds(s, 0, 200, nil, []string{"title"}, errs)
		}
	}
	checkAllowedFields(obj, allowed, nil, errs)
	return errs
}

var clientTurnIDRe = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

func validateAgentTurnRequest(raw []byte) *ValidationErrors {
	obj, _ := decodeJSONObject(raw)
	errs := &ValidationErrors{}
	allowed := map[string]struct{}{
		"client_turn_id": {}, "text": {}, "attachments": {}, "image_params": {},
		"action": {}, "source_turn_id": {}, "branch_revision": {}, "allow_image_tools": {},
	}

	if v, ok := obj["client_turn_id"]; !ok {
		errs.Add("Field required", "client_turn_id")
	} else if s, ok := asString(v, []string{"client_turn_id"}, errs); ok {
		checkStringBounds(s, 8, 64, clientTurnIDRe, []string{"client_turn_id"}, errs)
	}

	if v, ok := obj["text"]; !ok {
		errs.Add("Field required", "text")
	} else if s, ok := asString(v, []string{"text"}, errs); ok {
		if checkStringBounds(s, 1, 200000, nil, []string{"text"}, errs) {
			if strings.TrimSpace(s) == "" {
				errs.Add("text must not be empty", "text")
			} else if len([]rune(s)) > 8000 {
				errs.Add("text exceeds 8000 characters", "text")
			}
		}
	}

	action := "continue"
	if v, ok := obj["action"]; ok && v != nil {
		if s, ok := asString(v, []string{"action"}, errs); ok {
			if checkLiteral(s, []string{"continue", "edit", "regenerate"}, []string{"action"}, errs) {
				action = s
			}
		}
	}
	_, hasSource := obj["source_turn_id"]
	if obj["source_turn_id"] == nil {
		hasSource = false
	}
	_, hasRev := obj["branch_revision"]
	if obj["branch_revision"] == nil {
		hasRev = false
	}
	checkAllowedFields(obj, allowed, nil, errs)
	if len(errs.Issues) == 0 && action != "continue" && (!hasSource || !hasRev) {
		errs.Add("edit/regenerate require source_turn_id and branch_revision")
	}
	return errs
}

func validateOverallConfigUpdateRequest(raw []byte) *ValidationErrors {
	obj, _ := decodeJSONObject(raw)
	errs := &ValidationErrors{}
	allowed := map[string]struct{}{"updates": {}}
	itemAllowed := map[string]struct{}{"name": {}, "value": {}, "clear_override": {}}

	if v, ok := obj["updates"]; ok {
		arr, ok := v.([]any)
		if !ok {
			errs.Add("Input should be a valid list", "updates")
		} else {
			for idx, rawItem := range arr {
				idxStr := strconv.Itoa(idx)
				itemMap, ok := rawItem.(map[string]any)
				if !ok {
					errs.Add("Input should be a valid dictionary or object to extract fields from", "updates", idxStr)
					continue
				}
				if nv, ok := itemMap["name"]; !ok {
					errs.Add("Field required", "updates", idxStr, "name")
				} else if s, ok := asString(nv, []string{"updates", idxStr, "name"}, errs); ok {
					checkStringBounds(s, 1, 128, nil, []string{"updates", idxStr, "name"}, errs)
				}
				clearOverride := false
				if cv, ok := itemMap["clear_override"]; ok && cv != nil {
					if b, ok := asBoolLax(cv, []string{"updates", idxStr, "clear_override"}, errs); ok {
						clearOverride = b
					}
				}
				hasVal := itemMap["value"] != nil
				itemErrBefore := len(errs.Issues)
				checkAllowedFields(itemMap, itemAllowed, []string{"updates", idxStr}, errs)
				if len(errs.Issues) == itemErrBefore && clearOverride && hasVal {
					errs.Add("clear_override cannot be combined with value", "updates", idxStr)
				}
			}
		}
	}
	checkAllowedFields(obj, allowed, nil, errs)
	return errs
}

var _ = url.Parse
