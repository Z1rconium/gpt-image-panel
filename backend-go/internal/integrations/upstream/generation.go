package upstream

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/apipaths"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/imaging"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/httpx"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/generation"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/provider"
	"golang.org/x/sync/errgroup"
)

func isCanonicalStdBase64(s string) bool {
	if len(s) == 0 || len(s)%4 != 0 {
		return false
	}
	sawPad := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		isData := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '+' || c == '/'
		if isData {
			if sawPad {
				return false
			}
			continue
		}
		if c == '=' && i >= len(s)-2 {
			sawPad = true
			continue
		}
		return false
	}
	return true
}

// Service orchestrates OpenAI-compatible and declarative async_json upstream calls.
//
// It holds the config store (not a snapshot) so hot-reloaded settings such as
// MAX_FILE_SIZE_MB apply to new calls without rebuilding the service.
type Service struct {
	cfgStore *config.Store
	pool     *httpx.ClientPool
	budget   *httpx.MemoryBudget
}

// NewService constructs an upstream Service from a config store, HTTP client
// pool, and memory budget.
func NewService(cfgStore *config.Store, pool *httpx.ClientPool, budget *httpx.MemoryBudget) *Service {
	if pool == nil {
		pool = httpx.NewClientPool(nil, httpx.WithConfigStore(cfgStore))
	}
	if budget == nil {
		var cfg *config.Config
		if cfgStore != nil {
			cfg = cfgStore.Load()
		}
		budget = httpx.NewMemoryBudget(defaultMemoryBudgetBytes(cfg))
	}
	return &Service{cfgStore: cfgStore, pool: pool, budget: budget}
}

// loadCfg returns the current config snapshot, or nil when no store is wired.
func (s *Service) loadCfg() *config.Config {
	if s.cfgStore == nil {
		return nil
	}
	return s.cfgStore.Load()
}

// minConcurrentGenerateSlots is the concurrency floor the fallback memory
// budget must accommodate; see defaultMemoryBudgetBytes.
const minConcurrentGenerateSlots = 2

// defaultMemoryBudgetBytes derives the service memory budget: the configured
// UPSTREAM_MEMORY_BUDGET_MB, but never below the weight of
// min(MAX_ACTIVE_GENERATE_JOBS, 2) concurrent base64 tasks. Without the floor
// the default 256MB budget serializes the default 2 concurrent jobs, because
// each b64 task reserves MAX_UPSTREAM_JSON_MB + task-image bytes up front.
func defaultMemoryBudgetBytes(cfg *config.Config) int64 {
	jsonMB := 16
	if cfg != nil && cfg.MaxUpstreamJSONMB > 0 {
		jsonMB = cfg.MaxUpstreamJSONMB
	}
	imgMB := 50
	if cfg != nil && cfg.MaxUpstreamImageBytesPerTaskMB > 0 {
		imgMB = cfg.MaxUpstreamImageBytesPerTaskMB
	}
	slots := minConcurrentGenerateSlots
	if cfg != nil && cfg.MaxActiveGenerateJobs > 0 {
		slots = min(cfg.MaxActiveGenerateJobs, minConcurrentGenerateSlots)
	}
	floor := int64(jsonMB+imgMB) * int64(slots) * 1024 * 1024
	if cfg != nil && cfg.UpstreamMemoryBudgetMB > 0 {
		if explicit := int64(cfg.UpstreamMemoryBudgetMB) * 1024 * 1024; explicit > floor {
			return explicit
		}
	}
	return floor
}

func (s *Service) maxJSONBytes() int64 {
	cfg := s.loadCfg()
	mb := 16
	if cfg != nil && cfg.MaxUpstreamJSONMB > 0 {
		mb = cfg.MaxUpstreamJSONMB
	}
	return int64(mb) * 1024 * 1024
}

func (s *Service) maxFileBytes() int64 {
	cfg := s.loadCfg()
	mb := 50
	if cfg != nil && cfg.MaxFileSizeMB > 0 {
		mb = cfg.MaxFileSizeMB
	}
	return int64(mb) * 1024 * 1024
}

func (s *Service) maxTaskImageBytes() int64 {
	cfg := s.loadCfg()
	mb := 50
	if cfg != nil && cfg.MaxUpstreamImageBytesPerTaskMB > 0 {
		mb = cfg.MaxUpstreamImageBytesPerTaskMB
	}
	return int64(mb) * 1024 * 1024
}

func (s *Service) maxPixels() int64 {
	if cfg := s.loadCfg(); cfg != nil && cfg.MaxImagePixels > 0 {
		return int64(cfg.MaxImagePixels)
	}
	return 36_000_000
}

func (s *Service) userAgent() string {
	if cfg := s.loadCfg(); cfg != nil && cfg.UpstreamUserAgent != "" {
		return cfg.UpstreamUserAgent
	}
	return "gpt-image-panel"
}

// UpstreamTaskMemoryWeight returns the estimated memory budget weight for one task.
func (s *Service) UpstreamTaskMemoryWeight(responseFormat *string) int64 {
	imgBytes := s.maxTaskImageBytes()
	if responseFormat != nil && *responseFormat == "url" {
		return imgBytes + 1024*1024
	}
	return s.maxJSONBytes() + imgBytes
}

// postProcessingBytesPerPixel mirrors the paste-back weight formula: decoded
// working pixels cost about 12 bytes each (plan P1-5).
const postProcessingBytesPerPixel = 12

// AdjustBudgetCapacity resizes the shared download budget (P1-5): in-flight
// borrows keep their weight and new admissions pause until they fit, so a
// lowered UPSTREAM_MEMORY_BUDGET_MB stops admissions instead of being ignored
// until restart.
func (s *Service) AdjustBudgetCapacity(limitBytes int64) {
	s.budget.AdjustCapacity(limitBytes)
}

