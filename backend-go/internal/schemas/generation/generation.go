package generation

import (
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/apipaths"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/imagemodels"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/validators"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/common"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/validate"
)

var (
	AllowedQualities     = []string{"auto", "low", "medium", "high", "xhigh", "max"}
	AllowedOutputFormats = []string{"png", "jpeg", "webp", "svg", "gif"}
	AllowedComplexities  = []string{"low", "medium", "high"}
	AllowedBackgrounds   = []string{"auto", "opaque", "transparent", "chroma_green", "chroma_magenta"}
	AllowedResponseFmts  = []string{"url", "b64_json"}
	AllowedAPIPaths      = []string{apipaths.DefaultAPIPath, apipaths.ResponsesAPIPath, apipaths.ChatCompletionsAPIPath}

	generateAllowedFields = map[string]struct{}{
		"prompt": {}, "size": {}, "model": {}, "n": {}, "quality": {},
		"output_format": {}, "complexity": {}, "frame_count": {}, "frame_duration_ms": {},
		"output_compression": {}, "background": {}, "response_format": {}, "webhook_url": {},
		"api_path": {}, "api_preset_id": {}, "stream": {}, "partial_images": {},
		"safety_identifier": {},
	}
	editAllowedFields = mergeAllowed(generateAllowedFields, "paste_back")
)

func mergeAllowed(base map[string]struct{}, extra ...string) map[string]struct{} {
	out := make(map[string]struct{}, len(base)+len(extra))
	for k := range base {
		out[k] = struct{}{}
	}
	for _, k := range extra {
		out[k] = struct{}{}
	}
	return out
}

// ValidateImageSize validates and normalizes 'auto' or 'WIDTHxHEIGHT' strings.
func ValidateImageSize(size string, animated bool) (string, error) {
	if size == "auto" {
		return size, nil
	}
	parts := strings.SplitN(strings.ToLower(size), "x", 2)
	if len(parts) != 2 {
		return "", fmt.Errorf("size must be 'auto' or formatted as WIDTHxHEIGHT")
	}
	w, err1 := strconv.Atoi(parts[0])
	h, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil {
		return "", fmt.Errorf("size must be 'auto' or formatted as WIDTHxHEIGHT")
	}
	if w <= 0 || h <= 0 || max(w, h) > 3840 {
		return "", fmt.Errorf("size width and height must be positive, with max side <= 3840")
	}
	pixels := w * h
	aspect := math.Max(float64(w)/float64(h), float64(h)/float64(w))
	if w%16 != 0 || h%16 != 0 {
		return "", fmt.Errorf("size width and height must be multiples of 16")
	}
	if aspect > 3 {
		return "", fmt.Errorf("size aspect ratio must not exceed 3:1")
	}
	if pixels > 8294400 {
		return "", fmt.Errorf("size total pixels must not exceed 8294400")
	}
	if !animated && pixels < 655360 {
		return "", fmt.Errorf("size total pixels must be at least 655360")
	}
	return fmt.Sprintf("%dx%d", w, h), nil
}

// GenerateRequest mirrors backend/app/schemas/generation.py:GenerateRequest.
type GenerateRequest struct {
	Prompt            string          `json:"prompt"`
	Size              string          `json:"size"`
	Model             string          `json:"model"`
	N                 int             `json:"n"`
	Quality           string          `json:"quality"`
	OutputFormat      string          `json:"output_format"`
	Complexity        *string         `json:"complexity"`
	FrameCount        *int            `json:"frame_count"`
	FrameDurationMs   *int            `json:"frame_duration_ms"`
	OutputCompression *int            `json:"output_compression"`
	Background        string          `json:"background"`
	ResponseFormat    *string         `json:"response_format"`
	WebhookURL        *string         `json:"webhook_url"`
	APIPath           *string         `json:"api_path"`
	APIPresetID       *string         `json:"api_preset_id"`
	Stream            bool            `json:"stream"`
	PartialImages     int             `json:"partial_images"`
	SafetyIdentifier  *string         `json:"safety_identifier"`
	FieldsSet         map[string]bool `json:"-"`
}

