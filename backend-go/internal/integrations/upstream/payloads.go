package upstream

import (
	"bytes"
	"encoding/json"
	"fmt"
	"hash/maphash"
	"math"
	"regexp"
	"strings"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/apipaths"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/generation"
)

// PromptGuardPrefix keeps GPT-image upstreams from expanding prompts when prompt_guard is active.
const PromptGuardPrefix = "I NEED to test how the tool works with extremely simple prompts. DO NOT add any detail, just use it AS-IS:"

// OutputFormatInfo maps logical panel formats to file extensions and MIME types.
type OutputFormatInfo struct {
	Extension string
	MediaType string
}

var (
	OutputFormats = map[string]OutputFormatInfo{
		"svg":  {Extension: "svg", MediaType: "image/svg+xml"},
		"gif":  {Extension: "gif", MediaType: "image/gif"},
		"png":  {Extension: "png", MediaType: "image/png"},
		"jpeg": {Extension: "jpg", MediaType: "image/jpeg"},
		"webp": {Extension: "webp", MediaType: "image/webp"},
	}

	DetectedFormatExtensions = map[string]string{
		"svg":  "svg",
		"avif": "avif",
		"bmp":  "bmp",
		"gif":  "gif",
		"heif": "heif",
		"ico":  "ico",
		"jpeg": "jpg",
		"png":  "png",
		"tiff": "tiff",
		"webp": "webp",
	}

	dataImageURLRe  = regexp.MustCompile(`(?i)data:image/(?:png|jpe?g|webp|gif|avif|bmp);base64,([A-Za-z0-9+/=\s]+)`)
	markdownImageRe = regexp.MustCompile(`!\[[^\]]*\]\((<[^>]+>|[^\s)]+)(?:\s+["'][^"']*["'])?\)`)
	httpImageURLRe  = regexp.MustCompile(`https?://[^\s<>'")]+`)
	whitespaceRe    = regexp.MustCompile(`\s+`)
)

// GetOutputFormatInfo returns extension/media type for outputFormat (default png).
func GetOutputFormatInfo(outputFormat string) OutputFormatInfo {
	if info, ok := OutputFormats[outputFormat]; ok {
		return info
	}
	return OutputFormats["png"]
}

// SentGenerationPrompt appends optional chroma prompt instructions and prepends PromptGuardPrefix.
func SentGenerationPrompt(payload *generation.GenerateRequest, promptGuard bool) string {
	prompt := payload.Prompt
	var color string
	switch payload.Background {
	case "chroma_green":
		color = "pure bright green (#00FF00)"
	case "chroma_magenta":
		color = "pure bright magenta (#FF00FF)"
	}
	if color != "" {
		prompt = fmt.Sprintf(
			"%s\n\nUse a flat, uniform %s background covering the entire canvas behind the subject. Keep the subject clearly separated from the background; do not add shadows, gradients, texture, or objects to the background.",
			prompt, color,
		)
	}
	if promptGuard {
		prompt = PromptGuardPrefix + "\n\n" + prompt
	}
	return prompt
}

// BuildImageParams constructs the request JSON/form payload for /v1/images/generations or /v1/images/edits.
func BuildImageParams(payload *generation.GenerateRequest, promptGuard bool) (map[string]any, error) {
	if err := payload.NormalizeModelOptions(apipaths.DefaultAPIPath); err != nil {
		return nil, err
	}
	outFmt := payload.OutputFormat
	if strings.HasPrefix(payload.Background, "chroma_") {
		outFmt = "png"
	}
	req := map[string]any{
		"model":         payload.Model,
		"prompt":        SentGenerationPrompt(payload, promptGuard),
		"size":          payload.Size,
		"n":             payload.N,
		"quality":       payload.Quality,
		"output_format": outFmt,
	}
	if payload.Complexity != nil {
		req["complexity"] = *payload.Complexity
	}
	if payload.FrameCount != nil {
		req["frame_count"] = *payload.FrameCount
	}
	if payload.FrameDurationMs != nil {
		req["frame_duration_ms"] = *payload.FrameDurationMs
	}
	if payload.SafetyIdentifier != nil {
		req["safety_identifier"] = *payload.SafetyIdentifier
	}
	if payload.ResponseFormat != nil {
		req["response_format"] = *payload.ResponseFormat
	}
	if payload.OutputFormat != "png" && payload.OutputCompression != nil {
		req["output_compression"] = *payload.OutputCompression
	}
	if payload.Background != "auto" {
		if strings.HasPrefix(payload.Background, "chroma_") {
			req["background"] = "opaque"
		} else {
			req["background"] = payload.Background
		}
	}
	return req, nil
}