// ReservePostProcessing acquires the pixel weight of one decoded-raster phase
// (paste-back, chroma removal, or staged EXIF rewriting) against the shared
// upstream memory budget (P1-5). Upstream task reservations are released when
// the API method returns, while later executor/normalization work must acquire
// its own weight before decoding. The caller releases the closure once the
// decoded bytes are no longer referenced.
func (s *Service) ReservePostProcessing(ctx context.Context, pixels int64) (func(), error) {
	if pixels <= 0 {
		return func() {}, nil
	}
	return s.ReserveMemoryBytes(ctx, pixels*postProcessingBytesPerPixel)
}

// ReserveMemoryBytes acquires a byte-denominated reservation from the same
// shared budget used for downloads and decoded post-processing. It covers
// compressed input buffers that are alive during validation/normalization.
func (s *Service) ReserveMemoryBytes(ctx context.Context, bytes int64) (func(), error) {
	if s == nil || s.budget == nil || bytes <= 0 {
		return func() {}, nil
	}
	return s.budget.Reserve(ctx, bytes)
}

// TryReservePostProcessing is the non-blocking form used by staged
// normalization after it already holds a compressed-input reservation.
// Waiting for a second reservation in that state can starve concurrent
// operations until their contexts expire, so capacity pressure fails fast.
func (s *Service) TryReservePostProcessing(pixels int64) (func(), error) {
	if pixels <= 0 {
		return func() {}, nil
	}
	return s.TryReserveMemoryBytes(pixels * postProcessingBytesPerPixel)
}

// TryReserveMemoryBytes acquires shared budget capacity without waiting.
func (s *Service) TryReserveMemoryBytes(bytes int64) (func(), error) {
	if s == nil || s.budget == nil || bytes <= 0 {
		return func() {}, nil
	}
	release, ok := s.budget.TryReserve(bytes)
	if !ok {
		return nil, fmt.Errorf("upstream memory budget is busy")
	}
	return release, nil
}

func (s *Service) prepareUpstreamRequest(ctx context.Context, apiURL, apiKey, apiPath, socks5Proxy string, jsonCT bool) (targetURL string, client *http.Client, headers http.Header, err error) {
	upstreamURL := apipaths.BuildUpstreamURL(apiURL, apiPath)
	target, err := s.pool.PrepareUpstreamURL(ctx, upstreamURL, false)
	if err != nil {
		return "", nil, nil, err
	}
	client, err = s.pool.Get(httpx.TimeoutUpstream, socks5Proxy, true)
	if err != nil {
		return "", nil, nil, err
	}
	hdr := make(http.Header)
	hdr.Set("Authorization", "Bearer "+apiKey)
	hdr.Set("User-Agent", s.userAgent())
	if jsonCT {
		hdr.Set("Content-Type", "application/json")
	}
	return target, client, hdr, nil
}

// ExtractArtifactsFromUpstreamData downloads/decodes and validates raw upstream image payloads.
func (s *Service) ExtractArtifactsFromUpstreamData(
	ctx context.Context,
	data []map[string]any,
	responsePreview string,
	formatExtension string,
	galleryMetadata map[string]any,
	hooks ExecutionHooks,
) ([]RawImageArtifact, error) {
	validated, err := ValidateUpstreamImageData(data)
	if err != nil {
		return nil, err
	}
	maxBytes := s.maxFileBytes()
	maxTaskBytes := s.maxTaskImageBytes()
	maxPixels := s.maxPixels()
	total := len(validated)
	artifacts := make([]RawImageArtifact, total)
	var decodedTaskBytes atomic.Int64

	// pctx is the errgroup-derived context: a failing sibling cancels it, so
	// in-flight transfers stop instead of running to completion (P1-5).
	processOne := func(idx int, imgData map[string]any, pctx context.Context) error {
		stage, msg := GetImageTransferStage(imgData)
		if hooks.Progress != nil {
			hooks.Progress(stage, fmt.Sprintf("%s (%d/%d)", msg, idx+1, total))
		}
		dlStart := time.Now()
		imgBytes, err := ExtractImageBytes(pctx, s.pool, s.loadCfg(), imgData, responsePreview, maxBytes)
		hooks.StageTimer.ObserveSince("download_decode", dlStart)
		if err != nil {
			return err
		}

		if hooks.Progress != nil {
			hooks.Progress("validating_image_bytes", fmt.Sprintf("Validating decoded image (%d/%d)", idx+1, total))
		}
		valStart := time.Now()
		if int64(len(imgBytes)) > maxBytes {
			hooks.StageTimer.ObserveSince("validate", valStart)
			return &UpstreamImageDownloadError{Message: fmt.Sprintf("Image too large: %d bytes (max %d)", len(imgBytes), maxBytes)}
		}
		if cur := decodedTaskBytes.Add(int64(len(imgBytes))); cur > maxTaskBytes {
			hooks.StageTimer.ObserveSince("validate", valStart)
			return &UpstreamImageDownloadError{Message: fmt.Sprintf("Decoded images exceed per-task byte budget: %d bytes (max %d)", cur, maxTaskBytes)}
		}

		// Validate once (P1-6): the previous sequence parsed SVG payloads
		// twice (header validation, then dimension probing) and re-ran the
		// raster header check. DetectImageFormat is a cheap magic-byte probe
		// used only to pick the artifact extension for the single pass.
		magicFmt := imaging.DetectImageFormat(imgBytes)
		ext := DetectedFormatExtensions[magicFmt]
		if ext == "" {
			// Non-raster bytes route through SVG validation; name the
			// artifact .svg so the extension check matches once validation
			// succeeds (garbage still fails with the SVG validation error).
			ext = "svg"
		}
		detectedFormat, w, h, err := imaging.ValidateGeneratedImageBytes(imgBytes, "artifact."+ext, "", int(maxBytes), maxPixels)
		hooks.StageTimer.ObserveSince("validate", valStart)
		if err != nil {
			return &UpstreamImageDownloadError{Message: err.Error(), Err: err}
		}

		entryMeta := make(map[string]any, len(galleryMetadata)+8)
		for k, v := range galleryMetadata {
			entryMeta[k] = v
		}
		for k, v := range ReportedImageFields(imgData) {
			entryMeta[k] = v
		}
		for _, k := range []string{"revised_prompt", "reported_size", "reported_quality"} {
			if sv, ok := imgData[k].(string); ok && sv != "" {
				entryMeta[k] = sv
			}
		}
		revPrompt, _ := entryMeta["revised_prompt"].(string)
		repSize, _ := entryMeta["reported_size"].(string)
		repQual, _ := entryMeta["reported_quality"].(string)
		apiPathStr, _ := entryMeta["api_path"].(string)
		sentPromptStr, _ := entryMeta["sent_prompt"].(string)
		upDurMs, _ := entryMeta["upstream_duration_ms"].(int)

		artifacts[idx] = RawImageArtifact{
			Bytes:              imgBytes,
			DetectedFormat:     detectedFormat,
			FormatExtension:    ext,
			Width:              w,
			Height:             h,
			RevisedPrompt:      revPrompt,
			ReportedSize:       repSize,
			ReportedQuality:    repQual,
			SentPrompt:         sentPromptStr,
			APIPath:            apiPathStr,
			UpstreamDurationMs: upDurMs,
			Metadata:           entryMeta,
		}
		return nil
	}

	// Inline b64 payloads and URL downloads share one bounded worker pool: the
	// task byte budget check below is atomic, per-index artifact slots are
	// disjoint, and progress/stage hooks are concurrency-safe.
	eg, gctx := errgroup.WithContext(ctx)
	eg.SetLimit(DownloadConcurrency)
	for i, item := range validated {
		eg.Go(func() error {
			if gctx.Err() != nil {
				return gctx.Err()
			}
			return processOne(i, item, gctx)
		})
	}
	if err := eg.Wait(); err != nil {
		return nil, err
	}
	return artifacts, nil
}