// Clone returns a shallow-safe copy of GenerateRequest with independent pointer & map copies.
func (r *GenerateRequest) Clone() *GenerateRequest {
	if r == nil {
		return nil
	}
	c := *r
	if r.Complexity != nil {
		v := *r.Complexity
		c.Complexity = &v
	}
	if r.FrameCount != nil {
		v := *r.FrameCount
		c.FrameCount = &v
	}
	if r.FrameDurationMs != nil {
		v := *r.FrameDurationMs
		c.FrameDurationMs = &v
	}
	if r.OutputCompression != nil {
		v := *r.OutputCompression
		c.OutputCompression = &v
	}
	if r.ResponseFormat != nil {
		v := *r.ResponseFormat
		c.ResponseFormat = &v
	}
	if r.WebhookURL != nil {
		v := *r.WebhookURL
		c.WebhookURL = &v
	}
	if r.APIPath != nil {
		v := *r.APIPath
		c.APIPath = &v
	}
	if r.APIPresetID != nil {
		v := *r.APIPresetID
		c.APIPresetID = &v
	}
	if r.SafetyIdentifier != nil {
		v := *r.SafetyIdentifier
		c.SafetyIdentifier = &v
	}
	if r.FieldsSet != nil {
		fs := make(map[string]bool, len(r.FieldsSet))
		for k, v := range r.FieldsSet {
			fs[k] = v
		}
		c.FieldsSet = fs
	}
	return &c
}

// EditRequest mirrors backend/app/schemas/generation.py:EditRequest.
type EditRequest struct {
	GenerateRequest
	PasteBack *bool `json:"paste_back"`
}

// Clone returns a copy of EditRequest.
func (r *EditRequest) Clone() *EditRequest {
	if r == nil {
		return nil
	}
	base := r.GenerateRequest.Clone()
	var pb *bool
	if r.PasteBack != nil {
		v := *r.PasteBack
		pb = &v
	}
	return &EditRequest{GenerateRequest: *base, PasteBack: pb}
}

// DecodeGenerateRequest parses and validates a JSON GenerateRequest body.
func DecodeGenerateRequest(raw []byte) (*GenerateRequest, error) {
	obj, err := validate.DecodeJSONObject(raw)
	if err != nil {
		return nil, err
	}
	return ParseGenerateObject(obj)
}

// DecodeEditRequest parses and validates a JSON EditRequest body.
func DecodeEditRequest(raw []byte) (*EditRequest, error) {
	obj, err := validate.DecodeJSONObject(raw)
	if err != nil {
		return nil, err
	}
	return ParseEditObject(obj)
}

// ParseGenerateObject validates a decoded JSON/form map against GenerateRequest rules.
func ParseGenerateObject(obj map[string]any) (*GenerateRequest, error) {
	errs := &validate.ValidationErrors{}
	req := parseGenerateInto(obj, errs)
	validate.CheckAllowedFields(obj, generateAllowedFields, nil, errs)
	if !errs.HasErrors() {
		if err := req.validateOutputOptions(); err != nil {
			errs.Add(err.Error())
		}
	}
	if errs.HasErrors() {
		return nil, errs
	}
	return req, nil
}

// ParseEditObject validates a decoded JSON/form map against EditRequest rules.
func ParseEditObject(obj map[string]any) (*EditRequest, error) {
	errs := &validate.ValidationErrors{}
	base := parseGenerateInto(obj, errs)
	var pasteBack *bool
	if v, ok := obj["paste_back"]; ok && v != nil {
		b, ok := validate.AsBoolLax(v, []string{"paste_back"}, errs)
		if ok {
			pasteBack = &b
		}
	}
	validate.CheckAllowedFields(obj, editAllowedFields, nil, errs)
	req := &EditRequest{GenerateRequest: *base, PasteBack: pasteBack}
	if !errs.HasErrors() {
		if err := req.validateOutputOptions(); err != nil {
			errs.Add(err.Error())
		} else if err := req.ValidateEditBackground(); err != nil {
			errs.Add(err.Error())
		}
	}
	if errs.HasErrors() {
		return nil, errs
	}
	return req, nil
}

