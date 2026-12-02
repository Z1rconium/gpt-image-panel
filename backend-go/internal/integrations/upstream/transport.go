package upstream

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/apipaths"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/validators"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/httpx"
)

const (
	MaxImageRedirects         = 3
	ImageDownloadChunkSize    = 1024 * 1024
	UpstreamResponseChunkSize = 1024 * 1024
	DownloadConcurrency       = 3
	upstreamLabel             = "Upstream API"
)

// ReadLimitedBytes reads at most maxBytes from r (checking Content-Length first).
func ReadLimitedBytes(r io.Reader, contentLength int64, maxBytes int64) ([]byte, error) {
	if contentLength > maxBytes && contentLength > 0 {
		return nil, &UpstreamImageDownloadError{
			Message: fmt.Sprintf("Image too large: %d bytes (max %d)", contentLength, maxBytes),
		}
	}
	lr := io.LimitReader(r, maxBytes+1)
	buf, err := io.ReadAll(lr)
	if err != nil {
		return nil, &UpstreamImageDownloadError{Message: fmt.Sprintf("Failed to read image response: %v", err), Err: err}
	}
	if int64(len(buf)) > maxBytes {
		return nil, &UpstreamImageDownloadError{
			Message: fmt.Sprintf("Image too large: %d bytes (max %d)", len(buf), maxBytes),
		}
	}
	return buf, nil
}

// ReadLimitedTextResponse reads up to maxBytes of UTF-8 text from resp.Body.
func ReadLimitedTextResponse(resp *http.Response, maxBytes int64, label string) (string, error) {
	if label == "" {
		label = "Upstream response"
	}
	if resp.ContentLength > maxBytes && resp.ContentLength > 0 {
		return "", &UpstreamAPIError{
			Message: fmt.Sprintf("%s too large: %d bytes (max %d)", label, resp.ContentLength, maxBytes),
		}
	}
	buf, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return "", &UpstreamAPIError{Message: fmt.Sprintf("Failed to read %s: %v", label, err), Err: err}
	}
	if int64(len(buf)) > maxBytes {
		return "", &UpstreamAPIError{
			Message: fmt.Sprintf("%s too large: %d bytes (max %d)", label, len(buf), maxBytes),
		}
	}
	return string(buf), nil
}

func spoolLimitedResponse(resp *http.Response, maxBytes int64, label string) (path string, preview string, err error) {
	if resp.ContentLength > maxBytes && resp.ContentLength > 0 {
		return "", "", &UpstreamAPIError{
			Message: fmt.Sprintf("%s too large: %d bytes (max %d)", label, resp.ContentLength, maxBytes),
		}
	}
	f, err := os.CreateTemp("", "upstream-json-*.tmp")
	if err != nil {
		return "", "", &UpstreamAPIError{Message: fmt.Sprintf("Failed to spool %s: %v", label, err), Err: err}
	}
	tmpPath := f.Name()
	cleanup := true
	defer func() {
		_ = f.Close()
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	buf := make([]byte, 64*1024)
	var total int64
	var prev []byte
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			total += int64(n)
			if total > maxBytes {
				return "", "", &UpstreamAPIError{
					Message: fmt.Sprintf("%s too large: %d bytes (max %d)", label, total, maxBytes),
				}
			}
			if len(prev) < 2048 {
				need := min(2048-len(prev), n)
				prev = append(prev, buf[:need]...)
			}
			if _, werr := f.Write(buf[:n]); werr != nil {
				return "", "", &UpstreamAPIError{Message: fmt.Sprintf("Failed to write %s: %v", label, werr), Err: werr}
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return "", "", &UpstreamAPIError{Message: fmt.Sprintf("Failed to read %s: %v", label, rerr), Err: rerr}
		}
	}
	cleanup = false
	return tmpPath, string(prev), nil
}

func decodeSSEFrame(frame []byte, label string) (map[string]any, error) {
	text := string(frame)
	var dataLines []string
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(line, "data:") {
			dataLines = append(dataLines, strings.TrimSpace(line[5:]))
		}
	}
	if len(dataLines) == 0 {
		return nil, nil
	}
	data := strings.TrimSpace(strings.Join(dataLines, "\n"))
	if data == "" || data == "[DONE]" {
		return nil, nil
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(data), &obj); err != nil {
		preview := data
		if len(preview) > 200 {
			preview = preview[:200]
		}
		return nil, &UpstreamAPIError{Message: fmt.Sprintf("%s contains malformed SSE JSON: %s", label, preview), Err: err}
	}
	return obj, nil
}

