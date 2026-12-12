package upstream

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/generation"
)

func TestBuildPayloadsAndPromptGuard(t *testing.T) {
	req, err := generation.DecodeGenerateRequest([]byte(`{
		"prompt": "a red fox",
		"model": "gpt-image-2.6-flare",
		"output_format": "webp",
		"complexity": "high",
		"background": "chroma_green",
		"safety_identifier": "u1"
	}`))
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	params, err := BuildImageParams(req, true)
	if err != nil {
		t.Fatalf("build params: %v", err)
	}
	if params["output_format"] != "png" {
		t.Fatalf("chroma_green should send output_format=png, got %v", params["output_format"])
	}
	if params["background"] != "opaque" {
		t.Fatalf("chroma_green should send background=opaque, got %v", params["background"])
	}
	if params["complexity"] != "high" {
		t.Fatalf("expected complexity=high, got %v", params["complexity"])
	}
	promptStr, _ := params["prompt"].(string)
	if !strings.HasPrefix(promptStr, PromptGuardPrefix+"\n\n") {
		t.Fatalf("expected PromptGuardPrefix first, got %q", promptStr)
	}
	if !strings.Contains(promptStr, "pure bright green (#00FF00)") {
		t.Fatalf("expected chroma green instruction inside guarded prompt, got %q", promptStr)
	}

	// Responses payload streaming vs non-streaming
	respReq := BuildResponsesRequestData(&config.Config{DefaultResponsesModel: "gpt-resp"}, req, false, true, 3)
	if respReq["stream"] != true {
		t.Fatalf("expected stream=true, got %v", respReq["stream"])
	}
	tools, _ := respReq["tools"].([]map[string]any)
	if len(tools) != 1 || tools[0]["partial_images"] != 3 {
		t.Fatalf("unexpected tools: %+v", tools)
	}

	// Chat completions payload
	chatReq := BuildChatCompletionsRequestData(req, false)
	msgs, _ := chatReq["messages"].([]map[string]any)
	if len(msgs) != 1 || msgs[0]["role"] != "user" {
		t.Fatalf("unexpected chat messages: %+v", msgs)
	}
}