func parseGenerateInto(obj map[string]any, errs *validate.ValidationErrors) *GenerateRequest {
	fs := make(map[string]bool, len(obj))
	for k := range obj {
		fs[k] = true
	}
	req := &GenerateRequest{
		Size:          "auto",
		Model:         apipaths.DefaultImageModel,
		N:             1,
		Quality:       "auto",
		OutputFormat:  "png",
		Background:    "auto",
		PartialImages: 2,
		FieldsSet:     fs,
	}

	if v, ok := obj["prompt"]; !ok || v == nil {
		if !ok {
			errs.Add("Field required", "prompt")
		} else {
			errs.Add("Input should be a valid string", "prompt")
		}
	} else if s, ok := validate.AsString(v, []string{"prompt"}, errs); ok {
		if validate.CheckStringBounds(s, 1, imagemodels.MaxPromptChars, nil, []string{"prompt"}, errs) {
			if strings.TrimSpace(s) == "" {
				errs.Add("prompt must not be empty", "prompt")
			} else {
				req.Prompt = s
			}
		}
	}

	if v, ok := obj["size"]; ok {
		if s, ok := validate.AsString(v, []string{"size"}, errs); ok && validate.CheckStringBounds(s, 0, 40, nil, []string{"size"}, errs) {
			req.Size = s
		}
	}
	if v, ok := obj["model"]; ok {
		if s, ok := validate.AsString(v, []string{"model"}, errs); ok && validate.CheckStringBounds(s, 0, 200, nil, []string{"model"}, errs) {
			req.Model = s
		}
	}
	if v, ok := obj["n"]; ok {
		if n, ok := validate.AsIntLax(v, []string{"n"}, errs); ok && validate.CheckIntBounds(n, 1, 10, true, true, []string{"n"}, errs) {
			req.N = int(n)
		}
	}
	if v, ok := obj["quality"]; ok {
		if s, ok := validate.AsString(v, []string{"quality"}, errs); ok && validate.CheckLiteral(s, AllowedQualities, []string{"quality"}, errs) {
			req.Quality = s
		}
	}
	if v, ok := obj["output_format"]; ok {
		if s, ok := validate.AsString(v, []string{"output_format"}, errs); ok && validate.CheckLiteral(s, AllowedOutputFormats, []string{"output_format"}, errs) {
			req.OutputFormat = s
		}
	}
	if v, ok := obj["complexity"]; ok && v != nil {
		if s, ok := validate.AsString(v, []string{"complexity"}, errs); ok && validate.CheckLiteral(s, AllowedComplexities, []string{"complexity"}, errs) {
			req.Complexity = &s
		}
	}
	if v, ok := obj["frame_count"]; ok && v != nil {
		if fc, ok := validate.AsIntLax(v, []string{"frame_count"}, errs); ok && validate.CheckIntBounds(fc, 2, 64, true, true, []string{"frame_count"}, errs) {
			val := int(fc)
			req.FrameCount = &val
		}
	}
	if v, ok := obj["frame_duration_ms"]; ok && v != nil {
		if fd, ok := validate.AsIntLax(v, []string{"frame_duration_ms"}, errs); ok && validate.CheckIntBounds(fd, 20, 2000, true, true, []string{"frame_duration_ms"}, errs) {
			val := int(fd)
			req.FrameDurationMs = &val
		}
	}
	if v, ok := obj["output_compression"]; ok && v != nil {
		if oc, ok := validate.AsIntLax(v, []string{"output_compression"}, errs); ok && validate.CheckIntBounds(oc, 0, 100, true, true, []string{"output_compression"}, errs) {
			val := int(oc)
			req.OutputCompression = &val
		}
	}
	if v, ok := obj["background"]; ok {
		if s, ok := validate.AsString(v, []string{"background"}, errs); ok && validate.CheckLiteral(s, AllowedBackgrounds, []string{"background"}, errs) {
			req.Background = s
		}
	}
	if v, ok := obj["response_format"]; ok && v != nil {
		if s, ok := validate.AsString(v, []string{"response_format"}, errs); ok && validate.CheckLiteral(s, AllowedResponseFmts, []string{"response_format"}, errs) {
			req.ResponseFormat = &s
		}
	}
	if v, ok := obj["webhook_url"]; ok && v != nil {
		if s, ok := validate.AsString(v, []string{"webhook_url"}, errs); ok && validate.CheckStringBounds(s, 0, 2048, nil, []string{"webhook_url"}, errs) {
			norm, err := validators.NormalizeWebhookURL(s)
			if err != nil {
				errs.Add(err.Error(), "webhook_url")
			} else if norm != "" {
				req.WebhookURL = &norm
			}
		}
	}
	if v, ok := obj["api_path"]; ok && v != nil {
		if s, ok := validate.AsString(v, []string{"api_path"}, errs); ok && validate.CheckLiteral(s, AllowedAPIPaths, []string{"api_path"}, errs) {
			req.APIPath = &s
		}
	}
	if v, ok := obj["api_preset_id"]; ok && v != nil {
		if s, ok := validate.AsString(v, []string{"api_preset_id"}, errs); ok && validate.CheckStringBounds(s, 0, 128, nil, []string{"api_preset_id"}, errs) {
			req.APIPresetID = &s
		}
	}
	if v, ok := obj["stream"]; ok {
		if b, ok := validate.AsBoolLax(v, []string{"stream"}, errs); ok {
			req.Stream = b
		}
	}
	if v, ok := obj["partial_images"]; ok {
		if p, ok := validate.AsIntLax(v, []string{"partial_images"}, errs); ok && validate.CheckIntBounds(p, 1, 3, true, true, []string{"partial_images"}, errs) {
			req.PartialImages = int(p)
		}
	}
	if v, ok := obj["safety_identifier"]; ok && v != nil {
		if s, ok := validate.AsString(v, []string{"safety_identifier"}, errs); ok && validate.CheckStringBounds(s, 0, 128, nil, []string{"safety_identifier"}, errs) {
			trimmed := strings.TrimSpace(s)
			if trimmed != "" {
				req.SafetyIdentifier = &trimmed
			}
		}
	}
	return req
}

