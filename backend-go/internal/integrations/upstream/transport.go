package upstream

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strings"
	"sync"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/apipaths"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/httpx"
)

const (
	MaxImageRedirects         = 3
	ImageDownloadChunkSize    = 1024 * 1024
	UpstreamResponseChunkSize = 1024 * 1024
	DownloadConcurrency       = 3
	upstreamLabel             = "Upstream API"
)

const maxReadAllPrealloc = 16 * 1024 * 1024

// readAllSized reads r to EOF, pre-sizing the destination from the declared
// Content-Length when it is known and in bounds. io.ReadAll ignores any caller
// capacity, so known-length bodies are otherwise copied through doubling growth
// (worst case two full payload copies plus a 2x-sized final buffer).
func readAllSized(r io.Reader, contentLength int64, maxBytes int64) ([]byte, error) {
	limited := io.LimitReader(r, maxBytes+1)
	if contentLength > 0 && contentLength <= maxBytes {
		var buf bytes.Buffer
		// Reserve bytes.MinRead headroom so bytes.Buffer.ReadFrom does not double-grow
		// the buffer on the trailing EOF read, while capping upfront allocation for
		// untrusted Content-Length headers.
		prealloc := min(contentLength, maxReadAllPrealloc) + bytes.MinRead
		buf.Grow(int(prealloc))
		if _, err := buf.ReadFrom(limited); err != nil {
			return nil, err
		}
		return buf.Bytes(), nil
	}
	capLimit := math.MaxInt
	if maxBytes >= 0 && maxBytes < int64(math.MaxInt-2) {
		capLimit = int(maxBytes) + 2
	}
	buf := make([]byte, 0, min(bytes.MinRead, capLimit))
	for {
		if len(buf) == cap(buf) {
			nextCap := cap(buf) * 2
			if cap(buf) == bytes.MinRead {
				// Straddle power-of-two sizes (1 KiB..4 MiB) so exact 2^k payloads keep
				// headroom for the trailing (0, io.EOF) Read without one extra doubling.
				nextCap = 3 * bytes.MinRead
			}
			if nextCap > capLimit && len(buf) < capLimit {
				nextCap = capLimit
			}
			if nextCap <= cap(buf) {
				nextCap = cap(buf) + bytes.MinRead
			}
			nb := make([]byte, len(buf), nextCap)
			copy(nb, buf)
			buf = nb
		}
		n, err := limited.Read(buf[len(buf):cap(buf)])
		buf = buf[:len(buf)+n]
		if err != nil {
			if err == io.EOF {
				return buf, nil
			}
			return nil, err
		}
	}
}

// ReadLimitedBytes reads at most maxBytes from r (checking Content-Length first).
//
// The known-length branch (quota-verified single-image downloads) takes a
// single allocation: one buffer sized declared+1 filled in segments, where
// the extra byte only probes for over-length bodies, so the common
// exact-length transfer never allocates twice. When the probe byte is
// reached (Content-Length smaller than the real body), the remainder drains
// through the bounded chunked reader, keeping allocation capped by the
// request budget instead of the declared length.
func ReadLimitedBytes(r io.Reader, contentLength int64, maxBytes int64) ([]byte, error) {
	if contentLength > maxBytes && contentLength > 0 {
		return nil, &UpstreamImageDownloadError{
			Message: fmt.Sprintf("Image too large: %d bytes (max %d)", contentLength, maxBytes),
		}
	}
	var buf []byte
	if contentLength > 0 {
		// +1 probe byte: filled only when the body outlives the declared
		// length, so exact-length transfers allocate declared+1 once.
		buf = make([]byte, contentLength+1)
		total, rerr := fillSegments(r, buf)
		if rerr != nil {
			return nil, &UpstreamImageDownloadError{Message: fmt.Sprintf("Failed to read image response: %v", rerr), Err: rerr}
		}
		if int64(total) <= contentLength {
			// Exact or short body (truncated transfer): return exactly the
			// bytes received; image validation rejects malformed payloads.
			return buf[:total], nil
		}
		restLimit := maxBytes + 1 - int64(total)
		rest, drainErr := readChunkedBounded(io.LimitReader(r, restLimit))
		if drainErr != nil {
			return nil, &UpstreamImageDownloadError{Message: fmt.Sprintf("Failed to read image response: %v", drainErr), Err: drainErr}
		}
		out := make([]byte, 0, total+len(rest))
		out = append(out, buf[:total]...)
		out = append(out, rest...)
		buf = out
	} else {
		b, err := readChunkedBounded(io.LimitReader(r, maxBytes+1))
		if err != nil {
			return nil, &UpstreamImageDownloadError{Message: fmt.Sprintf("Failed to read image response: %v", err), Err: err}
		}
		buf = b
	}
	if int64(len(buf)) > maxBytes {
		return nil, &UpstreamImageDownloadError{
			Message: fmt.Sprintf("Image too large: %d bytes (max %d)", len(buf), maxBytes),
		}
	}
	return buf, nil
}

