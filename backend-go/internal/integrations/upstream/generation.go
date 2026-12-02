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
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/media"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/validators"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/httpx"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/generation"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/provider"
	"golang.org/x/sync/errgroup"
)

// Service orchestrates OpenAI-compatible and declarative async_json upstream calls.
type Service struct {
	cfg    *config.Config
	pool   *httpx.ClientPool
	budget *httpx.MemoryBudget
}

// NewService constructs an upstream Service from config, HTTP client pool, and memory budget.
func NewService(cfg *config.Config, pool *httpx.ClientPool, budget *httpx.MemoryBudget) *Service {
	if pool == nil {
		pool = httpx.NewClientPool(cfg)
	}
	if budget == nil {
		mb := 128
		if cfg != nil && cfg.UpstreamMemoryBudgetMB > 0 {
			mb = cfg.UpstreamMemoryBudgetMB
		}
		budget = httpx.NewMemoryBudget(int64(mb) * 1024 * 1024)
	}
	return &Service{cfg: cfg, pool: pool, budget: budget}
}

func (s *Service) maxJSONBytes() int64 {
	mb := 16
	if s.cfg != nil && s.cfg.MaxUpstreamJSONMB > 0 {
		mb = s.cfg.MaxUpstreamJSONMB
	}
	return int64(mb) * 1024 * 1024
}

func (s *Service) maxFileBytes() int64 {
	mb := 50
	if s.cfg != nil && s.cfg.MaxFileSizeMB > 0 {
		mb = s.cfg.MaxFileSizeMB
	}
	return int64(mb) * 1024 * 1024
}

func (s *Service) maxTaskImageBytes() int64 {
	mb := 50
	if s.cfg != nil && s.cfg.MaxUpstreamImageBytesPerTaskMB > 0 {
		mb = s.cfg.MaxUpstreamImageBytesPerTaskMB
	}
	return int64(mb) * 1024 * 1024
}

func (s *Service) maxPixels() int64 {
	if s.cfg != nil && s.cfg.MaxImagePixels > 0 {
		return int64(s.cfg.MaxImagePixels)
	}
	return 36_000_000
}