// IterBoundedSSEJSONEvents incrementally parses SSE JSON events within maxTotalBytes and maxFrameBytes.
func IterBoundedSSEJSONEvents(
	r io.Reader,
	maxTotalBytes int64,
	maxFrameBytes int,
	label string,
	onEvent func(map[string]any) error,
) error {
	if label == "" {
		label = "Upstream stream"
	}
	var total int64
	var pending []byte
	buf := make([]byte, 64*1024)
	for {
		n, rerr := r.Read(buf)
		if n > 0 {
			total += int64(n)
			if total > maxTotalBytes {
				return &UpstreamAPIError{Message: fmt.Sprintf("%s exceeded max size (%d bytes)", label, maxTotalBytes)}
			}
			chunk := bytes.ReplaceAll(buf[:n], []byte("\r\n"), []byte("\n"))
			pending = append(pending, chunk...)
			for {
				idx := bytes.Index(pending, []byte("\n\n"))
				if idx == -1 {
					if len(pending) > maxFrameBytes {
						return &UpstreamAPIError{Message: fmt.Sprintf("%s frame exceeded max size (%d bytes)", label, maxFrameBytes)}
					}
					break
				}
				frame := pending[:idx]
				pending = pending[idx+2:]
				if len(frame) > maxFrameBytes {
					return &UpstreamAPIError{Message: fmt.Sprintf("%s frame exceeded max size (%d bytes)", label, maxFrameBytes)}
				}
				ev, err := decodeSSEFrame(frame, label)
				if err != nil {
					return err
				}
				if ev != nil {
					if err := onEvent(ev); err != nil {
						return err
					}
				}
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return &UpstreamAPIError{Message: fmt.Sprintf("%s read error: %v", label, rerr), Err: rerr}
		}
	}
	if len(bytes.TrimSpace(pending)) > 0 {
		if len(pending) > maxFrameBytes {
			return &UpstreamAPIError{Message: fmt.Sprintf("%s frame exceeded max size (%d bytes)", label, maxFrameBytes)}
		}
		ev, err := decodeSSEFrame(pending, label)
		if err != nil {
			return err
		}
		if ev != nil {
			if err := onEvent(ev); err != nil {
				return err
			}
		}
	}
	return nil
}

// ParseUpstreamJSONResponse spools a bounded upstream JSON/error response and decodes it into a map.
func ParseUpstreamJSONResponse(resp *http.Response, apiPath string, progress ProgressFunc, secrets ...string) (map[string]any, string, error) {
	// maxBytes enforced by caller when known; see ParseUpstreamJSONResponseBounded.
	maxBytes := int64(16) * 1024 * 1024
	return ParseUpstreamJSONResponseBounded(resp, maxBytes, apiPath, progress, secrets...)
}

// ParseUpstreamJSONResponseBounded spools up to maxBytes from resp and decodes JSON or raises UpstreamAPIError.
func ParseUpstreamJSONResponseBounded(resp *http.Response, maxBytes int64, apiPath string, progress ProgressFunc, secrets ...string) (map[string]any, string, error) {
	path, preview, err := spoolLimitedResponse(resp, maxBytes, "Upstream JSON response")
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = os.Remove(path) }()

	if progress != nil {
		progress("received_api_response", "Received upstream API response")
	}
	ct := resp.Header.Get("Content-Type")
	isJSON := IsJSONContentType(ct) || LooksLikeJSONBody(preview)

	if resp.StatusCode >= 400 {
		f, oerr := os.Open(path)
		var errText string
		if oerr == nil {
			b, _ := io.ReadAll(io.LimitReader(f, 65536))
			errText = string(b)
			_ = f.Close()
		}
		return nil, "", RaiseUpstreamError(resp.StatusCode, errText, isJSON, apiPath, secrets...)
	}
	if !isJSON {
		p := preview
		if len(p) > 200 {
			p = p[:200]
		}
		return nil, "", &UpstreamAPIError{Message: fmt.Sprintf("Upstream returned non-JSON content-type (%d): %s", resp.StatusCode, p)}
	}
	if progress != nil {
		progress("parsing_json_response", "Parsing JSON response")
	}
	raw, rerr := os.ReadFile(path)
	if rerr != nil {
		return nil, "", &UpstreamAPIError{Message: fmt.Sprintf("Failed to read spooled response: %v", rerr), Err: rerr}
	}
	var result map[string]any
	if err := json.Unmarshal(raw, &result); err != nil {
		p := preview
		if len(p) > 200 {
			p = p[:200]
		}
		return nil, "", &UpstreamAPIError{Message: fmt.Sprintf("Upstream returned non-JSON (%d): %s", resp.StatusCode, p), Err: err}
	}
	if result == nil {
		return nil, "", &UpstreamAPIError{Message: "Upstream JSON response must be an object"}
	}
	return result, preview, nil
}