func (r *GenerateRequest) validateOutputOptions() error {
	size, err := ValidateImageSize(r.Size, r.OutputFormat == "gif")
	if err != nil {
		return err
	}
	r.Size = size
	if r.OutputFormat != "gif" && (r.FrameCount != nil || r.FrameDurationMs != nil) {
		return fmt.Errorf("frame fields are GIF-only")
	}
	if r.OutputFormat == "svg" || r.OutputFormat == "gif" {
		if r.Stream || r.OutputCompression != nil || strings.HasPrefix(r.Background, "chroma_") {
			return fmt.Errorf("SVG/GIF does not support streaming, compression or chroma backgrounds")
		}
		if r.OutputFormat == "svg" && r.N != 1 {
			return fmt.Errorf("SVG requires n=1")
		}
		if r.OutputFormat == "gif" {
			if r.FrameCount == nil || *r.FrameCount == 0 {
				fc := 9
				r.FrameCount = &fc
			}
			if r.FrameDurationMs == nil || *r.FrameDurationMs == 0 {
				fd := 200
				r.FrameDurationMs = &fd
			}
			if *r.FrameDurationMs%10 != 0 {
				return fmt.Errorf("frame_duration_ms must be a multiple of 10")
			}
		}
		return nil
	}
	if r.OutputFormat == "png" {
		r.OutputCompression = nil
	} else if r.OutputCompression == nil {
		def := 100
		r.OutputCompression = &def
	}
	if r.Background == "chroma_green" || r.Background == "chroma_magenta" {
		r.OutputFormat = "png"
		r.OutputCompression = nil
	} else if r.Background == "transparent" && r.OutputFormat == "jpeg" {
		r.OutputFormat = "png"
		r.OutputCompression = nil
	}
	return nil
}