func TestSSEAndChatExtraction(t *testing.T) {
	pngB64 := "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR4nGP4z8DwHwAFAAH/iZk9HQAAAABJRU5ErkJggg=="
	sseRaw := "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"Here ![img](https://cdn.example.com/a.png)\"}}]}\n\n" +
		"data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\" and data:image/png;base64," + pngB64 + "\"}}],\"usage\":{\"total_tokens\":42}}\n\n" +
		"data: [DONE]\n\n"

	events, err := ParseSSEEvents([]byte(sseRaw))
	if err != nil {
		t.Fatalf("parse sse: %v", err)
	}
	if len(events) != 2 {
		t.Fatalf("want 2 events, got %d", len(events))
	}
	usage := ExtractUsageFromSSEEvents(events)
	if usage["total_tokens"] != float64(42) {
		t.Fatalf("want usage total_tokens=42, got %+v", usage)
	}
	imgs := ExtractChatCompletionImageResults(map[string]any{"_sse_events": events})
	if len(imgs) != 2 {
		t.Fatalf("want 2 extracted chat images, got %+v", imgs)
	}

	// Bounded SSE reader limits
	overFrame := "data: {\"x\":\"" + strings.Repeat("a", 200) + "\"}\n\n"
	err = IterBoundedSSEJSONEvents(strings.NewReader(overFrame), 1024, 100, "test", func(map[string]any) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "frame exceeded") {
		t.Fatalf("expected frame exceeded error, got %v", err)
	}
	err = IterBoundedSSEJSONEvents(strings.NewReader(overFrame), 50, 1024, "test", func(map[string]any) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "exceeded max size") {
		t.Fatalf("expected total size exceeded error, got %v", err)
	}

	// Incremental framing: CRLF endings, multi-line data, [DONE], EOF without trailing newline.
	crlfStream := "event: x\r\ndata: {\"a\":\r\ndata: 1}\r\n\r\ndata: [DONE]\r\n\r\ndata: {\"b\":2}"
	var got []map[string]any
	err = IterBoundedSSEJSONEvents(strings.NewReader(crlfStream), 1024*1024, 1024*1024, "test", func(ev map[string]any) error {
		got = append(got, ev)
		return nil
	})
	if err != nil {
		t.Fatalf("crlf stream: %v", err)
	}
	if len(got) != 2 || got[0]["a"] != float64(1) || got[1]["b"] != float64(2) {
		t.Fatalf("crlf stream events mismatch: %+v", got)
	}

	// Line longer than the 64KB read buffer exercises the ErrBufferFull accumulation path.
	longPayload := strings.Repeat("x", 200*1024)
	longFrame := "data: {\"p\":\"" + longPayload + "\"}\n\n"
	err = IterBoundedSSEJSONEvents(strings.NewReader(longFrame), 1024*1024, 1024*1024, "test", func(ev map[string]any) error {
		if p, _ := ev["p"].(string); p != longPayload {
			t.Fatalf("long line payload mismatch: got %d bytes", len(p))
		}
		return nil
	})
	if err != nil {
		t.Fatalf("long line stream: %v", err)
	}

	// ParseSSEEvents multi-line data join and CRLF endings.
	events, err = ParseSSEEvents([]byte("data: {\"c\":\r\ndata: 3}\r\n\r\n"))
	if err != nil || len(events) != 1 || events[0]["c"] != float64(3) {
		t.Fatalf("multiline data mismatch: events=%+v err=%v", events, err)
	}

	_ = base64.StdEncoding
	_ = json.Marshal
}

func TestImageDiagnosticsAndRenderHelpers(t *testing.T) {
	req, err := generation.DecodeGenerateRequest([]byte(`{"prompt":"sunset","size":"1024x1024","quality":"high"}`))
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	actual := [2]int{1024, 1536}
	codes := ImageDiagnostics(req, "/v1/images/generations", true, "prefix sunset", "completely rewritten", "1024x1536", "low", &actual)
	joined := strings.Join(codes, ",")
	for _, want := range []string{"prompt_rewritten_despite_guard", "size_ignored", "quality_ignored"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("expected diagnostic %q in %v", want, codes)
		}
	}

	path, err := RenderSubmitPath("/models/{{model}}/generate", "flux-dev/v1")
	if err != nil || path != "/models/flux-dev/v1/generate" {
		t.Fatalf("RenderSubmitPath got (%q, %v)", path, err)
	}
	if _, err := RenderSubmitPath("/models/{{model}}/generate", "../evil"); err == nil {
		t.Fatal("expected unsafe model path error")
	}
	tplURL, err := RenderURLTemplate("/tasks/{{task_id}}/status", "task/123")
	if err != nil || tplURL != "/tasks/task%2F123/status" {
		t.Fatalf("RenderURLTemplate got (%q, %v)", tplURL, err)
	}
}