func (s *Service) userAgent() string {
	if s.cfg != nil && s.cfg.UpstreamUserAgent != "" {
		return s.cfg.UpstreamUserAgent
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

func (s *Service) prepareUpstreamRequest(ctx context.Context, apiURL, apiKey, apiPath, socks5Proxy string, jsonCT bool) (targetURL string, client *http.Client, headers http.Header, err error) {
	upstreamURL := apipaths.BuildUpstreamURL(apiURL, apiPath)
	CheckSOCKS5LocalResolution(ctx, upstreamURL, socks5Proxy)
	target, err := httpx.PrepareOutgoingURL(upstreamURL, func(u string) error {
		return validators.ValidateUpstreamURL(ctx, u, false, nil)
	})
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

func (s *Service) SaveGalleryEntriesFromUpstreamData(
	ctx context.Context,
	data []map[string]any,
	responsePreview string,
	payload *generation.GenerateRequest,
	formatExtension string,
	galleryMetadata map[string]any,
	saveMessage string,
	hooks ExecutionHooks,
	chromaMode string,
	promptGuard bool,
) ([]*GalleryEntry, error) {
	validated, err := ValidateUpstreamImageData(data)
	if err != nil {
		return nil, err
	}
	maxBytes := s.maxFileBytes()
	maxTaskBytes := s.maxTaskImageBytes()
	maxPixels := s.maxPixels()
	total := len(validated)
	entries := make([]*GalleryEntry, total)
	var decodedTaskBytes atomic.Int64

	processOne := func(idx int, imgData map[string]any) error {
		stage, msg := GetImageTransferStage(imgData)
		if hooks.Progress != nil {
			hooks.Progress(stage, fmt.Sprintf("%s (%d/%d)", msg, idx+1, total))
		}
		dlStart := time.Now()
		imgBytes, err := ExtractImageBytes(ctx, s.pool, s.cfg, imgData, responsePreview, maxBytes)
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

		imageID := media.GenerateImageID()
		if hooks.StableImageID != nil {
			if sid := hooks.StableImageID(idx); sid != "" {
				imageID = sid
			}
		}
		hdrFmt, err := imaging.ValidateGeneratedImageHeaderBytes(imgBytes, "", "", int(maxBytes), maxPixels)
		if err != nil {
			hooks.StageTimer.ObserveSince("validate", valStart)
			return &UpstreamImageDownloadError{Message: err.Error(), Err: err}
		}
		ext := DetectedFormatExtensions[hdrFmt]
		if ext == "" {
			ext = formatExtension
		}
		filename := imageID + "." + ext
		detectedFormat, w, h, err := imaging.ImageDimensionMetadata(imgBytes, filename, int(maxBytes), maxPixels)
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
			if s, ok := imgData[k].(string); ok && s != "" {
				entryMeta[k] = s
			}
		}
		var actualSize *[2]int
		if w > 0 && h > 0 {
			actualSize = &[2]int{w, h}
		}
		revPrompt, _ := entryMeta["revised_prompt"].(string)
		repSize, _ := entryMeta["reported_size"].(string)
		repQual, _ := entryMeta["reported_quality"].(string)
		apiPathStr, _ := entryMeta["api_path"].(string)
		sentPromptStr, _ := entryMeta["sent_prompt"].(string)
		if sentPromptStr == "" {
			sentPromptStr = payload.Prompt
		}
		entryMeta["diagnostics"] = ImageDiagnostics(payload, apiPathStr, promptGuard, sentPromptStr, revPrompt, repSize, repQual, actualSize)

		if chromaMode != "" && hooks.Chroma != nil {
			if hooks.Progress != nil {
				hooks.Progress("chroma_removal", fmt.Sprintf("Removing solid background (%d/%d)", idx+1, total))
			}
			cStart := time.Now()
			outBytes, cStatus, cerr := hooks.Chroma(imgBytes, chromaMode)
			hooks.StageTimer.ObserveSince("chroma_removal", cStart)
			if cerr != nil {
				return &UpstreamImageDownloadError{Message: cerr.Error(), Err: cerr}
			}
			imgBytes = outBytes
			entryMeta["chroma_status"] = cStatus
			if cStatus == "applied" {
				detectedFormat = "png"
				filename = imageID + ".png"
			}
		}

		if hooks.PasteBack != nil {
			if hooks.Progress != nil {
				hooks.Progress("paste_back", fmt.Sprintf("Pasting masked edit (%d/%d)", idx+1, total))
			}
			pStart := time.Now()
			outBytes, _, pMeta, perr := hooks.PasteBack(imgBytes)
			hooks.StageTimer.ObserveSince("paste_back", pStart)
			if perr != nil {
				return &UpstreamImageDownloadError{Message: perr.Error(), Err: perr}
			}
			imgBytes = outBytes
			for k, v := range pMeta {
				entryMeta[k] = v
			}
			if df := imaging.DetectImageFormat(imgBytes); df != "" {
				detectedFormat = df
				if de := DetectedFormatExtensions[df]; de != "" {
					filename = imageID + "." + de
				}
			}
		}

		if int64(len(imgBytes)) > maxBytes {
			return &UpstreamImageDownloadError{Message: fmt.Sprintf("Processed image too large: %d bytes (max %d)", len(imgBytes), maxBytes)}
		}
		if detectedFormat != "" {
			entryMeta["output_format"] = detectedFormat
		}

		if hooks.Progress != nil {
			hooks.Progress("saving_images", fmt.Sprintf("%s (%d/%d)", saveMessage, idx+1, total))
		}
		if hooks.PersistGallery == nil {
			return fmt.Errorf("PersistGallery hook is required")
		}
		entry, err := hooks.PersistGallery(ctx, PersistGalleryParams{
			ImageBytes: imgBytes,
			ImageID:    imageID,
			Prompt:     payload.Prompt,
			Size:       payload.Size,
			Filename:   filename,
			Metadata:   entryMeta,
		})
		if err != nil {
			return err
		}
		entries[idx] = entry
		return nil
	}

	hasB64 := false
	for _, item := range validated {
		if b, ok := item["b64_json"].(string); ok && b != "" {
			hasB64 = true
			break
		}
	}
	if total <= 1 || hasB64 {
		for i, item := range validated {
			if err := processOne(i, item); err != nil {
				return nil, err
			}
		}
		return entries, nil
	}

	eg, gctx := errgroup.WithContext(ctx)
	eg.SetLimit(DownloadConcurrency)
	for i, item := range validated {
		eg.Go(func() error {
			// Check parent cancellation promptly
			if gctx.Err() != nil {
				return gctx.Err()
			}
			return processOne(i, item)
		})
	}
	if err := eg.Wait(); err != nil {
		return nil, err
	}
	return entries, nil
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
	if s.cfg != nil {
		if s.cfg.StreamingMaxTotalMB > 0 {
			maxTotalMB = s.cfg.StreamingMaxTotalMB
		}
		if s.cfg.StreamingMaxFrameMB > 0 {
			maxFrameMB = s.cfg.StreamingMaxFrameMB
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
			if hooks.Preview != nil {
				imgBytes, derr := base64.StdEncoding.DecodeString(b64)
				if derr != nil {
					return nil
				}
				outFmt, _ := ev["output_format"].(string)
				if outFmt == "" {
					outFmt = "png"
				}
				mimeType := "image/" + strings.ToLower(outFmt)
				if hooks.Progress != nil {
					hooks.Progress("streaming_preview", fmt.Sprintf("Received partial preview %d", pIdx+1))
				}
				hooks.Preview(pIdx, mimeType, imgBytes, callIdx)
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
) ([]*GalleryEntry, error) {
	if providerConfigRaw != nil {
		if stream {
			return nil, &UpstreamAPIError{Message: "Streaming preview is not available for async providers"}
		}
		return s.callAsyncProviderGenerationAPI(ctx, apiURL, apiKey, apiPath, payload, apiPresetName, socks5Proxy, promptGuard, providerConfigRaw, hooks)
	}

	normPath := apipaths.NormalizeAPIPath(apiPath, s.cfg)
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
		reqBody = BuildResponsesRequestData(s.cfg, payload, promptGuard, useStreaming, partialImages)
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
	chromaMode := ""
	if strings.HasPrefix(payload.Background, "chroma_") {
		chromaMode = payload.Background
	}
	return s.SaveGalleryEntriesFromUpstreamData(
		ctx, data, responsePreview, payload, formatInfo.Extension, galleryMeta,
		"Saving generated images", hooks, chromaMode, promptGuard,
	)
}

// CallImageGenerationPreviewAPI generates and validates one image without creating gallery or job records.
func (s *Service) CallImageGenerationPreviewAPI(ctx context.Context, apiURL, apiKey string, payload *generation.GenerateRequest, socks5Proxy string) ([]byte, error) {
	apiPath := apipaths.DefaultAPIPath
	if err := payload.NormalizeModelOptions(apiPath); err != nil {
		return nil, &UpstreamAPIError{Message: err.Error(), Err: err}
	}
	targetURL, client, headers, err := s.prepareUpstreamRequest(ctx, apiURL, apiKey, apiPath, socks5Proxy, true)
	if err != nil {
		return nil, err
	}
	bodyMap, err := BuildImageParams(payload, false)
	if err != nil {
		return nil, &UpstreamAPIError{Message: err.Error(), Err: err}
	}
	jsonBytes, err := json.Marshal(bodyMap)
	if err != nil {
		return nil, err
	}
	release, err := s.budget.Reserve(ctx, s.UpstreamTaskMemoryWeight(payload.ResponseFormat))
	if err != nil {
		return nil, &UpstreamAPIError{Message: err.Error(), Err: err}
	}
	defer release()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(jsonBytes))
	if err != nil {
		return nil, err
	}
	req.Header = headers
	resp, err := client.Do(req)
	if err != nil {
		return nil, &UpstreamAPIError{Message: SanitizeUpstreamErrorText(err.Error(), apiKey, socks5Proxy), Err: err}
	}
	defer resp.Body.Close()

	res, preview, err := ParseUpstreamJSONResponseBounded(resp, s.maxJSONBytes(), apiPath, nil, apiKey, socks5Proxy)
	if err != nil {
		return nil, err
	}
	data, err := ValidateUpstreamImageData(res["data"])
	if err != nil {
		return nil, err
	}
	if len(data) == 0 {
		return nil, &UpstreamAPIError{Message: fmt.Sprintf("No image data in upstream response: %s", preview)}
	}
	maxBytes := s.maxFileBytes()
	imgBytes, err := ExtractImageBytes(ctx, s.pool, s.cfg, data[0], preview, maxBytes)
	if err != nil {
		return nil, err
	}
	if int64(len(imgBytes)) > maxBytes {
		return nil, &UpstreamImageDownloadError{Message: fmt.Sprintf("Image too large: %d bytes (max %d)", len(imgBytes), maxBytes)}
	}
	det := imaging.DetectImageFormat(imgBytes)
	if det == "" {
		det = payload.OutputFormat
	}
	ext := DetectedFormatExtensions[det]
	if ext == "" {
		ext = "png"
	}
	if _, _, _, verr := imaging.ValidateGeneratedImageBytes(imgBytes, "assistant-preview."+ext, "", int(maxBytes), s.maxPixels()); verr != nil {
		return nil, &UpstreamImageDownloadError{Message: verr.Error(), Err: verr}
	}
	return imgBytes, nil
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
) ([]*GalleryEntry, error) {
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
	if hooks.PasteBack != nil {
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
	return s.SaveGalleryEntriesFromUpstreamData(
		ctx, data, responsePreview, &payload.GenerateRequest, formatInfo.Extension,
		galleryMeta, "Saving edited images", hooks, "", promptGuard,
	)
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
) ([]*GalleryEntry, error) {
	normPath := apipaths.NormalizeAPIPath(apiPath, s.cfg)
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
	chromaMode := ""
	if strings.HasPrefix(payload.Background, "chroma_") {
		chromaMode = payload.Background
	}
	return s.SaveGalleryEntriesFromUpstreamData(
		ctx, data, responsePreview, payload, formatInfo.Extension, galleryMeta,
		"Saving generated images", hooks, chromaMode, promptGuard,
	)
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
) ([]*GalleryEntry, error) {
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

	var pasteBackWeight int64
	if hooks.PasteBack != nil {
		pasteBackWeight = int64(max(0, imageSources[0].Width)) * int64(max(0, imageSources[0].Height)) * 12
	}
	release, err := s.budget.Reserve(ctx, s.UpstreamTaskMemoryWeight(nil)+pasteBackWeight)
	if err != nil {
		return nil, &UpstreamAPIError{Message: err.Error(), Err: err}
	}
	defer release()

	upStart := time.Now()
	data, responsePreview, err := s.RunAsyncProvider(ctx, apiURL, apiKey, providerConfigRaw, &payload.GenerateRequest, socks5Proxy, promptGuard, uploads, hooks)
	hooks.StageTimer.ObserveSince("upstream_wait", upStart)
	if err != nil {
		return nil, err
	}
	galleryMeta["upstream_duration_ms"] = int(time.Since(upStart).Milliseconds())
	return s.SaveGalleryEntriesFromUpstreamData(
		ctx, data, responsePreview, &payload.GenerateRequest, formatInfo.Extension,
		galleryMeta, "Saving edited images", hooks, "", promptGuard,
	)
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

func escapeQuotes(s string) string {
	return strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s)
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