// ValidateEditBackground enforces edit-only restrictions.
func (r *EditRequest) ValidateEditBackground() error {
	if r.OutputFormat == "svg" {
		return fmt.Errorf("SVG is generation-only")
	}
	if r.Background == "chroma_green" || r.Background == "chroma_magenta" {
		return fmt.Errorf("Local chroma removal is only available for image generation")
	}
	return nil
}

// NormalizeModelOptions enforces model/quality/format compatibility after preset resolution.
func (r *GenerateRequest) NormalizeModelOptions(apiPath string) error {
	r.Model = strings.TrimSpace(r.Model)
	if err := imagemodels.ValidateImageModelOptions(r.Model, r.Quality, apiPath); err != nil {
		return err
	}
	if r.Complexity != nil && !imagemodels.IsImage26(r.Model) {
		return fmt.Errorf("complexity requires GPT Image 2.6")
	}
	if (r.OutputFormat == "svg" || r.OutputFormat == "gif") && !imagemodels.IsImage26(r.Model) {
		return fmt.Errorf("SVG/GIF requires GPT Image 2.6")
	}
	if imagemodels.IsImage25(r.Model) || imagemodels.IsImage26(r.Model) {
		r.ResponseFormat = nil
	}
	return nil
}

// NormalizeGenerateRequest validates and applies defaults to a typed GenerateRequest without map round-trips.
func NormalizeGenerateRequest(req *GenerateRequest, apiPath string) (*GenerateRequest, error) {
	if req == nil {
		return nil, fmt.Errorf("generate request is required")
	}
	out := req.Clone()
	if out.FieldsSet == nil {
		out.FieldsSet = make(map[string]bool)
		if strings.TrimSpace(out.Prompt) != "" {
			out.FieldsSet["prompt"] = true
		}
		if strings.TrimSpace(out.Size) != "" {
			out.FieldsSet["size"] = true
		}
		if strings.TrimSpace(out.Model) != "" {
			out.FieldsSet["model"] = true
		}
		if out.N != 0 {
			out.FieldsSet["n"] = true
		}
		if strings.TrimSpace(out.Quality) != "" {
			out.FieldsSet["quality"] = true
		}
		if strings.TrimSpace(out.OutputFormat) != "" {
			out.FieldsSet["output_format"] = true
		}
		if out.Complexity != nil {
			out.FieldsSet["complexity"] = true
		}
		if out.FrameCount != nil {
			out.FieldsSet["frame_count"] = true
		}
		if out.FrameDurationMs != nil {
			out.FieldsSet["frame_duration_ms"] = true
		}
		if out.OutputCompression != nil {
			out.FieldsSet["output_compression"] = true
		}
		if strings.TrimSpace(out.Background) != "" {
			out.FieldsSet["background"] = true
		}
		if out.ResponseFormat != nil {
			out.FieldsSet["response_format"] = true
		}
		if out.WebhookURL != nil {
			out.FieldsSet["webhook_url"] = true
		}
		if out.APIPath != nil {
			out.FieldsSet["api_path"] = true
		}
		if out.APIPresetID != nil {
			out.FieldsSet["api_preset_id"] = true
		}
		if out.Stream {
			out.FieldsSet["stream"] = true
		}
		if out.PartialImages != 0 {
			out.FieldsSet["partial_images"] = true
		}
		if out.SafetyIdentifier != nil {
			out.FieldsSet["safety_identifier"] = true
		}
	}

	errs := &validate.ValidationErrors{}
	if !validate.CheckStringBounds(out.Prompt, 1, imagemodels.MaxPromptChars, nil, []string{"prompt"}, errs) {
		// bound error recorded
	} else if strings.TrimSpace(out.Prompt) == "" {
		errs.Add("prompt must not be empty", "prompt")
	}

	if out.Size == "" {
		out.Size = "auto"
	} else {
		validate.CheckStringBounds(out.Size, 0, 40, nil, []string{"size"}, errs)
	}
	if out.Model == "" {
		out.Model = apipaths.DefaultImageModel
	} else {
		validate.CheckStringBounds(out.Model, 0, 200, nil, []string{"model"}, errs)
	}
	if out.N == 0 {
		out.N = 1
	} else {
		validate.CheckIntBounds(int64(out.N), 1, 10, true, true, []string{"n"}, errs)
	}
	if out.Quality == "" {
		out.Quality = "auto"
	} else {
		validate.CheckLiteral(out.Quality, AllowedQualities, []string{"quality"}, errs)
	}
	if out.OutputFormat == "" {
		out.OutputFormat = "png"
	} else {
		validate.CheckLiteral(out.OutputFormat, AllowedOutputFormats, []string{"output_format"}, errs)
	}
	if out.Complexity != nil {
		validate.CheckLiteral(*out.Complexity, AllowedComplexities, []string{"complexity"}, errs)
	}
	if out.FrameCount != nil {
		validate.CheckIntBounds(int64(*out.FrameCount), 2, 64, true, true, []string{"frame_count"}, errs)
	}
	if out.FrameDurationMs != nil {
		validate.CheckIntBounds(int64(*out.FrameDurationMs), 20, 2000, true, true, []string{"frame_duration_ms"}, errs)
	}
	if out.OutputCompression != nil {
		validate.CheckIntBounds(int64(*out.OutputCompression), 0, 100, true, true, []string{"output_compression"}, errs)
	}
	if out.Background == "" {
		out.Background = "auto"
	} else {
		validate.CheckLiteral(out.Background, AllowedBackgrounds, []string{"background"}, errs)
	}
	if out.ResponseFormat != nil {
		validate.CheckLiteral(*out.ResponseFormat, AllowedResponseFmts, []string{"response_format"}, errs)
	}
	if out.WebhookURL != nil {
		if validate.CheckStringBounds(*out.WebhookURL, 0, 2048, nil, []string{"webhook_url"}, errs) {
			norm, err := validators.NormalizeWebhookURL(*out.WebhookURL)
			if err != nil {
				errs.Add(err.Error(), "webhook_url")
			} else if norm != "" {
				out.WebhookURL = &norm
			} else {
				out.WebhookURL = nil
			}
		}
	}
	if out.APIPath != nil {
		validate.CheckLiteral(*out.APIPath, AllowedAPIPaths, []string{"api_path"}, errs)
	}
	if out.APIPresetID != nil {
		validate.CheckStringBounds(*out.APIPresetID, 0, 128, nil, []string{"api_preset_id"}, errs)
	}
	if out.PartialImages == 0 {
		out.PartialImages = 2
	} else {
		validate.CheckIntBounds(int64(out.PartialImages), 1, 3, true, true, []string{"partial_images"}, errs)
	}
	if out.SafetyIdentifier != nil {
		if validate.CheckStringBounds(*out.SafetyIdentifier, 0, 128, nil, []string{"safety_identifier"}, errs) {
			trimmed := strings.TrimSpace(*out.SafetyIdentifier)
			if trimmed != "" {
				out.SafetyIdentifier = &trimmed
			} else {
				out.SafetyIdentifier = nil
			}
		}
	}

	if !errs.HasErrors() {
		if err := out.validateOutputOptions(); err != nil {
			errs.Add(err.Error())
		} else if strings.TrimSpace(apiPath) != "" {
			if err := out.NormalizeModelOptions(apiPath); err != nil {
				errs.Add(err.Error())
			}
		}
	}
	if errs.HasErrors() {
		return nil, errs
	}
	return out, nil
}