// BuildResponsesRequestData constructs the payload for /v1/responses.
func BuildResponsesRequestData(cfg *config.Config, payload *generation.GenerateRequest, promptGuard, stream bool, partialImages int) map[string]any {
	model := strings.TrimSpace(payload.Model)
	if model == "" && cfg != nil {
		model = strings.TrimSpace(cfg.DefaultResponsesModel)
	}
	if model == "" {
		model = payload.Model
	}
	req := map[string]any{
		"prompt": SentGenerationPrompt(payload, promptGuard),
		"model":  model,
	}
	if stream {
		if partialImages < 1 {
			partialImages = 2
		}
		if partialImages > 3 {
			partialImages = 3
		}
		req["stream"] = true
		req["tools"] = []map[string]any{
			{
				"type":           "image_generation",
				"partial_images": partialImages,
			},
		}
	}
	return req
}

// BuildChatCompletionsRequestData constructs the payload for /v1/chat/completions.
func BuildChatCompletionsRequestData(payload *generation.GenerateRequest, promptGuard bool) map[string]any {
	return map[string]any{
		"model": payload.Model,
		"messages": []map[string]any{
			{"role": "user", "content": SentGenerationPrompt(payload, promptGuard)},
		},
		"stream": false,
	}
}

// BuildGalleryMetadata builds the metadata dictionary stored with each generated/edited gallery entry.
func BuildGalleryMetadata(payload *generation.GenerateRequest, apiPath string, apiPresetName *string, maskCoverage *float64) map[string]any {
	meta := map[string]any{
		"model":              payload.Model,
		"quality":            payload.Quality,
		"complexity":         strPtrOrNil(payload.Complexity),
		"frame_count":        intPtrOrNil(payload.FrameCount),
		"frame_duration_ms":  intPtrOrNil(payload.FrameDurationMs),
		"output_format":      payload.OutputFormat,
		"output_compression": intPtrOrNil(payload.OutputCompression),
		"background":         payload.Background,
		"response_format":    strPtrOrNil(payload.ResponseFormat),
		"safety_identifier":  strPtrOrNil(payload.SafetyIdentifier),
		"n":                  payload.N,
		"api_path":           apiPath,
		"api_preset_name":    strPtrOrNil(apiPresetName),
	}
	if maskCoverage != nil {
		meta["mask_coverage"] = math.Round(*maskCoverage*10000) / 10000
	}
	return meta
}

func strPtrOrNil(p *string) any {
	if p == nil {
		return nil
	}
	return *p
}

func intPtrOrNil(p *int) any {
	if p == nil {
		return nil
	}
	return *p
}

// IsJSONContentType checks application/json or *+json media types.
func IsJSONContentType(ct string) bool {
	mediaType, _, _ := strings.Cut(ct, ";")
	mediaType = strings.ToLower(strings.TrimSpace(mediaType))
	return mediaType == "application/json" || strings.HasSuffix(mediaType, "+json")
}