func TestExtractImageBytesDataURL(t *testing.T) {
	const pngB64 = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR4nGP4z8DwHwAFAAH/iZk9HQAAAABJRU5ErkJggg=="
	pngBytes, err := base64.StdEncoding.DecodeString(pngB64)
	if err != nil {
		t.Fatalf("decode fixture: %v", err)
	}
	svgBytes := []byte(`<svg xmlns="http://www.w3.org/2000/svg" width="8" height="8"><rect width="8" height="8" fill="red"/></svg>`)
	svgB64 := base64.StdEncoding.EncodeToString(svgBytes)

	// 1. Standard data:image/png;base64,... in url field
	item := map[string]any{"url": "data:image/png;base64," + pngB64}
	got, err := ExtractImageBytes(context.Background(), nil, nil, item, "preview", 1024*1024)
	if err != nil || !bytes.Equal(got, pngBytes) {
		t.Fatalf("png data url failed: err=%v len=%d", err, len(got))
	}
	if _, exists := item["url"]; exists {
		t.Fatal("expected url key to be deleted after decoding data URL")
	}

	// 2. Case-insensitive header, charset parameter, and wrapped whitespace
	wrapped := "  DATA:IMAGE/PNG;charset=utf-8;base64," + pngB64[:20] + "\r\n " + pngB64[20:] + "  "
	item = map[string]any{"url": wrapped}
	got, err = ExtractImageBytes(context.Background(), nil, nil, item, "preview", 1024*1024)
	if err != nil || !bytes.Equal(got, pngBytes) {
		t.Fatalf("wrapped data url failed: err=%v len=%d", err, len(got))
	}
	if _, exists := item["url"]; exists {
		t.Fatal("expected url key to be deleted for wrapped data URL")
	}

	// 3. SVG data URL
	item = map[string]any{"url": "data:image/svg+xml;base64," + svgB64}
	got, err = ExtractImageBytes(context.Background(), nil, nil, item, "preview", 1024*1024)
	if err != nil || !bytes.Equal(got, svgBytes) {
		t.Fatalf("svg data url failed: err=%v len=%d", err, len(got))
	}

	// 4. b64_json field accidentally carrying data:image/...;base64, prefix
	item = map[string]any{"b64_json": "data:image/png;base64," + pngB64}
	got, err = ExtractImageBytes(context.Background(), nil, nil, item, "preview", 1024*1024)
	if err != nil || !bytes.Equal(got, pngBytes) {
		t.Fatalf("b64_json with data url prefix failed: err=%v len=%d", err, len(got))
	}
	if _, exists := item["b64_json"]; exists {
		t.Fatal("expected b64_json key to be deleted after decoding")
	}

	// 5. Rejections
	rejectCases := []struct {
		name     string
		url      string
		maxBytes int64
		wantSub  string
	}{
		{"non_image_media_type", "data:text/html;base64,PGh0bWw+PC9odG1sPg==", 1024, "only image/*"},
		{"missing_base64_param", "data:image/png,raw", 1024, "only base64-encoded"},
		{"missing_comma", "data:image/png;base64", 1024, "missing comma separator"},
		{"empty_payload", "data:image/png;base64,", 1024, "empty base64 payload"},
		{"invalid_base64", "data:image/png;base64,!!!invalid!!!", 1024, "Invalid base64 image data"},
		{"oversized_payload", "data:image/png;base64," + strings.Repeat("A", 100), 16, "Image too large"},
	}
	for _, tc := range rejectCases {
		t.Run(tc.name, func(t *testing.T) {
			in := map[string]any{"url": tc.url}
			_, err := ExtractImageBytes(context.Background(), nil, nil, in, "preview", tc.maxBytes)
			if err == nil || !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("want error containing %q, got %v", tc.wantSub, err)
			}
			if tc.name == "oversized_payload" && strings.Contains(err.Error(), "AAAAAAAA") {
				t.Fatalf("error message leaked raw base64 payload: %s", err.Error())
			}
		})
	}

	// 6. GetImageTransferStage & hasInlineImageData
	if stage, _ := GetImageTransferStage(map[string]any{"url": "data:image/png;base64," + pngB64}); stage != "decoding_b64_json" {
		t.Fatalf("want decoding_b64_json stage for data URL, got %q", stage)
	}
	if stage, _ := GetImageTransferStage(map[string]any{"url": "https://cdn.example.com/a.png"}); stage != "downloading_image_url" {
		t.Fatalf("want downloading_image_url stage for https URL, got %q", stage)
	}
	if !hasInlineImageData(map[string]any{"b64_json": pngB64}) {
		t.Fatal("expected hasInlineImageData=true for b64_json")
	}
	if !hasInlineImageData(map[string]any{"url": "data:image/png;base64," + pngB64}) {
		t.Fatal("expected hasInlineImageData=true for data URL")
	}
	if hasInlineImageData(map[string]any{"url": "https://cdn.example.com/a.png"}) {
		t.Fatal("expected hasInlineImageData=false for https URL")
	}
}

type twoStepReader struct {
	payload []byte
	pos     int
}

func (r *twoStepReader) Read(p []byte) (int, error) {
	if r.pos >= len(r.payload) {
		return 0, io.EOF
	}
	n := copy(p, r.payload[r.pos:])
	r.pos += n
	return n, nil
}

func TestReadAllSizedNoDoublingOnEOFRead(t *testing.T) {
	const size = 64 * 1024
	data := bytes.Repeat([]byte("a"), size)
	got, err := readAllSized(&twoStepReader{payload: data}, int64(size), int64(size*4))
	if err != nil {
		t.Fatalf("readAllSized: %v", err)
	}
	if len(got) != size {
		t.Fatalf("len=%d want %d", len(got), size)
	}
	if cap(got) >= size*2 {
		t.Fatalf("readAllSized doubled capacity to %d for contentLength=%d", cap(got), size)
	}
}