// NormalizeEditRequest validates and applies defaults to a typed EditRequest without map round-trips.
func NormalizeEditRequest(req *EditRequest, apiPath string) (*EditRequest, error) {
	if req == nil {
		return nil, fmt.Errorf("edit request is required")
	}
	base, err := NormalizeGenerateRequest(&req.GenerateRequest, "")
	if err != nil {
		return nil, err
	}
	var pb *bool
	if req.PasteBack != nil {
		v := *req.PasteBack
		pb = &v
	}
	out := &EditRequest{GenerateRequest: *base, PasteBack: pb}
	if err := out.ValidateEditBackground(); err != nil {
		errs := &validate.ValidationErrors{}
		errs.Add(err.Error())
		return nil, errs
	}
	if strings.TrimSpace(apiPath) != "" {
		if err := out.NormalizeModelOptions(apiPath); err != nil {
			errs := &validate.ValidationErrors{}
			errs.Add(err.Error())
			return nil, errs
		}
	}
	return out, nil
}

// GenerateJobResponse mirrors backend/app/schemas/generation.py:GenerateJobResponse.
type GenerateJobResponse struct {
	JobID     string  `json:"job_id"`
	Status    string  `json:"status"`
	Message   *string `json:"message"`
	Stage     *string `json:"stage"`
	Operation *string `json:"operation"`
}