// fillSegments fills buf with reader-sized segments and returns the total
// bytes delivered, counting a final (n>0, io.EOF) read and tolerating short
// reads. Callers decide whether a partially filled buf is an error.
func fillSegments(r io.Reader, buf []byte) (int, error) {
	total := 0
	for total < len(buf) {
		n, rerr := r.Read(buf[total:])
		total += n
		if rerr != nil {
			if rerr == io.EOF {
				return total, nil
			}
			return total, rerr
		}
	}
	return total, nil
}

// unknownLengthChunkSize is the fixed block size for bodies without a usable
// declared length. Fixed blocks plus one consolidation copy at EOF keep
// cumulative allocation near 2x the payload, where doubling growth costs ~3x
// on multi-MiB bodies (P1-6 measured 146 MiB for a 48 MiB read).
const unknownLengthChunkSize = ImageDownloadChunkSize

// readChunkedBounded reads r to EOF into fixed-size chunks and consolidates
// once into an exactly-sized buffer. The caller must bound r (typically
// io.LimitReader(r, maxBytes+1)); this helper only stops at EOF.
func readChunkedBounded(r io.Reader) ([]byte, error) {
	var chunks [][]byte
	scratch := make([]byte, unknownLengthChunkSize)
	filled := 0
	total := 0
	for {
		n, rerr := r.Read(scratch[filled:])
		filled += n
		if filled == len(scratch) {
			chunk := make([]byte, filled)
			copy(chunk, scratch)
			chunks = append(chunks, chunk)
			total += filled
			filled = 0
		}
		if rerr != nil {
			if rerr != io.EOF {
				return nil, rerr
			}
			break
		}
	}
	out := make([]byte, 0, total+filled)
	for _, c := range chunks {
		out = append(out, c...)
	}
	out = append(out, scratch[:filled]...)
	return out, nil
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
	buf, err := readAllSized(resp.Body, resp.ContentLength, maxBytes)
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

// readBoundedResponse reads at most maxBytes from resp.Body in a single bounded
// pass and returns the raw payload plus a short prefix for previews and
// content-type sniffing.
//
// P1-6 note: the JSON decode peak stays raw + map[string]any. A typed parse of
// the standard {"data":[...]} shape cannot avoid materializing map entries,
// because provider mappings, ReportedImageFields, and ValidateUpstreamImageData
// consume arbitrary/unknown fields and mutate the item maps (ExtractImageBytes
// deletes keys), while custom async mappings index res[...] freely. Swapping in
// a json.Decoder stream would rework the whole extraction chain for at best a
// partial peak reduction, so the single Unmarshal here is kept as the
// compatible path.
func readBoundedResponse(resp *http.Response, maxBytes int64, label string) (raw []byte, preview string, err error) {
	if resp.ContentLength > maxBytes && resp.ContentLength > 0 {
		return nil, "", &UpstreamAPIError{
			Message: fmt.Sprintf("%s too large: %d bytes (max %d)", label, resp.ContentLength, maxBytes),
		}
	}
	raw, rerr := readAllSized(resp.Body, resp.ContentLength, maxBytes)
	if rerr != nil {
		return nil, "", &UpstreamAPIError{Message: fmt.Sprintf("Failed to read %s: %v", label, rerr), Err: rerr}
	}
	if int64(len(raw)) > maxBytes {
		return nil, "", &UpstreamAPIError{
			Message: fmt.Sprintf("%s too large: %d bytes (max %d)", label, len(raw), maxBytes),
		}
	}
	if len(raw) > 2048 {
		return raw, string(raw[:2048]), nil
	}
	return raw, string(raw), nil
}

var (
	sseDataPrefix = []byte("data:")
	sseDoneMarker = []byte("[DONE]")
	lfLine        = []byte("\n")
	crlfLine      = []byte("\r\n")
)

func appendSSEDataLine(data, line []byte) []byte {
	payload := bytes.TrimSpace(line[len(sseDataPrefix):])
	if len(data) > 0 {
		data = append(data, '\n')
	}
	return append(data, payload...)
}

func decodeSSEFrame(frame []byte, label string) (map[string]any, error) {
	var (
		singleData []byte
		hasSingle  bool
		multiData  []byte
	)
	for len(frame) > 0 {
		line := frame
		if idx := bytes.IndexByte(frame, '\n'); idx >= 0 {
			line, frame = frame[:idx], frame[idx+1:]
		} else {
			frame = nil
		}
		if len(line) > 0 && line[len(line)-1] == '\r' {
			line = line[:len(line)-1]
		}
		if !bytes.HasPrefix(line, sseDataPrefix) {
			continue
		}
		if !hasSingle {
			singleData = bytes.TrimSpace(line[len(sseDataPrefix):])
			hasSingle = true
			continue
		}
		if multiData == nil {
			multiData = make([]byte, 0, len(singleData)+len(line)+1)
			multiData = append(multiData, singleData...)
		}
		multiData = appendSSEDataLine(multiData, line)
	}
	data := singleData
	if multiData != nil {
		data = bytes.TrimSpace(multiData)
	}
	if len(data) == 0 || bytes.Equal(data, sseDoneMarker) {
		return nil, nil
	}
	var obj map[string]any
	if err := json.Unmarshal(data, &obj); err != nil {
		preview := data
		if len(preview) > 200 {
			preview = preview[:200]
		}
		return nil, &UpstreamAPIError{Message: fmt.Sprintf("%s contains malformed SSE JSON: %s", label, preview), Err: err}
	}
	return obj, nil
}

const sseReadBufferSize = 64 * 1024

var sseReaderPool = sync.Pool{
	New: func() any {
		return bufio.NewReaderSize(nil, sseReadBufferSize)
	},
}

func appendSSEFrameChunk(frame, line []byte, maxFrameBytes int) []byte {
	need := len(frame) + len(line)
	if need <= cap(frame) {
		return append(frame, line...)
	}
	nextCap := max(need, cap(frame)*2)
	if cap(frame) == sseReadBufferSize && nextCap < 3*sseReadBufferSize {
		nextCap = 3 * sseReadBufferSize
	}
	if nextCap > maxFrameBytes {
		nextCap = maxFrameBytes
	}
	nb := make([]byte, len(frame), nextCap)
	copy(nb, frame)
	return append(nb, line...)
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
	br := sseReaderPool.Get().(*bufio.Reader)
	br.Reset(r)
	defer func() {
		br.Reset(nil)
		sseReaderPool.Put(br)
	}()
	var total int64
	var frame []byte

	handleFrame := func() error {
		if len(frame) == 0 {
			return nil
		}
		if len(frame) > maxFrameBytes {
			return &UpstreamAPIError{Message: fmt.Sprintf("%s frame exceeded max size (%d bytes)", label, maxFrameBytes)}
		}
		ev, err := decodeSSEFrame(frame, label)
		if err != nil {
			return err
		}
		frame = frame[:0]
		if ev != nil {
			if err := onEvent(ev); err != nil {
				return err
			}
		}
		return nil
	}

	inLongLine := false
	for {
		line, rerr := br.ReadSlice('\n')
		if len(line) > 0 {
			total += int64(len(line))
			if total > maxTotalBytes {
				return &UpstreamAPIError{Message: fmt.Sprintf("%s exceeded max size (%d bytes)", label, maxTotalBytes)}
			}
			if !inLongLine && (bytes.Equal(line, lfLine) || bytes.Equal(line, crlfLine)) {
				if err := handleFrame(); err != nil {
					return err
				}
			} else {
				if maxFrameBytes <= 0 || len(line) > maxFrameBytes-len(frame) {
					return &UpstreamAPIError{Message: fmt.Sprintf("%s frame exceeded max size (%d bytes)", label, maxFrameBytes)}
				}
				frame = appendSSEFrameChunk(frame, line, maxFrameBytes)
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr == bufio.ErrBufferFull {
			inLongLine = true
			continue
		}
		inLongLine = false
		if rerr != nil {
			return &UpstreamAPIError{Message: fmt.Sprintf("%s read error: %v", label, rerr), Err: rerr}
		}
	}
	if len(bytes.TrimSpace(frame)) > 0 {
		if err := handleFrame(); err != nil {
			return err
		}
	}
	return nil
}

// ParseUpstreamJSONResponseBounded reads up to maxBytes from resp and decodes JSON or raises UpstreamAPIError.
func ParseUpstreamJSONResponseBounded(resp *http.Response, maxBytes int64, apiPath string, progress ProgressFunc, secrets ...string) (map[string]any, string, error) {
	raw, preview, err := readBoundedResponse(resp, maxBytes, "Upstream JSON response")
	if err != nil {
		return nil, "", err
	}

	if progress != nil {
		progress("received_api_response", "Received upstream API response")
	}
	ct := resp.Header.Get("Content-Type")
	isJSON := IsJSONContentType(ct) || LooksLikeJSONBody(preview)

	if resp.StatusCode >= 400 {
		errText := raw
		if len(errText) > 65536 {
			errText = errText[:65536]
		}
		return nil, "", RaiseUpstreamError(resp.StatusCode, string(errText), isJSON, apiPath, secrets...)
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
	raw, preview, err := readBoundedResponse(resp, maxBytes, "Upstream chat response")
	if err != nil {
		return nil, "", err
	}

	if progress != nil {
		progress("received_api_response", "Received upstream API response")
	}
	ct := resp.Header.Get("Content-Type")
	isJSON := IsJSONContentType(ct) || LooksLikeJSONBody(preview)
	isSSE := strings.Contains(strings.ToLower(ct), "text/event-stream") || strings.HasPrefix(strings.TrimLeft(preview, " \t\r\n"), "data:")

	if resp.StatusCode >= 400 {
		errText := raw
		if len(errText) > 65536 {
			errText = errText[:65536]
		}
		return nil, "", RaiseUpstreamError(resp.StatusCode, string(errText), isJSON, apiPath, secrets...)
	}
	if progress != nil {
		progress("parsing_json_response", "Parsing upstream response")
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
		events, err := ParseSSEEvents(raw)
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
		target, err := pool.PrepareImageURL(ctx, current)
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
		if !strings.HasSuffix(b64, "=") {
			raw, err = base64.RawStdEncoding.DecodeString(b64)
			if err != nil {
				raw, err = base64.StdEncoding.DecodeString(b64)
			}
		} else {
			raw, err = base64.StdEncoding.DecodeString(b64)
		}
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
	target, err := pool.PrepareUpstreamURL(ctx, upstreamURL, false)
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