func (s *Service) ConsumeStreamingImageResponse(
	resp *http.Response,
	apiPath string,
	hooks ExecutionHooks,
	secrets ...string,
) (data []map[string]any, usage map[string]any, err error) {
	status := resp.StatusCode
	ct := resp.Header.Get("Content-Type")
	if status >= 400 {
		errText, rerr := ReadLimitedTextResponse(resp, s.maxJSONBytes(), "Upstream stream error")
		if rerr != nil {
			return nil, nil, rerr
		}
		isJSON := IsJSONContentType(ct) || LooksLikeJSONBody(errText)
		return nil, nil, RaiseUpstreamError(status, errText, isJSON, apiPath, secrets...)
	}

	if !strings.Contains(strings.ToLower(ct), "text/event-stream") {
		if IsJSONContentType(ct) {
			res, _, perr := ParseUpstreamJSONResponseBounded(resp, s.maxJSONBytes(), apiPath, hooks.Progress, secrets...)
			if perr != nil {
				return nil, nil, perr
			}
			if apiPath == apipaths.ResponsesAPIPath {
				data = ExtractResponseImageResults(res)
			} else {
				data, perr = ValidateUpstreamImageData(res["data"])
				if perr != nil {
					return nil, nil, perr
				}
			}
			if len(data) == 0 {
				return nil, nil, &UpstreamAPIError{Message: "No image data in upstream JSON response"}
			}
			rawUsage, _ := res["usage"].(map[string]any)
			return data, rawUsage, nil
		}
		return nil, nil, &UpstreamAPIError{
			Message: "Upstream did not return a streaming response for stream=true. Disable streaming preview for this request and try again.",
		}
	}

	if hooks.Progress != nil {
		hooks.Progress("received_api_response", "Receiving streamed upstream response")
	}

	var finalData []map[string]any
	var rawUsage map[string]any
	nextPartial := 0
	completed := false
	completedCalls := make(map[int]bool)
	completedOutputs := make(map[int]map[string]any)

	maxTotalMB := 32
	maxFrameMB := 16
	if cfg := s.loadCfg(); cfg != nil {
		if cfg.StreamingMaxTotalMB > 0 {
			maxTotalMB = cfg.StreamingMaxTotalMB
		}
		if cfg.StreamingMaxFrameMB > 0 {
			maxFrameMB = cfg.StreamingMaxFrameMB
		}
	}
	maxTotalBytes := int64(maxTotalMB) * 1024 * 1024
	maxFrameBytes := maxFrameMB * 1024 * 1024

	err = IterBoundedSSEJSONEvents(resp.Body, maxTotalBytes, maxFrameBytes, "Upstream image stream", func(ev map[string]any) error {
		evType, _ := ev["type"].(string)
		switch {
		case strings.HasSuffix(evType, ".partial_image"):
			if completed {
				return nil
			}
			callIdx := intFromAny(ev["output_index"], 0)
			if callIdx < 0 {
				callIdx = 0
			}
			if completedCalls[callIdx] || callIdx >= 10 {
				return nil
			}
			b64, _ := ev["b64_json"].(string)
			if b64 == "" {
				b64, _ = ev["partial_image_b64"].(string)
			}
			if b64 == "" {
				return nil
			}
			pIdx := intFromAny(ev["partial_image_index"], nextPartial)
			nextPartial = pIdx + 1
			if hooks.PreviewB64 != nil || hooks.Preview != nil {
				outFmt, _ := ev["output_format"].(string)
				if outFmt == "" {
					outFmt = "png"
				}
				mimeType := "image/" + strings.ToLower(outFmt)
				if hooks.PreviewB64 != nil && isCanonicalStdBase64(b64) {
					if hooks.Progress != nil {
						hooks.Progress("streaming_preview", fmt.Sprintf("Received partial preview %d", pIdx+1))
					}
					hooks.PreviewB64(pIdx, mimeType, b64, callIdx)
					return nil
				}
				if hooks.Preview != nil {
					imgBytes, derr := decodeBase64Image(b64, 64<<20)
					if derr != nil {
						return nil
					}
					if hooks.Progress != nil {
						hooks.Progress("streaming_preview", fmt.Sprintf("Received partial preview %d", pIdx+1))
					}
					hooks.Preview(pIdx, mimeType, imgBytes, callIdx)
				} else if hooks.PreviewB64 != nil {
					imgBytes, derr := decodeBase64Image(b64, 64<<20)
					if derr != nil {
						return nil
					}
					if hooks.Progress != nil {
						hooks.Progress("streaming_preview", fmt.Sprintf("Received partial preview %d", pIdx+1))
					}
					hooks.PreviewB64(pIdx, mimeType, base64.StdEncoding.EncodeToString(imgBytes), callIdx)
				}
			}

		case evType == "response.output_item.done":
			if item, ok := ev["item"].(map[string]any); ok && item["type"] == "image_generation_call" {
				outIdx := intFromAny(ev["output_index"], 0)
				completedCalls[outIdx] = true
				imgs := ExtractResponseImageResults(map[string]any{"output": []any{item}})
				if len(imgs) > 0 && outIdx >= 0 && outIdx < 10 {
					completedOutputs[outIdx] = imgs[0]
				}
			}

		case evType == "response.completed" || evType == "response.incomplete":
			completed = true
			respPayload, ok := ev["response"].(map[string]any)
			if !ok {
				return nil
			}
			responsesData := ExtractResponseImageResults(respPayload)
			if len(responsesData) > 0 {
				finalData = responsesData
			}
			if u, ok := respPayload["usage"].(map[string]any); ok && len(u) > 0 {
				rawUsage = u
			}
			if evType == "response.incomplete" && len(responsesData) == 0 {
				reason := "the upstream ended the response before completion"
				if details, ok := respPayload["incomplete_details"].(map[string]any); ok {
					if r, ok := details["reason"].(string); ok && r != "" {
						reason = r
					}
				}
				return &UpstreamAPIError{Message: fmt.Sprintf("Streaming response ended incomplete: %s", reason)}
			}

		case strings.HasSuffix(evType, ".completed"):
			if b64, ok := ev["b64_json"].(string); ok && b64 != "" {
				completed = true
				item := map[string]any{"b64_json": b64}
				for k, v := range ReportedImageFields(ev) {
					item[k] = v
				}
				finalData = []map[string]any{item}
			}
			if u, ok := ev["usage"].(map[string]any); ok {
				rawUsage = u
			}

		case strings.HasSuffix(evType, ".failed") || evType == "error":
			msg := ""
			if s, ok := ev["error"].(string); ok && s != "" {
				msg = s
			} else if m, ok := ev["error"].(map[string]any); ok {
				msg, _ = m["message"].(string)
			}
			if msg == "" {
				msg, _ = ev["message"].(string)
			}
			if msg == "" {
				if r, ok := ev["response"].(map[string]any); ok {
					if re, ok := r["error"].(map[string]any); ok {
						if ms, ok := re["message"].(string); ok && ms != "" {
							msg = ms
						} else if cs, ok := re["code"].(string); ok {
							msg = cs
						}
					}
				}
			}
			if msg == "" {
				msg = "Upstream reported a streaming failure"
			}
			return &UpstreamAPIError{Message: msg}
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	if len(finalData) == 0 && len(completedOutputs) > 0 {
		for idx := 0; idx < 10; idx++ {
			if item, ok := completedOutputs[idx]; ok {
				finalData = append(finalData, item)
			}
		}
	}
	if len(finalData) == 0 {
		return nil, nil, &UpstreamAPIError{Message: "Streaming upstream response ended without a completed image event"}
	}
	return finalData, rawUsage, nil
}

// CallImageGenerationAPI dispatches one generation request across OpenAI-compatible or custom async_json providers.
func (s *Service) CallImageGenerationAPI(
	ctx context.Context,
	apiURL, apiKey, apiPath string,
	payload *generation.GenerateRequest,
	apiPresetName *string,
	socks5Proxy string,
	stream bool,
	partialImages int,
	promptGuard bool,
	providerConfigRaw any,
	hooks ExecutionHooks,
) ([]RawImageArtifact, error) {
	if providerConfigRaw != nil {
		if stream {
			return nil, &UpstreamAPIError{Message: "Streaming preview is not available for async providers"}
		}
		return s.callAsyncProviderGenerationAPI(ctx, apiURL, apiKey, apiPath, payload, apiPresetName, socks5Proxy, promptGuard, providerConfigRaw, hooks)
	}

	normPath := apipaths.NormalizeAPIPath(apiPath, s.loadCfg())
	if err := payload.NormalizeModelOptions(normPath); err != nil {
		return nil, &UpstreamAPIError{Message: err.Error(), Err: err}
	}
	if strings.HasPrefix(payload.Background, "chroma_") && normPath != apipaths.DefaultAPIPath {
		return nil, &UpstreamAPIError{Message: "Local chroma removal requires /v1/images/generations"}
	}
	useStreaming := stream && (normPath == apipaths.DefaultAPIPath || normPath == apipaths.ResponsesAPIPath)
	targetURL, client, headers, err := s.prepareUpstreamRequest(ctx, apiURL, apiKey, normPath, socks5Proxy, true)
	if err != nil {
		return nil, err
	}

	var reqBody map[string]any
	switch normPath {
	case apipaths.ResponsesAPIPath:
		if hooks.Progress != nil {
			hooks.Progress("building_responses_payload", "Building Responses API payload")
		}
		reqBody = BuildResponsesRequestData(s.loadCfg(), payload, promptGuard, useStreaming, partialImages)
	case apipaths.ChatCompletionsAPIPath:
		if hooks.Progress != nil {
			hooks.Progress("building_chat_completions_payload", "Building Chat Completions API payload")
		}
		reqBody = BuildChatCompletionsRequestData(payload, promptGuard)
	default:
		if hooks.Progress != nil {
			hooks.Progress("building_generation_payload", "Building image generation payload")
		}
		reqBody, err = BuildImageParams(payload, promptGuard)
		if err != nil {
			return nil, &UpstreamAPIError{Message: err.Error(), Err: err}
		}
		if useStreaming {
			if partialImages < 1 {
				partialImages = 2
			}
			if partialImages > 3 {
				partialImages = 3
			}
			reqBody["stream"] = true
			reqBody["partial_images"] = partialImages
		}
	}

	jsonBytes, err := json.Marshal(reqBody)
	if err != nil {
		return nil, &UpstreamAPIError{Message: err.Error(), Err: err}
	}
	formatInfo := GetOutputFormatInfo(payload.OutputFormat)
	galleryMeta := BuildGalleryMetadata(payload, normPath, apiPresetName, nil)
	galleryMeta["sent_prompt"] = SentGenerationPrompt(payload, promptGuard)

	if hooks.Progress != nil {
		hooks.Progress("waiting_for_api", "Waiting for upstream API response")
	}
	var respFmt *string
	if normPath != apipaths.ResponsesAPIPath && normPath != apipaths.ChatCompletionsAPIPath {
		respFmt = payload.ResponseFormat
	}
	release, err := s.budget.Reserve(ctx, s.UpstreamTaskMemoryWeight(respFmt))
	if err != nil {
		return nil, &UpstreamAPIError{Message: err.Error(), Err: err}
	}
	defer release()

	upStart := time.Now()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(jsonBytes))
	if err != nil {
		return nil, &UpstreamAPIError{Message: err.Error(), Err: err}
	}
	req.Header = headers
	resp, err := client.Do(req)
	if err != nil {
		hooks.StageTimer.ObserveSince("upstream_wait", upStart)
		return nil, &UpstreamAPIError{Message: SanitizeUpstreamErrorText(err.Error(), apiKey, socks5Proxy), Err: err}
	}
	defer resp.Body.Close()

	var data []map[string]any
	var responsePreview string
	if useStreaming {
		var rawUsage map[string]any
		data, rawUsage, err = s.ConsumeStreamingImageResponse(resp, normPath, hooks, apiKey, socks5Proxy)
		hooks.StageTimer.ObserveSince("upstream_wait", upStart)
		if err != nil {
			return nil, err
		}
		hooks.UsageSink.Record(rawUsage)
	} else if normPath == apipaths.ChatCompletionsAPIPath {
		res, preview, perr := ParseUpstreamChatCompletionResponse(resp, s.maxJSONBytes(), normPath, hooks.Progress, apiKey, socks5Proxy)
		hooks.StageTimer.ObserveSince("upstream_wait", upStart)
		if perr != nil {
			return nil, perr
		}
		responsePreview = preview
		rawUsage, _ := res["usage"].(map[string]any)
		if rawUsage == nil {
			if evs, ok := res["_sse_events"].([]map[string]any); ok {
				rawUsage = ExtractUsageFromSSEEvents(evs)
			}
		}
		hooks.UsageSink.Record(rawUsage)
		if hooks.Progress != nil {
			hooks.Progress("extracting_chat_completion_image_output", "Extracting Chat Completions image output")
		}
		data = ExtractChatCompletionImageResults(res)
	} else {
		res, preview, perr := ParseUpstreamJSONResponseBounded(resp, s.maxJSONBytes(), normPath, hooks.Progress, apiKey, socks5Proxy)
		hooks.StageTimer.ObserveSince("upstream_wait", upStart)
		if perr != nil {
			return nil, perr
		}
		responsePreview = preview
		if u, ok := res["usage"].(map[string]any); ok {
			hooks.UsageSink.Record(u)
		}
		if normPath == apipaths.ResponsesAPIPath {
			if hooks.Progress != nil {
				hooks.Progress("extracting_response_image_output", "Extracting image_generation_call output")
			}
			data = ExtractResponseImageResults(res)
		} else {
			if hooks.Progress != nil {
				hooks.Progress("extracting_generation_data", "Extracting image data array")
			}
			data, err = ValidateUpstreamImageData(res["data"])
			if err != nil {
				return nil, err
			}
			repFields := ReportedImageFields(res)
			for _, item := range data {
				for k, v := range repFields {
					item[k] = v
				}
			}
		}
	}

	galleryMeta["upstream_duration_ms"] = int(time.Since(upStart).Milliseconds())
	data, err = ValidateUpstreamImageData(data)
	if err != nil {
		return nil, err
	}
	if len(data) == 0 {
		return nil, &UpstreamAPIError{Message: fmt.Sprintf("No image data in upstream response: %s", responsePreview)}
	}
	return s.ExtractArtifactsFromUpstreamData(ctx, data, responsePreview, formatInfo.Extension, galleryMeta, hooks)
}

// CallImageEditAPI runs a multipart edit against OpenAI-compatible /v1/images/edits.
func (s *Service) CallImageEditAPI(
	ctx context.Context,
	apiURL, apiKey string,
	payload *generation.EditRequest,
	imageSources []ImageEditSource,
	apiPresetName *string,
	socks5Proxy string,
	stream bool,
	partialImages int,
	maskSource *ImageEditSource,
	markupSource *ImageEditSource,
	maskCoverage *float64,
	promptGuard bool,
	hooks ExecutionHooks,
) ([]RawImageArtifact, error) {
	if len(imageSources) == 0 {
		return nil, &UpstreamAPIError{Message: "At least one edit source image is required"}
	}
	apiPath := "/v1/images/edits"
	if err := payload.NormalizeModelOptions(apiPath); err != nil {
		return nil, &UpstreamAPIError{Message: err.Error(), Err: err}
	}
	targetURL, client, headers, err := s.prepareUpstreamRequest(ctx, apiURL, apiKey, apiPath, socks5Proxy, false)
	if err != nil {
		return nil, err
	}

	formatInfo := GetOutputFormatInfo(payload.OutputFormat)
	galleryMeta := BuildGalleryMetadata(&payload.GenerateRequest, apiPath, apiPresetName, maskCoverage)
	galleryMeta["markup_applied"] = markupSource != nil
	galleryMeta["sent_prompt"] = SentGenerationPrompt(&payload.GenerateRequest, promptGuard)
	if maskSource != nil && payload.PasteBack != nil && !*payload.PasteBack {
		galleryMeta["paste_back"] = "skipped:disabled"
	}
	if hooks.Progress != nil {
		hooks.Progress("building_edit_form", "Building multipart edit request")
	}

	params, err := BuildImageParams(&payload.GenerateRequest, promptGuard)
	if err != nil {
		return nil, &UpstreamAPIError{Message: err.Error(), Err: err}
	}
	if stream {
		if partialImages < 1 {
			partialImages = 2
		}
		if partialImages > 3 {
			partialImages = 3
		}
		params["stream"] = true
		params["partial_images"] = partialImages
	}

	var files []multipartFileSpec
	imageField := "image"
	if len(imageSources) > 1 {
		imageField = "image[]"
	}
	for _, src := range imageSources {
		fname := src.Filename
		if fname == "" {
			fname = "image.png"
		}
		ct := src.ContentType
		if ct == "" {
			ct = "application/octet-stream"
		}
		files = append(files, multipartFileSpec{field: imageField, path: src.TempPath, filename: fname, contentType: ct})
	}
	if maskSource != nil {
		fname := maskSource.Filename
		if fname == "" {
			fname = "mask.png"
		}
		files = append(files, multipartFileSpec{field: "mask", path: maskSource.TempPath, filename: fname, contentType: "image/png"})
	}
	if markupSource != nil {
		files = append(files, multipartFileSpec{field: "markup", path: markupSource.TempPath, filename: "markup.png", contentType: "image/png"})
	}

	var pasteBackWeight int64
	if maskSource != nil && (payload.PasteBack == nil || *payload.PasteBack) {
		pasteBackWeight = int64(max(0, imageSources[0].Width)) * int64(max(0, imageSources[0].Height)) * 12
	}
	release, err := s.budget.Reserve(ctx, s.UpstreamTaskMemoryWeight(payload.ResponseFormat)+pasteBackWeight)
	if err != nil {
		return nil, &UpstreamAPIError{Message: err.Error(), Err: err}
	}
	defer release()

	if hooks.Progress != nil {
		msg := "Uploading source image and edit parameters"
		if len(imageSources) > 1 {
			msg = "Uploading source images and edit parameters"
		}
		if maskSource != nil {
			if len(imageSources) > 1 {
				msg = "Uploading source images, mask and edit parameters"
			} else {
				msg = "Uploading source image, mask and edit parameters"
			}
		}
		hooks.Progress("uploading_edit_image", msg)
	}

	upStart := time.Now()
	resp, err := doStreamingMultipartPOST(ctx, client, targetURL, headers, params, files)
	if err != nil {
		hooks.StageTimer.ObserveSince("upstream_wait", upStart)
		return nil, &UpstreamAPIError{Message: SanitizeUpstreamErrorText(err.Error(), apiKey, socks5Proxy), Err: err}
	}
	defer resp.Body.Close()

	var data []map[string]any
	var responsePreview string
	if stream {
		var rawUsage map[string]any
		data, rawUsage, err = s.ConsumeStreamingImageResponse(resp, apiPath, hooks, apiKey, socks5Proxy)
		hooks.StageTimer.ObserveSince("upstream_wait", upStart)
		if err != nil {
			return nil, err
		}
		hooks.UsageSink.Record(rawUsage)
	} else {
		res, preview, perr := ParseUpstreamJSONResponseBounded(resp, s.maxJSONBytes(), apiPath, hooks.Progress, apiKey, socks5Proxy)
		hooks.StageTimer.ObserveSince("upstream_wait", upStart)
		if perr != nil {
			return nil, perr
		}
		responsePreview = preview
		if u, ok := res["usage"].(map[string]any); ok {
			hooks.UsageSink.Record(u)
		}
		if hooks.Progress != nil {
			hooks.Progress("extracting_edit_data", "Extracting edited image data array")
		}
		data, err = ValidateUpstreamImageData(res["data"])
		if err != nil {
			return nil, err
		}
		repFields := ReportedImageFields(res)
		for _, item := range data {
			for k, v := range repFields {
				item[k] = v
			}
		}
	}

	galleryMeta["upstream_duration_ms"] = int(time.Since(upStart).Milliseconds())
	data, err = ValidateUpstreamImageData(data)
	if err != nil {
		return nil, err
	}
	if len(data) == 0 {
		return nil, &UpstreamAPIError{Message: fmt.Sprintf("No image data in upstream response: %s", responsePreview)}
	}
	return s.ExtractArtifactsFromUpstreamData(ctx, data, responsePreview, formatInfo.Extension, galleryMeta, hooks)
}

func (s *Service) callAsyncProviderGenerationAPI(
	ctx context.Context,
	apiURL, apiKey, apiPath string,
	payload *generation.GenerateRequest,
	apiPresetName *string,
	socks5Proxy string,
	promptGuard bool,
	providerConfigRaw any,
	hooks ExecutionHooks,
) ([]RawImageArtifact, error) {
	normPath := apipaths.NormalizeAPIPath(apiPath, s.loadCfg())
	if err := payload.NormalizeModelOptions(normPath); err != nil {
		return nil, &UpstreamAPIError{Message: err.Error(), Err: err}
	}
	formatInfo := GetOutputFormatInfo(payload.OutputFormat)
	galleryMeta := BuildGalleryMetadata(payload, normPath, apiPresetName, nil)
	galleryMeta["sent_prompt"] = SentGenerationPrompt(payload, promptGuard)

	release, err := s.budget.Reserve(ctx, s.UpstreamTaskMemoryWeight(nil))
	if err != nil {
		return nil, &UpstreamAPIError{Message: err.Error(), Err: err}
	}
	defer release()

	upStart := time.Now()
	data, responsePreview, err := s.RunAsyncProvider(ctx, apiURL, apiKey, providerConfigRaw, payload, socks5Proxy, promptGuard, nil, hooks)
	hooks.StageTimer.ObserveSince("upstream_wait", upStart)
	if err != nil {
		return nil, err
	}
	galleryMeta["upstream_duration_ms"] = int(time.Since(upStart).Milliseconds())
	return s.ExtractArtifactsFromUpstreamData(ctx, data, responsePreview, formatInfo.Extension, galleryMeta, hooks)
}

// CallImageProviderEditAPI runs one edit task through a declaratively mapped async_json provider.
func (s *Service) CallImageProviderEditAPI(
	ctx context.Context,
	apiURL, apiKey string,
	payload *generation.EditRequest,
	imageSources []ImageEditSource,
	apiPresetName *string,
	socks5Proxy string,
	providerConfigRaw any,
	maskSource *ImageEditSource,
	markupSource *ImageEditSource,
	maskCoverage *float64,
	promptGuard bool,
	hooks ExecutionHooks,
) ([]RawImageArtifact, error) {
	if len(imageSources) == 0 {
		return nil, &UpstreamAPIError{Message: "At least one edit source image is required"}
	}
	apiPath := "/v1/images/edits"
	if err := payload.NormalizeModelOptions(apiPath); err != nil {
		return nil, &UpstreamAPIError{Message: err.Error(), Err: err}
	}
	resolved, err := loadProviderConfigForUpstream(providerConfigRaw)
	if err != nil {
		return nil, err
	}
	if resolved.EditSubmit == nil {
		return nil, &UpstreamAPIError{
			Message: "Provider mapping does not declare image edit support; add an edit_submit section to provider_config",
		}
	}
	// Reserve before buildProviderEditUploads reads and inlines the edit
	// files (P1-5): JSON-body mappings inline every source as Base64, so the
	// reservation adds each known file size plus its encoded length and the
	// paste-back pixel weight before any file is read. The whole reservation
	// releases when the call returns, including on inline failure.
	weight := s.UpstreamTaskMemoryWeight(nil)
	if maskSource != nil && (payload.PasteBack == nil || *payload.PasteBack) {
		weight += int64(max(0, imageSources[0].Width)) * int64(max(0, imageSources[0].Height)) * 12
	}
	if resolved.EditSubmit.BodyFormat == "json" {
		for i := range imageSources {
			if imageSources[i].ByteSize > 0 {
				weight += imageSources[i].ByteSize + int64(base64.StdEncoding.EncodedLen(int(imageSources[i].ByteSize)))
			}
		}
		for _, src := range []*ImageEditSource{maskSource, markupSource} {
			if src != nil && src.ByteSize > 0 {
				weight += src.ByteSize + int64(base64.StdEncoding.EncodedLen(int(src.ByteSize)))
			}
		}
	}
	release, err := s.budget.Reserve(ctx, weight)
	if err != nil {
		return nil, &UpstreamAPIError{Message: err.Error(), Err: err}
	}
	defer release()

	uploads, err := buildProviderEditUploads(resolved.EditSubmit, imageSources, maskSource, markupSource)
	if err != nil {
		return nil, err
	}

	formatInfo := GetOutputFormatInfo(payload.OutputFormat)
	galleryMeta := BuildGalleryMetadata(&payload.GenerateRequest, apiPath, apiPresetName, maskCoverage)
	galleryMeta["markup_applied"] = markupSource != nil
	galleryMeta["sent_prompt"] = SentGenerationPrompt(&payload.GenerateRequest, promptGuard)
	if maskSource != nil && payload.PasteBack != nil && !*payload.PasteBack {
		galleryMeta["paste_back"] = "skipped:disabled"
	}

	upStart := time.Now()
	data, responsePreview, err := s.RunAsyncProvider(ctx, apiURL, apiKey, providerConfigRaw, &payload.GenerateRequest, socks5Proxy, promptGuard, uploads, hooks)
	hooks.StageTimer.ObserveSince("upstream_wait", upStart)
	if err != nil {
		return nil, err
	}
	galleryMeta["upstream_duration_ms"] = int(time.Since(upStart).Milliseconds())
	return s.ExtractArtifactsFromUpstreamData(ctx, data, responsePreview, formatInfo.Extension, galleryMeta, hooks)
}

func buildProviderEditUploads(editSubmit *provider.ResolvedEditSubmit, imageSources []ImageEditSource, maskSource, markupSource *ImageEditSource) (*EditUploads, error) {
	partOf := func(src ImageEditSource) EditUpload {
		fname := src.Filename
		if fname == "" {
			fname = "image.png"
		}
		ct := src.ContentType
		if ct == "" {
			ct = "application/octet-stream"
		}
		return EditUpload{TempPath: src.TempPath, Filename: fname, ContentType: ct, ByteSize: src.ByteSize}
	}
	parts := make([]EditUpload, 0, len(imageSources))
	for _, s := range imageSources {
		parts = append(parts, partOf(s))
	}
	inline := make(map[string]any)
	var maskPart, markupPart *EditUpload
	if editSubmit.BodyFormat == "json" {
		var totalBytes int64
		for _, p := range parts {
			totalBytes += p.ByteSize
		}
		if maskSource != nil {
			totalBytes += maskSource.ByteSize
		}
		if totalBytes > ProviderEditInlineMaxBytes {
			return nil, &UpstreamAPIError{
				Message: fmt.Sprintf("Edit sources exceed the inline data-URL budget for this provider mapping (%d bytes; max %d)", totalBytes, ProviderEditInlineMaxBytes),
			}
		}
		if markupSource != nil {
			totalBytes += markupSource.ByteSize
			if totalBytes > ProviderEditInlineMaxBytes {
				return nil, &UpstreamAPIError{Message: "Markup exceeds provider inline data-URL budget"}
			}
			b, err := os.ReadFile(markupSource.TempPath)
			if err != nil {
				return nil, err
			}
			inline["markup"] = "data:image/png;base64," + base64.StdEncoding.EncodeToString(b)
		}
		encoded := make([]string, 0, len(parts))
		for _, p := range parts {
			b, err := os.ReadFile(p.TempPath)
			if err != nil {
				return nil, err
			}
			encoded = append(encoded, fmt.Sprintf("data:%s;base64,%s", p.ContentType, base64.StdEncoding.EncodeToString(b)))
		}
		inline["reference_images"] = encoded
		if maskSource != nil {
			b, err := os.ReadFile(maskSource.TempPath)
			if err != nil {
				return nil, err
			}
			ct := maskSource.ContentType
			if ct == "" {
				ct = "image/png"
			}
			inline["mask"] = fmt.Sprintf("data:%s;base64,%s", ct, base64.StdEncoding.EncodeToString(b))
		}
	} else {
		if maskSource != nil {
			p := partOf(*maskSource)
			maskPart = &p
		}
		if markupSource != nil {
			p := partOf(*markupSource)
			markupPart = &p
		}
	}
	return &EditUploads{Parts: parts, MaskPart: maskPart, MarkupPart: markupPart, InlineVariables: inline}, nil
}

type multipartFileSpec struct {
	field       string
	path        string
	filename    string
	contentType string
}

func formatFormField(val any) string {
	switch v := val.(type) {
	case string:
		return v
	case bool:
		if v {
			return "true"
		}
		return "false"
	case nil:
		return ""
	case float64, int, int64, json.Number:
		return fmt.Sprint(v)
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return fmt.Sprint(v)
		}
		return string(b)
	}
}

func doStreamingMultipartPOST(ctx context.Context, client *http.Client, targetURL string, baseHeaders http.Header, fields map[string]any, files []multipartFileSpec) (*http.Response, error) {
	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)
	writeErrCh := make(chan error, 1)

	go func() {
		var werr error
		defer func() {
			if cerr := mw.Close(); werr == nil {
				werr = cerr
			}
			_ = pw.CloseWithError(werr)
			writeErrCh <- werr
		}()

		for _, f := range files {
			hdr := make(textproto.MIMEHeader)
			hdr.Set("Content-Disposition", fmt.Sprintf(`form-data; name="%s"; filename="%s"`, escapeQuotes(f.field), escapeQuotes(f.filename)))
			ct := f.contentType
			if ct == "" {
				ct = "application/octet-stream"
			}
			hdr.Set("Content-Type", ct)
			part, err := mw.CreatePart(hdr)
			if err != nil {
				werr = err
				return
			}
			src, err := os.Open(f.path)
			if err != nil {
				werr = err
				return
			}
			_, cerr := io.Copy(part, src)
			_ = src.Close()
			if cerr != nil {
				werr = cerr
				return
			}
		}
		for k, v := range fields {
			if err := mw.WriteField(k, formatFormField(v)); err != nil {
				werr = err
				return
			}
		}
	}()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, pr)
	if err != nil {
		_ = pr.Close()
		<-writeErrCh
		return nil, err
	}
	req.Header = baseHeaders.Clone()
	req.Header.Set("Content-Type", mw.FormDataContentType())

	resp, err := client.Do(req)
	_ = pr.Close()
	werr := <-writeErrCh
	if err != nil {
		return nil, err
	}
	if werr != nil && !errors.Is(werr, io.ErrClosedPipe) {
		_ = resp.Body.Close()
		return nil, werr
	}
	return resp, nil
}

// quoteEscaper backs escapeQuotes: multipart part headers call it twice per
// part, and a fresh Replacer per call rebuilds the same trie each time.
var quoteEscaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`)

func escapeQuotes(s string) string {
	return quoteEscaper.Replace(s)
}

func intFromAny(v any, def int) int {
	switch x := v.(type) {
	case float64:
		return int(x)
	case int:
		return x
	case int64:
		return int(x)
	case json.Number:
		if i, err := x.Int64(); err == nil {
			return int(i)
		}
	}
	return def
}