func TestIterBoundedSSEJSONEvents64KiBBoundaryLines(t *testing.T) {
	// Test exact 65536-byte line (followed by \n) and 65535-byte line (followed by \r\n)
	// inside multi-line SSE frames so ReadSlice's ErrBufferFull boundary does not split frames.
	for _, tc := range []struct {
		name    string
		lineLen int
		eol     string
	}{
		{"exact_64k_lf", 65536, "\n"},
		{"64k_minus_1_crlf", 65535, "\r\n"},
		{"exact_64k_crlf", 65536, "\r\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prefix := `data: {"type":"partial","b64":"`
			suffix := `"}`
			padLen := tc.lineLen - len(prefix) - len(suffix)
			line1 := prefix + strings.Repeat("x", padLen) + suffix
			if len(line1) != tc.lineLen {
				t.Fatalf("line1 len=%d want %d", len(line1), tc.lineLen)
			}
			// Split JSON across two data lines so any premature frame flush fails json.Unmarshal.
			part1 := `data: {"type":"multi",`
			part2 := `data: "pad":"` + strings.Repeat("y", tc.lineLen-len(`data: "pad":"`)-2) + `",`
			part3 := `data: "ok":true}`
			stream := line1 + tc.eol + tc.eol +
				part1 + tc.eol + part2 + tc.eol + part3 + tc.eol + tc.eol

			var events []map[string]any
			err := IterBoundedSSEJSONEvents(strings.NewReader(stream), 1024*1024, 512*1024, "test", func(ev map[string]any) error {
				events = append(events, ev)
				return nil
			})
			if err != nil {
				t.Fatalf("IterBoundedSSEJSONEvents: %v", err)
			}
			if len(events) != 2 {
				t.Fatalf("expected 2 events, got %d", len(events))
			}
			if events[0]["type"] != "partial" || events[1]["type"] != "multi" || events[1]["ok"] != true {
				t.Fatalf("unexpected decoded events: %+v", events)
			}
		})
	}
}

type chunkedErrReader struct {
	payload []byte
	pos     int
	chunk   int
	err     error
}

func (r *chunkedErrReader) Read(p []byte) (int, error) {
	if r.pos >= len(r.payload) {
		if r.err != nil {
			return 0, r.err
		}
		return 0, io.EOF
	}
	limit := min(len(p), r.chunk)
	n := copy(p[:limit], r.payload[r.pos:])
	r.pos += n
	if r.pos >= len(r.payload) && r.err != nil {
		return n, r.err
	}
	return n, nil
}

func TestReadLimitedBytesUnknownLengthAndUntrustedHeaders(t *testing.T) {
	for _, size := range []int{128, 2048, 64 * 1024} {
		payload := bytes.Repeat([]byte("z"), size)
		got, err := ReadLimitedBytes(bytes.NewReader(payload), -1, 128*1024)
		if err != nil || !bytes.Equal(got, payload) {
			t.Fatalf("unknown length size=%d failed: err=%v len=%d", size, err, len(got))
		}
	}

	// Power-of-two unknown length via twoStepReader should not double on trailing EOF read.
	const pow2Size = 64 * 1024
	pow2Data := bytes.Repeat([]byte("k"), pow2Size)
	gotPow2, err := readAllSized(&twoStepReader{payload: pow2Data}, -1, pow2Size*4)
	if err != nil || len(gotPow2) != pow2Size || cap(gotPow2) >= pow2Size*2 {
		t.Fatalf("unknown length power-of-two len=%d cap=%d err=%v", len(gotPow2), cap(gotPow2), err)
	}

	// Exact maxBytes succeeds; maxBytes+1 fails.
	const maxBytes = 4096
	exact := bytes.Repeat([]byte("a"), maxBytes)
	gotExact, err := ReadLimitedBytes(bytes.NewReader(exact), -1, maxBytes)
	if err != nil || !bytes.Equal(gotExact, exact) {
		t.Fatalf("exact maxBytes failed: err=%v len=%d", err, len(gotExact))
	}
	over := bytes.Repeat([]byte("a"), maxBytes+1)
	if _, err := ReadLimitedBytes(bytes.NewReader(over), -1, maxBytes); err == nil || !strings.Contains(err.Error(), "too large") {
		t.Fatalf("expected too large for maxBytes+1 unknown length, got %v", err)
	}

	// Untrusted smaller Content-Length with larger actual body.
	if got, err := ReadLimitedBytes(bytes.NewReader(exact), 10, maxBytes); err != nil || !bytes.Equal(got, exact) {
		t.Fatalf("untrusted small Content-Length within maxBytes failed: err=%v len=%d", err, len(got))
	}
	if _, err := ReadLimitedBytes(bytes.NewReader(over), 10, maxBytes); err == nil || !strings.Contains(err.Error(), "too large") {
		t.Fatalf("untrusted small Content-Length exceeding maxBytes should fail, got %v", err)
	}

	// Reader error propagation.
	sentinel := errors.New("boom-read")
	if _, err := ReadLimitedBytes(&chunkedErrReader{payload: []byte("abc"), chunk: 2, err: sentinel}, -1, maxBytes); !errors.Is(err, sentinel) {
		t.Fatalf("expected wrapped sentinel read error, got %v", err)
	}
}