// UsageSummary mirrors backend/app/schemas/generation.py:UsageSummary.
type UsageSummary struct {
	Raw               map[string]any `json:"raw"`
	InputTokens       *int           `json:"input_tokens"`
	OutputTokens      *int           `json:"output_tokens"`
	TextInputTokens   *int           `json:"text_input_tokens"`
	ImageInputTokens  *int           `json:"image_input_tokens"`
	ImageOutputTokens *int           `json:"image_output_tokens"`
	TotalTokens       *int           `json:"total_tokens"`
	Available         bool           `json:"available"`
}

// CostEstimate mirrors backend/app/schemas/generation.py:CostEstimate.
type CostEstimate struct {
	Currency         string   `json:"currency"`
	EstimatedCostUSD *float64 `json:"estimated_cost_usd"`
	RateSource       string   `json:"rate_source"`
	PricingModel     *string  `json:"pricing_model"`
	Complete         bool     `json:"complete"`
	Reason           *string  `json:"reason"`
}

// GenerateJobImage mirrors backend/app/schemas/generation.py:GenerateJobImage.
type GenerateJobImage struct {
	ImageID            string   `json:"image_id"`
	ImageURL           string   `json:"image_url"`
	Filename           string   `json:"filename"`
	UnitIndex          *int     `json:"unit_index"`
	ResultIndex        *int     `json:"result_index"`
	ImageWidth         *int     `json:"image_width"`
	ImageHeight        *int     `json:"image_height"`
	SentPrompt         *string  `json:"sent_prompt"`
	RevisedPrompt      *string  `json:"revised_prompt"`
	ReportedSize       *string  `json:"reported_size"`
	ReportedQuality    *string  `json:"reported_quality"`
	UpstreamDurationMs *int     `json:"upstream_duration_ms"`
	ChromaStatus       *string  `json:"chroma_status"`
	Diagnostics        []string `json:"diagnostics"`
	PasteBack          *string  `json:"paste_back"`
	PasteBackScale     *float64 `json:"paste_back_scale"`
}

// JobUnitRemoteSummary mirrors backend/app/schemas/generation.py:JobUnitRemoteSummary.
type JobUnitRemoteSummary struct {
	Phase             string  `json:"phase"`
	TaskID            *string `json:"task_id"`
	SubmittedAt       *string `json:"submitted_at"`
	DeadlineAt        *string `json:"deadline_at"`
	HasStatusURL      bool    `json:"has_status_url"`
	HasResultURL      bool    `json:"has_result_url"`
	HasCancelURL      bool    `json:"has_cancel_url"`
	HasIdempotencyKey bool    `json:"has_idempotency_key"`
}