// ParseUpstreamChatCompletionResponse parses either JSON or non-streaming SSE chat completion replies.
func ParseUpstreamChatCompletionResponse(resp *http.Response, maxBytes int64, apiPath string, progress ProgressFunc, secrets ...string) (map[string]any, string, error) {
	path, preview, err := spoolLimitedResponse(resp, maxBytes, "Upstream chat response")
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = os.Remove(path) }()

	if progress != nil {
		progress("received_api_response", "Received upstream API response")
	}
	ct := resp.Header.Get("Content-Type")
	isJSON := IsJSONContentType(ct) || LooksLikeJSONBody(preview)
	isSSE := strings.Contains(strings.ToLower(ct), "text/event-stream") || strings.HasPrefix(strings.TrimLeft(preview, " \t\r\n"), "data:")

	if resp.StatusCode >= 400 {
		f, oerr := os.Open(path)
		var errText string
		if oerr == nil {
			b, _ := io.ReadAll(io.LimitReader(f, 65536))
			errText = string(b)
			_ = f.Close()
		}
		return nil, "", RaiseUpstreamError(resp.StatusCode, errText, isJSON, apiPath, secrets...)
	}
	if progress != nil {
		progress("parsing_json_response", "Parsing upstream response")
	}
	raw, rerr := os.ReadFile(path)
	if rerr != nil {
		return nil, "", &UpstreamAPIError{Message: fmt.Sprintf("Failed to read spooled chat response: %v", rerr), Err: rerr}
	}
	if isJSON {
		var result map[string]any
		if err := json.Unmarshal(raw, &result); err != nil {
			p := preview
			if len(p) > 200 {
				p = p[:200]
			}
			return nil, "", &UpstreamAPIError{Message: fmt.Sprintf("Upstream returned non-JSON (%d): %s", resp.StatusCode, p), Err: err}
		}
		if result == nil {
			return nil, "", &UpstreamAPIError{Message: "Upstream chat response must be an object"}
		}
		return result, preview, nil
	}
	if isSSE {
		events, err := ParseSSEEvents(string(raw))
		if err != nil {
			return nil, "", err
		}
		if len(events) == 0 {
			p := preview
			if len(p) > 200 {
				p = p[:200]
			}
			return nil, "", &UpstreamAPIError{Message: fmt.Sprintf("No SSE chat completion events in upstream response: %s", p)}
		}
		return map[string]any{"_sse_events": events}, preview, nil
	}
	p := preview
	if len(p) > 200 {
		p = p[:200]
	}
	return nil, "", &UpstreamAPIError{Message: fmt.Sprintf("Upstream returned unsupported content-type (%d): %s", resp.StatusCode, p)}
}