func TestIterBoundedSSEJSONEventsEdgeCases(t *testing.T) {
	// 1. Frame size exact maxFrameBytes succeeds; maxFrameBytes+1 fails cleanly.
	exactFrame := `data: {"k":"` + strings.Repeat("a", 64) + `"}` + "\n\n"
	exactFrameLen := len(exactFrame) - 1 // includes the line's trailing '\n'
	var exactCount int
	if err := IterBoundedSSEJSONEvents(strings.NewReader(exactFrame), 4096, exactFrameLen, "test", func(ev map[string]any) error {
		exactCount++
		if len(ev["k"].(string)) != 64 {
			t.Fatalf("unexpected payload len")
		}
		return nil
	}); err != nil || exactCount != 1 {
		t.Fatalf("exact maxFrameBytes failed: count=%d err=%v", exactCount, err)
	}

	overSingle := `data: {"k":"` + strings.Repeat("a", 65) + `"}` + "\n\n"
	if err := IterBoundedSSEJSONEvents(strings.NewReader(overSingle), 4096, exactFrameLen, "test", func(map[string]any) error {
		return nil
	}); err == nil || !strings.Contains(err.Error(), "frame exceeded max size") {
		t.Fatalf("expected frame exceeded on maxFrameBytes+1, got %v", err)
	}

	// Multi-chunk (>64 KiB) frame exceeding maxFrameBytes by 1 byte.
	const limit64KPlus = 70 * 1024
	overMulti := `data: {"k":"` + strings.Repeat("b", limit64KPlus+1-len(`data: {"k":""}`)-1) + `"}` + "\n\n"
	if err := IterBoundedSSEJSONEvents(strings.NewReader(overMulti), 256*1024, limit64KPlus, "test", func(map[string]any) error {
		return nil
	}); err == nil || !strings.Contains(err.Error(), "frame exceeded max size") {
		t.Fatalf("expected frame exceeded on >64KiB maxFrameBytes+1, got %v", err)
	}

	// 2. Callback early stop does not leak leftover pooled reader state to subsequent calls.
	stopErr := errors.New("stop-now")
	multiFrame := "data: {\"n\":1}\n\ndata: {\"n\":2}\n\ndata: {\"n\":3}\n\n"
	seen := 0
	err := IterBoundedSSEJSONEvents(strings.NewReader(multiFrame), 4096, 1024, "test", func(ev map[string]any) error {
		seen++
		return stopErr
	})
	if !errors.Is(err, stopErr) || seen != 1 {
		t.Fatalf("early stop got err=%v seen=%d", err, seen)
	}
	var nextVals []float64
	if err := IterBoundedSSEJSONEvents(strings.NewReader("data: {\"n\":99}"), 4096, 1024, "test", func(ev map[string]any) error {
		nextVals = append(nextVals, ev["n"].(float64))
		return nil
	}); err != nil || len(nextVals) != 1 || nextVals[0] != 99 {
		t.Fatalf("pooled reader polluted next stream: vals=%v err=%v", nextVals, err)
	}

	// 3. Consecutive >64 KiB frames in the same stream must reuse slice cleanly without cross-frame corruption.
	var sb strings.Builder
	wants := []string{strings.Repeat("x", 100*1024), strings.Repeat("y", 150*1024), strings.Repeat("z", 80*1024)}
	for i, w := range wants {
		sb.WriteString("data: {\"i\":")
		_ = sb.WriteByte(byte('0' + i))
		sb.WriteString(",\"v\":\"")
		sb.WriteString(w)
		sb.WriteString("\"}\r\n\r\n")
	}
	var gotFrames []string
	if err := IterBoundedSSEJSONEvents(strings.NewReader(sb.String()), 2*1024*1024, 512*1024, "test", func(ev map[string]any) error {
		gotFrames = append(gotFrames, ev["v"].(string))
		return nil
	}); err != nil {
		t.Fatalf("consecutive large frames failed: %v", err)
	}
	if len(gotFrames) != len(wants) {
		t.Fatalf("got %d large frames, want %d", len(gotFrames), len(wants))
	}
	for i := range wants {
		if gotFrames[i] != wants[i] {
			t.Fatalf("large frame %d length/content mismatch: got=%d want=%d", i, len(gotFrames[i]), len(wants[i]))
		}
	}
}