// JobUnitDiagnostics mirrors backend/app/schemas/generation.py:JobUnitDiagnostics.
type JobUnitDiagnostics struct {
	UnitID        string                `json:"unit_id"`
	UnitIndex     int                   `json:"unit_index"`
	Status        string                `json:"status"`
	Stage         *string               `json:"stage"`
	Message       *string               `json:"message"`
	Error         *string               `json:"error"`
	Attempts      int                   `json:"attempts"`
	RecoveryCount int                   `json:"recovery_count"`
	Remote        *JobUnitRemoteSummary `json:"remote"`
	Diagnostics   map[string]any        `json:"diagnostics"`
}

// JobDiagnosticsResponse mirrors backend/app/schemas/generation.py:JobDiagnosticsResponse.
type JobDiagnosticsResponse struct {
	JobID string               `json:"job_id"`
	Units []JobUnitDiagnostics `json:"units"`
}

// GenerateJobStatus mirrors backend/app/schemas/generation.py:GenerateJobStatus.
type GenerateJobStatus struct {
	GenerateJobResponse
	ID                  *string            `json:"id"`
	ImageID             *string            `json:"image_id"`
	ImageURL            *string            `json:"image_url"`
	Images              []GenerateJobImage `json:"images"`
	UnitStatuses        map[string]string  `json:"unit_statuses"`
	AgentTurnID         *string            `json:"agent_turn_id"`
	AgentConversationID *string            `json:"agent_conversation_id"`
	Prompt              *string            `json:"prompt"`
	Size                *string            `json:"size"`
	CreatedAt           *string            `json:"created_at"`
	StartedAt           *string            `json:"started_at"`
	CompletedAt         *string            `json:"completed_at"`
	UpdatedAt           *string            `json:"updated_at"`
	ImageWidth          *int               `json:"image_width"`
	ImageHeight         *int               `json:"image_height"`
	Model               *string            `json:"model"`
	Quality             *string            `json:"quality"`
	OutputFormat        *string            `json:"output_format"`
	OutputCompression   *int               `json:"output_compression"`
	Complexity          *string            `json:"complexity"`
	FrameCount          *int               `json:"frame_count"`
	FrameDurationMs     *int               `json:"frame_duration_ms"`
	MarkupApplied       *bool              `json:"markup_applied"`
	Background          *string            `json:"background"`
	ResponseFormat      *string            `json:"response_format"`
	SafetyIdentifier    *string            `json:"safety_identifier"`
	N                   *int               `json:"n"`
	CompletedCount      *int               `json:"completed_count"`
	SuccessCount        *int               `json:"success_count"`
	FailureCount        *int               `json:"failure_count"`
	APIPath             *string            `json:"api_path"`
	APIPresetID         *string            `json:"api_preset_id"`
	APIPresetName       *string            `json:"api_preset_name"`
	Duration            *string            `json:"duration"`
	StageTimings        map[string]float64 `json:"stage_timings"`
	Usage               *UsageSummary      `json:"usage"`
	Cost                *CostEstimate      `json:"cost"`
	Streaming           *bool              `json:"streaming"`
	PartialImages       *int               `json:"partial_images"`
	MaskApplied         *bool              `json:"mask_applied"`
	PasteBack           *bool              `json:"paste_back"`
	Error               *string            `json:"error"`
}

// JobListResponse wraps active/recent jobs returned by GET /api/generate/jobs (matching Python router).
type JobListResponse struct {
	Jobs []GenerateJobStatus `json:"jobs"`
}

// MessageResponse re-exports common.MessageResponse alias if needed.
type MessageResponse = common.MessageResponse