// DownloadImageURL downloads an external image URL following at most MaxImageRedirects SSRF-validated hops.
func DownloadImageURL(ctx context.Context, pool *httpx.ClientPool, cfg *config.Config, imageURL string) ([]byte, error) {
	maxBytes := int64(50) * 1024 * 1024
	ua := "gpt-image-panel"
	if cfg != nil {
		if cfg.MaxFileSizeMB > 0 {
			maxBytes = int64(cfg.MaxFileSizeMB) * 1024 * 1024
		}
		if cfg.UpstreamUserAgent != "" {
			ua = cfg.UpstreamUserAgent
		}
	}
	client, err := pool.Get(httpx.TimeoutUpstream, "", true)
	if err != nil {
		return nil, &UpstreamImageDownloadError{Message: fmt.Sprintf("Failed to obtain download client: %v", err), Err: err}
	}
	current := imageURL
	for hop := 0; hop <= MaxImageRedirects; hop++ {
		target, err := httpx.PrepareOutgoingURL(current, func(u string) error {
			return validators.ValidateImageURL(ctx, u, nil)
		})
		if err != nil {
			return nil, &UpstreamImageDownloadError{Message: err.Error(), Err: err}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
		if err != nil {
			return nil, &UpstreamImageDownloadError{Message: err.Error(), Err: err}
		}
		req.Header.Set("User-Agent", ua)
		resp, err := client.Do(req)
		if err != nil {
			return nil, &UpstreamImageDownloadError{Message: fmt.Sprintf("Failed to download image from %s: %v", current, err), Err: err}
		}
		if resp.StatusCode >= 300 && resp.StatusCode < 400 {
			loc := resp.Header.Get("Location")
			_ = resp.Body.Close()
			if loc == "" {
				return nil, &UpstreamImageDownloadError{Message: fmt.Sprintf("Image URL redirect missing Location: %s", current)}
			}
			baseU, _ := url.Parse(current)
			nextU, uerr := url.Parse(loc)
			if uerr != nil || baseU == nil {
				return nil, &UpstreamImageDownloadError{Message: fmt.Sprintf("Invalid image redirect URL: %s", loc)}
			}
			current = baseU.ResolveReference(nextU).String()
			continue
		}
		if resp.StatusCode != http.StatusOK {
			_ = resp.Body.Close()
			return nil, &UpstreamImageDownloadError{Message: fmt.Sprintf("Failed to download image from %s: %d", current, resp.StatusCode)}
		}
		data, rerr := ReadLimitedBytes(resp.Body, resp.ContentLength, maxBytes)
		_ = resp.Body.Close()
		return data, rerr
	}
	return nil, &UpstreamImageDownloadError{Message: "Image URL redirected too many times"}
}

func hasDataURLPrefix(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	return len(trimmed) >= 5 && strings.EqualFold(trimmed[:5], "data:")
}

func hasInlineImageData(imageData map[string]any) bool {
	if s, ok := imageData["b64_json"].(string); ok && s != "" {
		return true
	}
	if s, ok := imageData["url"].(string); ok && hasDataURLPrefix(s) {
		return true
	}
	return false
}

func parseBase64ImageDataURL(raw string) (payload string, isDataURL bool, err error) {
	trimmed := strings.TrimSpace(raw)
	if !hasDataURLPrefix(trimmed) {
		return "", false, nil
	}
	header, body, ok := strings.Cut(trimmed[5:], ",")
	if !ok {
		return "", true, &UpstreamImageDownloadError{Message: "Invalid image data URL: missing comma separator"}
	}
	parts := strings.Split(header, ";")
	mediaType := strings.ToLower(strings.TrimSpace(parts[0]))
	if !strings.HasPrefix(mediaType, "image/") || len(mediaType) <= len("image/") {
		return "", true, &UpstreamImageDownloadError{Message: "Unsupported data URL media type: only image/* data URLs are allowed"}
	}
	hasBase64 := false
	for _, p := range parts[1:] {
		if strings.EqualFold(strings.TrimSpace(p), "base64") {
			hasBase64 = true
			break
		}
	}
	if !hasBase64 {
		return "", true, &UpstreamImageDownloadError{Message: "Unsupported image data URL: only base64-encoded image data URLs are supported"}
	}
	if strings.TrimSpace(body) == "" {
		return "", true, &UpstreamImageDownloadError{Message: "Invalid image data URL: empty base64 payload"}
	}
	return body, true, nil
}

func decodeBase64Image(b64 string, maxBytes int64) ([]byte, error) {
	maxB64Chars := int(((maxBytes+2)/3)*4 + 4)
	if len(b64) > maxB64Chars+maxB64Chars/16+64 {
		return nil, &UpstreamImageDownloadError{
			Message: fmt.Sprintf("Image too large: base64 payload is %d chars (max %d)", len(b64), maxB64Chars),
		}
	}
	var raw []byte
	var err error
	if len(b64) <= maxB64Chars {
		raw, err = base64.StdEncoding.DecodeString(b64)
	}
	if len(b64) > maxB64Chars || err != nil {
		// Also accept base64 without padding or whitespace if upstream inserted newlines.
		cleaned := whitespaceRe.ReplaceAllString(b64, "")
		if len(cleaned) > maxB64Chars {
			return nil, &UpstreamImageDownloadError{
				Message: fmt.Sprintf("Image too large: base64 payload is %d chars (max %d)", len(cleaned), maxB64Chars),
			}
		}
		raw, err = base64.StdEncoding.DecodeString(cleaned)
		if err != nil {
			raw, err = base64.RawStdEncoding.DecodeString(cleaned)
		}
	}
	if err != nil {
		return nil, &UpstreamImageDownloadError{Message: fmt.Sprintf("Invalid base64 image data: %v", err), Err: err}
	}
	if int64(len(raw)) > maxBytes {
		return nil, &UpstreamImageDownloadError{Message: fmt.Sprintf("Image too large: %d bytes (max %d)", len(raw), maxBytes)}
	}
	return raw, nil
}

// ExtractImageBytes decodes b64_json or data URLs, or downloads url into validated raw image bytes.
func ExtractImageBytes(ctx context.Context, pool *httpx.ClientPool, cfg *config.Config, imageData map[string]any, responsePreview string, maxBytes int64) ([]byte, error) {
	if b64, ok := imageData["b64_json"].(string); ok && b64 != "" {
		delete(imageData, "b64_json")
		if payload, isDataURL, err := parseBase64ImageDataURL(b64); isDataURL {
			if err != nil {
				return nil, err
			}
			b64 = payload
		}
		return decodeBase64Image(b64, maxBytes)
	}
	if u, ok := imageData["url"].(string); ok && u != "" {
		if payload, isDataURL, err := parseBase64ImageDataURL(u); isDataURL {
			delete(imageData, "url")
			if err != nil {
				return nil, err
			}
			return decodeBase64Image(payload, maxBytes)
		}
		return DownloadImageURL(ctx, pool, cfg, u)
	}
	return nil, &UpstreamImageDownloadError{
		Message: fmt.Sprintf("No image data (b64_json or url) in upstream response: %s", responsePreview),
	}
}

// ClassifyProbeStatus converts OPTIONS/HEAD HTTP response status into preset probe status/message.
func ClassifyProbeStatus(method string, status int) (string, string) {
	if status == 200 || status == 204 {
		return "ok", fmt.Sprintf("%s probe succeeded with HTTP %d", method, status)
	}
	if status == 401 || status == 403 {
		return "ok", fmt.Sprintf("%s probe reached the endpoint and got HTTP %d", method, status)
	}
	if method == http.MethodOptions && (status == 404 || status == 410) {
		return "warning", fmt.Sprintf("%s probe returned HTTP %d; upstream may only support POST", method, status)
	}
	if status == 404 || status == 410 {
		return "error", fmt.Sprintf("%s probe returned HTTP %d; check API URL/path", method, status)
	}
	if status == 405 || status == 501 {
		return "warning", fmt.Sprintf("%s probe is not supported by upstream (HTTP %d)", method, status)
	}
	if status >= 300 && status < 400 {
		return "error", fmt.Sprintf("%s probe returned redirect HTTP %d; redirects are not followed", method, status)
	}
	if status >= 500 {
		return "warning", fmt.Sprintf("%s probe reached upstream but got HTTP %d", method, status)
	}
	return "ok", fmt.Sprintf("%s probe reached upstream with HTTP %d", method, status)
}

// ProbeUpstreamEndpoint probes an upstream URL via OPTIONS/HEAD without sending paid generation requests.
func ProbeUpstreamEndpoint(ctx context.Context, pool *httpx.ClientPool, cfg *config.Config, apiURL, apiPath, apiKey string) (map[string]any, error) {
	upstreamURL := apipaths.BuildUpstreamURL(apiURL, apiPath)
	target, err := httpx.PrepareOutgoingURL(upstreamURL, func(u string) error {
		return validators.ValidateUpstreamURL(ctx, u, false, nil)
	})
	if err != nil {
		return nil, err
	}
	client, err := pool.Get(httpx.TimeoutProbe, "", true)
	if err != nil {
		return nil, err
	}
	ua := "gpt-image-panel"
	if cfg != nil && cfg.UpstreamUserAgent != "" {
		ua = cfg.UpstreamUserAgent
	}

	var probeErrors []string
	var unsupportedResult map[string]any
	for _, method := range []string{http.MethodOptions, http.MethodHead} {
		req, err := http.NewRequestWithContext(ctx, method, target, nil)
		if err != nil {
			probeErrors = append(probeErrors, method+": "+err.Error())
			continue
		}
		req.Header.Set("User-Agent", ua)
		if apiKey != "" {
			req.Header.Set("Authorization", "Bearer "+apiKey)
		}
		resp, err := client.Do(req)
		if err != nil {
			probeErrors = append(probeErrors, method+": "+err.Error())
			continue
		}
		_ = resp.Body.Close()
		st, msg := ClassifyProbeStatus(method, resp.StatusCode)
		res := map[string]any{
			"status":      st,
			"message":     msg,
			"method":      method,
			"status_code": resp.StatusCode,
		}
		if resp.StatusCode == 405 || resp.StatusCode == 501 {
			unsupportedResult = res
			continue
		}
		return res, nil
	}
	if unsupportedResult != nil {
		return unsupportedResult, nil
	}
	return map[string]any{
		"status":      "error",
		"message":     "Upstream probe failed: " + strings.Join(probeErrors, "; "),
		"method":      nil,
		"status_code": nil,
	}, nil
}

// Unused helper kept internal; silence unused bufio import if not needed.
var _ = bufio.MaxScanTokenSize
var _ = strconv.Itoa