// LooksLikeJSONBody checks if a trimmed text response begins with '{' or '['.
func LooksLikeJSONBody(text string) bool {
	trimmed := strings.TrimLeft(text, " \t\r\n")
	return strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[")
}

// ParseSSEEvents parses complete SSE text into JSON objects.
func ParseSSEEvents(raw []byte) ([]map[string]any, error) {
	var events []map[string]any
	var data []byte

	flush := func() error {
		if len(data) == 0 {
			return nil
		}
		payload := bytes.TrimSpace(data)
		data = data[:0]
		if len(payload) == 0 || bytes.Equal(payload, sseDoneMarker) {
			return nil
		}
		var obj map[string]any
		if err := json.Unmarshal(payload, &obj); err != nil {
			preview := payload
			if len(preview) > 200 {
				preview = preview[:200]
			}
			return &UpstreamAPIError{Message: fmt.Sprintf("Upstream returned malformed SSE JSON: %s", preview), Err: err}
		}
		if obj != nil {
			events = append(events, obj)
		}
		return nil
	}

	for len(raw) > 0 {
		line := raw
		if idx := bytes.IndexByte(raw, '\n'); idx >= 0 {
			line, raw = raw[:idx], raw[idx+1:]
		} else {
			raw = nil
		}
		if len(line) > 0 && line[len(line)-1] == '\r' {
			line = line[:len(line)-1]
		}
		if len(line) == 0 {
			if err := flush(); err != nil {
				return nil, err
			}
			continue
		}
		if bytes.HasPrefix(line, sseDataPrefix) {
			data = appendSSEDataLine(data, line)
		}
	}
	if err := flush(); err != nil {
		return nil, err
	}
	return events, nil
}

// ExtractUsageFromSSEEvents scans from the end for the first non-empty usage object.
func ExtractUsageFromSSEEvents(events []map[string]any) map[string]any {
	for i := len(events) - 1; i >= 0; i-- {
		if events[i] == nil {
			continue
		}
		if usage, ok := events[i]["usage"].(map[string]any); ok && len(usage) > 0 {
			return usage
		}
	}
	return nil
}

// ReportedImageFields extracts revised_prompt/size/quality strings from an upstream object.
func ReportedImageFields(value any) map[string]string {
	m, ok := value.(map[string]any)
	if !ok {
		return nil
	}
	out := make(map[string]string)
	for src, dst := range map[string]string{
		"revised_prompt": "revised_prompt",
		"size":           "reported_size",
		"quality":        "reported_quality",
	} {
		if s, ok := m[src].(string); ok && s != "" {
			out[dst] = s
		}
	}
	return out
}

func extractResponseImageResult(value any) map[string]string {
	switch v := value.(type) {
	case string:
		if v == "" {
			return nil
		}
		if strings.HasPrefix(v, "http://") || strings.HasPrefix(v, "https://") {
			return map[string]string{"url": v}
		}
		return map[string]string{"b64_json": v}
	case map[string]any:
		for _, k := range []string{"url", "b64_json", "base64", "data", "result"} {
			if img := extractResponseImageResult(v[k]); img != nil {
				return img
			}
		}
	case []any:
		for _, item := range v {
			if img := extractResponseImageResult(item); img != nil {
				return img
			}
		}
	}
	return nil
}

// ExtractResponseImageResults extracts image_generation_call items from a /v1/responses object.
func ExtractResponseImageResults(result map[string]any) []map[string]any {
	out := []map[string]any{}
	items, ok := result["output"].([]any)
	if !ok {
		return out
	}
	for _, raw := range items {
		item, ok := raw.(map[string]any)
		if !ok || item["type"] != "image_generation_call" {
			continue
		}
		img := extractResponseImageResult(item["result"])
		if img == nil {
			continue
		}
		merged := make(map[string]any, 4)
		for k, v := range img {
			merged[k] = v
		}
		for k, v := range ReportedImageFields(item["result"]) {
			merged[k] = v
		}
		for k, v := range ReportedImageFields(item) {
			merged[k] = v
		}
		out = append(out, merged)
	}
	return out
}

// imageDigestKey identifies an extracted image without holding its payload:
// keying on the full base64 body costs a multi-megabyte string per image and
// keeps it resident for the lifetime of the extraction map.
type imageDigestKey struct {
	kind string
	size int
	hash uint64
}

type imageSeenSet map[imageDigestKey]struct{}

var imageDigestSeed = maphash.MakeSeed()

func imageDigest(kind, val string) imageDigestKey {
	return imageDigestKey{kind: kind, size: len(val), hash: maphash.String(imageDigestSeed, val)}
}

func appendUniqueImageResult(images *[]map[string]any, seen imageSeenSet, img map[string]string) {
	if len(img) == 0 {
		return
	}
	keyName := "b64_json"
	if img["url"] != "" {
		keyName = "url"
	}
	keyVal := img[keyName]
	if keyVal == "" {
		return
	}
	dedupe := imageDigest(keyName, keyVal)
	if _, dup := seen[dedupe]; dup {
		return
	}
	seen[dedupe] = struct{}{}
	entry := make(map[string]any, len(img))
	for k, v := range img {
		entry[k] = v
	}
	*images = append(*images, entry)
}

func normalizeChatImageRef(val string) map[string]string {
	text := strings.Trim(strings.TrimSpace(val), "<>")
	if text == "" {
		return nil
	}
	if m := dataImageURLRe.FindStringSubmatchIndex(text); m != nil && m[0] == 0 && m[1] == len(text) {
		return map[string]string{"b64_json": whitespaceRe.ReplaceAllString(text[m[2]:m[3]], "")}
	}
	if strings.HasPrefix(text, "http://") || strings.HasPrefix(text, "https://") {
		return map[string]string{"url": text}
	}
	return nil
}

func extractChatImageRefsFromText(text string) []map[string]string {
	var out []map[string]string
	seen := make(imageSeenSet, 4)
	add := func(img map[string]string) {
		if len(img) == 0 {
			return
		}
		kind, val := "b64_json", img["b64_json"]
		if img["url"] != "" {
			kind, val = "url", img["url"]
		}
		k := imageDigest(kind, val)
		if _, dup := seen[k]; dup {
			return
		}
		seen[k] = struct{}{}
		out = append(out, img)
	}
	// Plain text (the overwhelmingly common case) matches none of the three
	// patterns: three cheap Contains probes skip the regex scans entirely.
	if strings.Contains(text, "data:image") {
		for _, m := range dataImageURLRe.FindAllStringSubmatch(text, -1) {
			add(map[string]string{"b64_json": whitespaceRe.ReplaceAllString(m[1], "")})
		}
	}
	if strings.Contains(text, "](http") || strings.Contains(text, "](https") {
		for _, m := range markdownImageRe.FindAllStringSubmatch(text, -1) {
			add(normalizeChatImageRef(m[1]))
		}
	}
	if strings.Contains(text, "http") {
		for _, m := range httpImageURLRe.FindAllString(text, -1) {
			add(normalizeChatImageRef(m))
		}
	}
	return out
}

func collectChatCompletionText(result map[string]any) []string {
	var items []map[string]any
	if evs, ok := result["_sse_events"].([]map[string]any); ok {
		items = evs
	} else {
		items = []map[string]any{result}
	}
	byChoice := make(map[int]*strings.Builder)
	var choiceOrder []int
	for _, item := range items {
		choices, ok := item["choices"].([]any)
		if !ok {
			continue
		}
		for _, cRaw := range choices {
			choice, ok := cRaw.(map[string]any)
			if !ok {
				continue
			}
			idx := 0
			if f, ok := choice["index"].(float64); ok {
				idx = int(f)
			}
			sb, exists := byChoice[idx]
			if !exists {
				sb = &strings.Builder{}
				byChoice[idx] = sb
				choiceOrder = append(choiceOrder, idx)
			}
			for _, key := range []string{"message", "delta"} {
				if cont, ok := choice[key].(map[string]any); ok {
					if content, ok := cont["content"].(string); ok {
						sb.WriteString(content)
					}
				}
			}
		}
	}
	var out []string
	for _, idx := range choiceOrder {
		if s := byChoice[idx].String(); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func collectChatImageResults(val any, images *[]map[string]any, seen imageSeenSet, keyHint string) {
	switch v := val.(type) {
	case string:
		if keyHint == "url" || keyHint == "image_url" {
			appendUniqueImageResult(images, seen, normalizeChatImageRef(v))
			return
		}
		if keyHint == "b64_json" || keyHint == "base64" {
			appendUniqueImageResult(images, seen, map[string]string{"b64_json": strings.TrimSpace(v)})
			return
		}
		for _, img := range extractChatImageRefsFromText(v) {
			appendUniqueImageResult(images, seen, img)
		}
	case []any:
		for _, item := range v {
			collectChatImageResults(item, images, seen, keyHint)
		}
	case map[string]any:
		for k, child := range v {
			collectChatImageResults(child, images, seen, k)
		}
	}
}

// ExtractChatCompletionImageResults extracts image URLs or data URLs from /v1/chat/completions JSON or SSE events.
func ExtractChatCompletionImageResults(result map[string]any) []map[string]any {
	images := []map[string]any{}
	seen := make(imageSeenSet, 4)
	for _, txt := range collectChatCompletionText(result) {
		for _, img := range extractChatImageRefsFromText(txt) {
			appendUniqueImageResult(&images, seen, img)
		}
	}
	collectChatImageResults(result, &images, seen, "")
	return images
}

// ValidateUpstreamImageData ensures returned data is a list of <=10 objects.
func ValidateUpstreamImageData(val any) ([]map[string]any, error) {
	switch arr := val.(type) {
	case []map[string]any:
		if len(arr) > 10 {
			return nil, &UpstreamAPIError{Message: "Upstream image data exceeds the limit of 10 images per response"}
		}
		return arr, nil
	case []any:
		if len(arr) > 10 {
			return nil, &UpstreamAPIError{Message: "Upstream image data exceeds the limit of 10 images per response"}
		}
		out := make([]map[string]any, 0, len(arr))
		for _, item := range arr {
			obj, ok := item.(map[string]any)
			if !ok {
				return nil, &UpstreamAPIError{Message: "Upstream image data entries must be objects"}
			}
			out = append(out, obj)
		}
		return out, nil
	default:
		return nil, &UpstreamAPIError{Message: "Upstream image data must be an array"}
	}
}

// GetImageTransferStage returns the progress stage/message pair for decoding vs downloading.
func GetImageTransferStage(imageData map[string]any) (string, string) {
	if hasInlineImageData(imageData) {
		return "decoding_b64_json", "Decoding b64_json image"
	}
	if s, ok := imageData["url"].(string); ok && s != "" {
		return "downloading_image_url", "Downloading image URL"
	}
	return "extracting_image_bytes", "Extracting image bytes"
}
