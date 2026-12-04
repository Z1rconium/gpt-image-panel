package upstream

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/diagnostics"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/providermapping"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/redaction"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/secrets"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/utils"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/httpx"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/generation"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/provider"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/validate"
)

const (
	cancelTimeout            = 10 * time.Second
	maxPollDelay             = 15 * time.Second
	maxTaskIDChars           = 512
	maxPollErrorTextChars    = 500
	maxRetryableResponseSize = 64 * 1024
	asyncProviderLabel       = "async provider"
)

var (
	modelInPathRe       = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._\-/]{0,199}$`)
	modelPlaceholderRe  = regexp.MustCompile(`\{\{\s*model\s*\}\}`)
	taskIDPlaceholderRe = regexp.MustCompile(`\{\{\s*task_id\s*\}\}`)
	taskIDVarsOnly      = map[string]bool{"task_id": true}
)

type retryablePollError struct {
	msg    string
	status int
}

func (e *retryablePollError) Error() string { return e.msg }

type pollHTTPError struct {
	err    error
	status int
}

func (e *pollHTTPError) Error() string { return e.err.Error() }
func (e *pollHTTPError) Unwrap() error { return e.err }

type pollTimeoutError struct{}

func (e *pollTimeoutError) Error() string { return "poll timeout" }

func loadProviderConfigForUpstream(raw any) (*provider.ResolvedProviderConfig, error) {
	cfg, err := provider.ResolveProviderConfig(raw)
	if err == nil {
		return cfg, nil
	}
	var ve *validate.ValidationErrors
	if errors.As(err, &ve) && len(ve.Issues) > 0 {
		first := ve.Issues[0]
		loc := strings.Join(first.Loc, ".")
		return nil, &UpstreamAPIError{Message: fmt.Sprintf("Invalid provider_config (%s): %s", loc, first.Msg), Err: err}
	}
	return nil, &UpstreamAPIError{Message: redaction.RedactSensitiveText(fmt.Sprintf("Invalid provider_config: %v", err)), Err: err}
}

// BuildTemplateVariables builds mapping template inputs for a generation/edit request.
func BuildTemplateVariables(payload *generation.GenerateRequest, promptGuard bool) map[string]any {
	bg := payload.Background
	if strings.HasPrefix(bg, "chroma_") {
		bg = "opaque"
	}
	vars := map[string]any{
		"prompt":            SentGenerationPrompt(payload, promptGuard),
		"model":             payload.Model,
		"n":                 payload.N,
		"quality":           payload.Quality,
		"complexity":        nilOrString(payload.Complexity),
		"frame_count":       nilOrInt(payload.FrameCount),
		"frame_duration_ms": nilOrInt(payload.FrameDurationMs),
		"output_format":     payload.OutputFormat,
		"background":        bg,
		"safety_identifier": nilOrString(payload.SafetyIdentifier),
	}
	if payload.Size != "auto" {
		parts := strings.SplitN(strings.ToLower(payload.Size), "x", 2)
		if len(parts) == 2 {
			if w, err1 := strconv.Atoi(parts[0]); err1 == nil {
				if h, err2 := strconv.Atoi(parts[1]); err2 == nil {
					vars["size"] = payload.Size
					vars["width"] = w
					vars["height"] = h
				}
			}
		}
	}
	return vars
}

func nilOrString(p *string) any {
	if p == nil {
		return nil
	}
	return *p
}

func nilOrInt(p *int) any {
	if p == nil {
		return nil
	}
	return *p
}

// RenderSubmitPath interpolates {{model}} in submit path after strict path safety checks.
func RenderSubmitPath(path, model string) (string, error) {
	if !modelPlaceholderRe.MatchString(path) {
		return path, nil
	}
	if !modelInPathRe.MatchString(model) || strings.Contains(model, "..") || strings.Contains(model, "//") {
		return "", &UpstreamAPIError{Message: "Model name cannot be used in the provider URL path; use letters, digits, . _ - and /"}
	}
	return modelPlaceholderRe.ReplaceAllString(path, model), nil
}

// RenderURLTemplate interpolates {{task_id}} escaped as a path segment.
func RenderURLTemplate(tpl, taskID string) (string, error) {
	if taskID == "" {
		return "", &UpstreamAPIError{Message: "Provider task id is empty; cannot build a follow-up URL"}
	}
	if len(taskID) > maxTaskIDChars {
		return "", &UpstreamAPIError{Message: "Provider task id is too long to use in a follow-up URL"}
	}
	return taskIDPlaceholderRe.ReplaceAllString(tpl, url.PathEscape(taskID)), nil
}

// AppendQuery renders templated query parameters onto rawURL.
func AppendQuery(rawURL string, queryPairs [][2]string, variables map[string]any, allowed map[string]bool) (string, error) {
	if len(queryPairs) == 0 {
		return rawURL, nil
	}
	vals := make(url.Values)
	var keys []string
	for _, pair := range queryPairs {
		k, tpl := pair[0], pair[1]
		val, err := providermapping.RenderTemplate(tpl, variables, allowed)
		if err != nil {
			return "", err
		}
		if val == nil {
			continue
		}
		if m, ok := val.(map[string]any); ok && len(m) == 0 {
			continue
		}
		keys = append(keys, k)
		vals.Add(k, fmt.Sprint(val))
	}
	if len(keys) == 0 {
		return rawURL, nil
	}
	sep := "?"
	if strings.Contains(rawURL, "?") {
		sep = "&"
	}
	return rawURL + sep + vals.Encode(), nil
}

func (s *Service) authHeaders(cfg *provider.ResolvedProviderConfig, apiKey, idempotencyKey string, jsonBody bool) (http.Header, error) {
	val := strings.TrimSpace(cfg.Auth.Scheme + " " + apiKey)
	hdr := make(http.Header)
	hdr.Set(cfg.Auth.Header, val)
	hdr.Set("User-Agent", s.userAgent())
	if jsonBody {
		hdr.Set("Content-Type", "application/json")
	}
	if idempotencyKey != "" && cfg.Submit.IdempotencyHeader != "" {
		for k := range hdr {
			if strings.EqualFold(k, cfg.Submit.IdempotencyHeader) {
				return nil, fmt.Errorf("submit.idempotency_header cannot override a client-owned header")
			}
		}
		hdr.Set(cfg.Submit.IdempotencyHeader, idempotencyKey)
	}
	return hdr, nil
}

func (s *Service) validatedProviderURL(ctx context.Context, rawURL string, secrets ...string) (string, error) {
	target, err := s.pool.PrepareUpstreamURL(ctx, rawURL, true)
	if err != nil {
		return "", &UpstreamAPIError{Message: redaction.RedactSensitiveText(fmt.Sprintf("Provider URL rejected: %v", err), secrets...), Err: err}
	}
	return target, nil
}

func (s *Service) validatedFollowupURL(ctx context.Context, rawURL, apiURL, label string, secretVals ...string) (logicalURL, targetURL string, err error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return "", "", &UpstreamAPIError{Message: fmt.Sprintf("Provider %s URL is empty", label)}
	}
	if !secrets.SameOrigin(apiURL, trimmed) {
		return "", "", &UpstreamAPIError{Message: fmt.Sprintf("Provider %s URL must be on the same origin as the preset API URL", label)}
	}
	target, err := s.validatedProviderURL(ctx, trimmed, secretVals...)
	if err != nil {
		return "", "", err
	}
	return trimmed, target, nil
}

func selectString(src any, path *string) string {
	if src == nil || path == nil || *path == "" {
		return ""
	}
	v, err := providermapping.SelectFirst(src, *path)
	if err != nil || v == nil {
		return ""
	}
	return strings.TrimSpace(fmt.Sprint(v))
}

type remoteTask struct {
	taskID       string
	statusURL    string // logical URL
	resultURL    string // logical URL
	cancelURL    string // logical URL
	deadline     time.Time
	submitResult map[string]any
}

type submitTransport struct {
	path              string
	method            string
	query             [][2]string
	body              map[string]any
	bodyFormat        string
	idempotencyHeader string
	filesImages       string
	filesMask         string
	filesMarkup       string
}

func (s *Service) requestJSON(ctx context.Context, client *http.Client, method, targetURL string, headers http.Header, jsonBody any, maxBytes int64, secrets ...string) (map[string]any, int, error) {
	var bodyReader io.Reader
	if jsonBody != nil {
		b, err := json.Marshal(jsonBody)
		if err != nil {
			return nil, 0, err
		}
		bodyReader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, targetURL, bodyReader)
	if err != nil {
		return nil, 0, err
	}
	req.Header = headers.Clone()
	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	res, _, perr := ParseUpstreamJSONResponseBounded(resp, maxBytes, asyncProviderLabel, nil, secrets...)
	return res, resp.StatusCode, perr
}

func (s *Service) submitProviderRequest(ctx context.Context, client *http.Client, sc submitTransport, targetURL string, headers http.Header, body any, uploads *EditUploads, secrets ...string) (map[string]any, int, error) {
	if sc.bodyFormat == "multipart" {
		fields, _ := body.(map[string]any)
		var files []multipartFileSpec
		if uploads != nil {
			for _, p := range uploads.Parts {
				files = append(files, multipartFileSpec{field: sc.filesImages, path: p.TempPath, filename: p.Filename, contentType: p.ContentType})
			}
			if uploads.MarkupPart != nil && sc.filesMarkup != "" {
				files = append(files, multipartFileSpec{field: sc.filesMarkup, path: uploads.MarkupPart.TempPath, filename: uploads.MarkupPart.Filename, contentType: "image/png"})
			}
			if uploads.MaskPart != nil && sc.filesMask != "" {
				ct := uploads.MaskPart.ContentType
				if ct == "" {
					ct = "image/png"
				}
				files = append(files, multipartFileSpec{field: sc.filesMask, path: uploads.MaskPart.TempPath, filename: uploads.MaskPart.Filename, contentType: ct})
			}
		}
		resp, err := doStreamingMultipartPOST(ctx, client, targetURL, headers, fields, files)
		if err != nil {
			return nil, 0, err
		}
		defer resp.Body.Close()
		res, _, perr := ParseUpstreamJSONResponseBounded(resp, s.maxJSONBytes(), asyncProviderLabel, nil, secrets...)
		return res, resp.StatusCode, perr
	}
	var payloadBody any
	if m, ok := body.(map[string]any); ok && len(m) > 0 {
		payloadBody = m
	} else if body != nil {
		if _, isMap := body.(map[string]any); !isMap {
			payloadBody = body
		}
	}
	return s.requestJSON(ctx, client, sc.method, targetURL, headers, payloadBody, s.maxJSONBytes(), secrets...)
}

func (s *Service) pollJSON(ctx context.Context, client *http.Client, method, targetURL string, headers http.Header, secrets ...string) (map[string]any, int, error) {
	if method == "" {
		method = http.MethodGet
	}
	var bodyReader io.Reader
	if method == http.MethodPost {
		bodyReader = bytes.NewReader([]byte("{}"))
	}
	req, err := http.NewRequestWithContext(ctx, method, targetURL, bodyReader)
	if err != nil {
		return nil, 0, err
	}
	req.Header = headers.Clone()
	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == 408 || resp.StatusCode == 425 || resp.StatusCode == 429 || resp.StatusCode >= 500 {
		txt, rerr := ReadLimitedTextResponse(resp, maxRetryableResponseSize, "Provider poll response")
		if rerr != nil {
			return nil, resp.StatusCode, &retryablePollError{msg: rerr.Error(), status: resp.StatusCode}
		}
		if len(txt) > maxPollErrorTextChars {
			txt = txt[:maxPollErrorTextChars]
		}
		return nil, resp.StatusCode, &retryablePollError{
			msg:    redaction.RedactSensitiveText(fmt.Sprintf("HTTP %d: %s", resp.StatusCode, txt), secrets...),
			status: resp.StatusCode,
		}
	}
	res, _, perr := ParseUpstreamJSONResponseBounded(resp, s.maxJSONBytes(), asyncProviderLabel, nil, secrets...)
	if perr != nil {
		return nil, resp.StatusCode, &pollHTTPError{err: perr, status: resp.StatusCode}
	}
	return res, resp.StatusCode, nil
}

func (s *Service) cancelRemote(cfg *provider.ResolvedProviderConfig, client *http.Client, cancelLogicalURL string, headers http.Header, secrets ...string) {
	if cfg.Cancel == nil || cancelLogicalURL == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), cancelTimeout)
	defer cancel()
	target, err := s.pool.PrepareUpstreamURL(ctx, cancelLogicalURL, true)
	if err != nil {
		return
	}
	_, _, _ = s.requestJSON(ctx, client, cfg.Cancel.Method, target, headers, nil, s.maxJSONBytes(), secrets...)
}

func (s *Service) resolveStatusURL(ctx context.Context, cfg *provider.ResolvedProviderConfig, submitResult map[string]any, taskID, apiURL string, secrets ...string) (string, string, error) {
	p := cfg.Poll
	var vars map[string]any
	if taskID != "" {
		vars = map[string]any{"task_id": taskID}
	}
	if p.URLPath != nil && *p.URLPath != "" {
		val := selectString(submitResult, p.URLPath)
		if val == "" {
			return "", "", &UpstreamAPIError{Message: fmt.Sprintf("Provider response did not include a status URL at %s", *p.URLPath)}
		}
		logical, _, err := s.validatedFollowupURL(ctx, val, apiURL, "status", secrets...)
		if err != nil {
			return "", "", err
		}
		u, err := AppendQuery(logical, p.Query, vars, taskIDVarsOnly)
		if err != nil {
			return "", "", err
		}
		return u, taskID, nil
	}
	resolvedID := taskID
	if resolvedID == "" {
		resolvedID = selectString(submitResult, p.TaskIDPath)
	}
	if resolvedID == "" {
		pathStr := ""
		if p.TaskIDPath != nil {
			pathStr = *p.TaskIDPath
		}
		return "", "", &UpstreamAPIError{Message: fmt.Sprintf("Provider response did not include a task id at %s", pathStr)}
	}
	seg, err := RenderURLTemplate(*p.URLTemplate, resolvedID)
	if err != nil {
		return "", "", err
	}
	logical := strings.TrimRight(apiURL, "/") + seg
	logical, err = AppendQuery(logical, p.Query, map[string]any{"task_id": resolvedID}, taskIDVarsOnly)
	if err != nil {
		return "", "", err
	}
	if _, err := s.validatedProviderURL(ctx, logical, secrets...); err != nil {
		return "", "", err
	}
	return logical, resolvedID, nil
}

func (s *Service) resolveMappedURL(ctx context.Context, urlPath, taskIDPath, urlTpl *string, label string, holders []map[string]any, taskID, apiURL string, required bool, secrets ...string) (string, error) {
	if urlPath != nil && *urlPath != "" {
		for _, h := range holders {
			if h == nil {
				continue
			}
			if val := selectString(h, urlPath); val != "" {
				logical, _, err := s.validatedFollowupURL(ctx, val, apiURL, label, secrets...)
				return logical, err
			}
		}
		if required {
			return "", &UpstreamAPIError{Message: fmt.Sprintf("Provider response did not include a %s URL at %s", label, *urlPath)}
		}
		return "", nil
	}
	if urlTpl != nil && *urlTpl != "" {
		resolved := taskID
		for _, h := range holders {
			if resolved != "" {
				break
			}
			if h != nil {
				resolved = selectString(h, taskIDPath)
			}
		}
		if resolved == "" {
			if required {
				pathStr := ""
				if taskIDPath != nil {
					pathStr = *taskIDPath
				}
				return "", &UpstreamAPIError{Message: fmt.Sprintf("Provider response did not include a task id at %s", pathStr)}
			}
			return "", nil
		}
		seg, err := RenderURLTemplate(*urlTpl, resolved)
		if err != nil {
			return "", err
		}
		logical := strings.TrimRight(apiURL, "/") + seg
		if _, err := s.validatedProviderURL(ctx, logical, secrets...); err != nil {
			return "", err
		}
		return logical, nil
	}
	return "", nil
}

func imageItemsFromResult(src any, cfg *provider.ResolvedProviderConfig) []map[string]any {
	key := "b64_json"
	if cfg.Result.ImageKind == "url" {
		key = "url"
	}
	vals, err := providermapping.SelectAll(src, cfg.Result.ImagesPath)
	if err != nil {
		return nil
	}
	var items []map[string]any
	for _, v := range vals {
		if s, ok := v.(string); ok {
			if trimmed := strings.TrimSpace(s); trimmed != "" {
				items = append(items, map[string]any{key: trimmed})
			}
		}
	}
	return items
}

func parseDeadline(v any) (time.Time, bool) {
	s, ok := v.(string)
	if !ok || strings.TrimSpace(s) == "" {
		return time.Time{}, false
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.UTC(), true
	}
	if t, err := time.Parse("2006-01-02T15:04:05.999999-07:00", s); err == nil {
		return t.UTC(), true
	}
	return time.Time{}, false
}

func syncProviderResult(cfg *provider.ResolvedProviderConfig, method, submitURL string, submitRes map[string]any, diag *diagnostics.UnitDiagnostics) ([]map[string]any, string, error) {
	items := imageItemsFromResult(submitRes, cfg)
	if len(items) == 0 {
		if diag != nil {
			diag.SetCode("result_extraction_failed")
			diag.RecordHTTP("result", method, submitURL, nil, submitRes, cfg.Result.ImagesPath, "", nil)
		}
		return nil, "", &UpstreamAPIError{Message: fmt.Sprintf("Provider result did not include any images at %s", cfg.Result.ImagesPath)}
	}
	return items, fmt.Sprintf("%s result: %d image(s)", asyncProviderLabel, len(items)), nil
}

func newHexUUID32() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return hex.EncodeToString(b[:])
}

func copyMap(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// RunAsyncProvider executes one mapped sync or async_json provider task with durable recovery checkpoints.
func (s *Service) RunAsyncProvider(
	ctx context.Context,
	apiURL, apiKey string,
	providerConfigRaw any,
	payload *generation.GenerateRequest,
	socks5Proxy string,
	promptGuard bool,
	edit *EditUploads,
	hooks ExecutionHooks,
) ([]map[string]any, string, error) {
	cfg, err := loadProviderConfigForUpstream(providerConfigRaw)
	if err != nil {
		return nil, "", err
	}
	diag := hooks.Diagnostics
	if diag != nil {
		diag.AddSecrets(apiKey, socks5Proxy)
	}
	isEdit := edit != nil
	var sc submitTransport
	if isEdit {
		if cfg.EditSubmit == nil {
			return nil, "", &UpstreamAPIError{
				Message: "Provider mapping does not declare image edit support; add an edit_submit section to provider_config",
			}
		}
		path := cfg.EditSubmit.Path
		if path == "" {
			path = cfg.Submit.Path
		}
		sc = submitTransport{
			path: path, method: cfg.EditSubmit.Method, query: cfg.EditSubmit.Query,
			body: cfg.EditSubmit.Body, bodyFormat: cfg.EditSubmit.BodyFormat,
			idempotencyHeader: cfg.Submit.IdempotencyHeader,
			filesImages:       cfg.EditSubmit.FilesImages, filesMask: cfg.EditSubmit.FilesMask, filesMarkup: cfg.EditSubmit.FilesMarkup,
		}
	} else {
		sc = submitTransport{
			path: cfg.Submit.Path, method: cfg.Submit.Method, query: cfg.Submit.Query,
			body: cfg.Submit.Body, bodyFormat: cfg.Submit.BodyFormat,
			idempotencyHeader: cfg.Submit.IdempotencyHeader,
		}
	}

	client, err := s.pool.Get(httpx.TimeoutUpstream, socks5Proxy, true)
	if err != nil {
		return nil, "", &UpstreamAPIError{Message: err.Error(), Err: err}
	}

	stateAPIURL := strings.TrimRight(apiURL, "/")
	remoteState := copyMap(hooks.AsyncRemote)
	phase, _ := remoteState["phase"].(string)
	if oldURL, ok := remoteState["api_url"].(string); ok && oldURL != "" && !secrets.SameOrigin(apiURL, oldURL) {
		return nil, "", &UpstreamAPIError{
			Message: "Provider checkpoint origin differs from the current preset; start a new task",
		}
	}
	if phase == "submitted" {
		if oldURL, ok := remoteState["api_url"].(string); ok && oldURL != "" {
			stateAPIURL = strings.TrimRight(oldURL, "/")
		}
	}
	headers, err := s.authHeaders(cfg, apiKey, "", true)
	if err != nil {
		return nil, "", &UpstreamAPIError{Message: err.Error(), Err: err}
	}

	var task *remoteTask
	if phase == "submitted" {
		if cfg.Poll == nil {
			return nil, "", &UpstreamAPIError{Message: "Invalid provider_config (poll): missing poll config for submitted task"}
		}
		tid, _ := remoteState["task_id"].(string)
		sRaw, _ := remoteState["status_url"].(string)
		sURL, _, err := s.validatedFollowupURL(ctx, sRaw, stateAPIURL, "status", apiKey, socks5Proxy)
		if err != nil {
			return nil, "", err
		}
		var rURL, cURL string
		if rr, ok := remoteState["result_url"].(string); ok && rr != "" {
			rURL, _, err = s.validatedFollowupURL(ctx, rr, stateAPIURL, "result", apiKey, socks5Proxy)
			if err != nil {
				return nil, "", err
			}
		}
		if cr, ok := remoteState["cancel_url"].(string); ok && cr != "" && cfg.Cancel != nil {
			cURL, _, _ = s.validatedFollowupURL(ctx, cr, stateAPIURL, "cancel", apiKey, socks5Proxy)
		}
		dl, ok := parseDeadline(remoteState["deadline_at"])
		if !ok {
			dl = time.Now().UTC().Add(time.Duration(cfg.Poll.TimeoutSeconds) * time.Second)
		}
		if hooks.Progress != nil {
			hooks.Progress("polling_provider", "Resuming provider task recovery")
		}
		task = &remoteTask{taskID: tid, statusURL: sURL, resultURL: rURL, cancelURL: cURL, deadline: dl}
	} else {
		// Submitting phase
		idempKey, _ := remoteState["idempotency_key"].(string)
		if phase == "submitting" {
			if sc.idempotencyHeader == "" || idempKey == "" {
				return nil, "", &UpstreamAPIError{
					Message: "Provider submit result is unknown and the mapping has no idempotency key for this task; automatic resubmission is not attempted",
				}
			}
		} else {
			if sc.idempotencyHeader != "" {
				idempKey = newHexUUID32()
			}
			orig, _ := secrets.CanonicalOrigin(stateAPIURL)
			op := "generation"
			if isEdit {
				op = "edit"
			}
			remoteState = map[string]any{
				"phase":           "submitting",
				"mode":            cfg.Mode,
				"operation":       op,
				"api_url":         stateAPIURL,
				"origin":          orig,
				"provider_config": cfg.Snapshot,
				"submitted_at":    utils.UTCNow(time.Now().UTC()),
			}
			if idempKey != "" {
				remoteState["idempotency_key"] = idempKey
			}
		}
		if hooks.Checkpoint != nil {
			if cerr := hooks.Checkpoint(ctx, copyMap(remoteState)); cerr != nil {
				return nil, "", cerr
			}
		}

		vars := BuildTemplateVariables(payload, promptGuard)
		allowed := providermapping.TemplateVariables
		if isEdit {
			allowed = provider.EditTemplateVariables
			for k, v := range edit.InlineVariables {
				vars[k] = v
			}
		}
		body, rerr := providermapping.RenderTemplate(sc.body, vars, allowed)
		if rerr != nil {
			if diag != nil {
				diag.SetCode("request_template_invalid")
				diag.RecordEvent("submit", "Cannot build provider request", "", rerr.Error(), nil, nil)
			}
			return nil, "", &UpstreamAPIError{Message: fmt.Sprintf("Cannot build provider request: %v", rerr), Err: rerr}
		}
		subPath, perr := RenderSubmitPath(sc.path, payload.Model)
		if perr != nil {
			return nil, "", perr
		}
		logicalSubURL, err := AppendQuery(stateAPIURL+subPath, sc.query, vars, allowed)
		if err != nil {
			return nil, "", err
		}
		targetSubURL, err := s.validatedProviderURL(ctx, logicalSubURL, apiKey, socks5Proxy)
		if err != nil {
			return nil, "", err
		}

		if hooks.Progress != nil {
			hooks.Progress("submitting_provider_task", "Submitting task to provider")
		}
		reqHeaders, err := s.authHeaders(cfg, apiKey, idempKey, sc.bodyFormat == "json")
		if err != nil {
			return nil, "", err
		}
		submitRes, submitStatus, serr := s.submitProviderRequest(ctx, client, sc, targetSubURL, reqHeaders, body, edit, apiKey, socks5Proxy)
		if serr != nil {
			if errors.Is(serr, context.Canceled) {
				return nil, "", serr
			}
			var apiErr *UpstreamAPIError
			if errors.As(serr, &apiErr) && submitStatus > 0 {
				if diag != nil {
					m := sc.method
					if sc.bodyFormat == "multipart" {
						m = http.MethodPost
					}
					diag.RecordHTTP("submit", m, logicalSubURL, &submitStatus, nil, "", apiErr.Error(), nil)
				}
				return nil, "", serr
			}
			if diag != nil {
				diag.SetCode("submit_unknown")
				diag.RecordEvent("submit", "Provider submit request failed without a response; the task is not resubmitted automatically", "", serr.Error(), nil, nil)
			}
			return nil, "", &UpstreamAPIError{
				Message: "Provider submit request failed without a response; no automatic resubmission was attempted",
				Err:     serr,
			}
		}
		if diag != nil {
			m := sc.method
			if sc.bodyFormat == "multipart" {
				m = http.MethodPost
			}
			diag.RecordHTTP("submit", m, logicalSubURL, &submitStatus, submitRes, "", "", nil)
		}

		if cfg.Mode == "sync" {
			return syncProviderResult(cfg, sc.method, logicalSubURL, submitRes, diag)
		}

		tid := selectString(submitRes, cfg.Poll.TaskIDPath)
		if cfg.Poll.TaskIDPath != nil && *cfg.Poll.TaskIDPath != "" && tid == "" {
			if diag != nil {
				diag.SetCode("task_id_missing")
				diag.RecordEvent("submit", fmt.Sprintf("Provider response did not include a task id at %s", *cfg.Poll.TaskIDPath), *cfg.Poll.TaskIDPath, "task id missing", nil, nil)
			}
			return nil, "", &UpstreamAPIError{Message: fmt.Sprintf("Provider response did not include a task id at %s", *cfg.Poll.TaskIDPath)}
		}
		statusURL, tid, err := s.resolveStatusURL(ctx, cfg, submitRes, tid, stateAPIURL, apiKey, socks5Proxy)
		if err != nil {
			if diag != nil {
				code := "status_url_missing"
				mp := ""
				if cfg.Poll.TaskIDPath != nil && *cfg.Poll.TaskIDPath != "" {
					code = "task_id_missing"
					mp = *cfg.Poll.TaskIDPath
				} else if cfg.Poll.URLPath != nil {
					mp = *cfg.Poll.URLPath
				}
				diag.SetCode(code)
				diag.RecordEvent("submit", err.Error(), mp, err.Error(), nil, nil)
			}
			return nil, "", err
		}
		resURL, err := s.resolveMappedURL(ctx, cfg.Result.URLPath, cfg.Result.TaskIDPath, cfg.Result.URLTemplate, "result", []map[string]any{submitRes}, tid, stateAPIURL, false, apiKey, socks5Proxy)
		if err != nil {
			if diag != nil {
				mp := ""
				if cfg.Result.URLPath != nil {
					mp = *cfg.Result.URLPath
				} else if cfg.Result.TaskIDPath != nil {
					mp = *cfg.Result.TaskIDPath
				}
				diag.RecordEvent("submit", "Provider result URL was rejected", mp, err.Error(), nil, nil)
			}
			return nil, "", err
		}
		var canURL string
		if cfg.Cancel != nil {
			var cerr error
			canURL, cerr = s.resolveMappedURL(ctx, cfg.Cancel.URLPath, cfg.Cancel.TaskIDPath, cfg.Cancel.URLTemplate, "cancel", []map[string]any{submitRes}, tid, stateAPIURL, false, apiKey, socks5Proxy)
			if cerr != nil && diag != nil {
				mp := ""
				if cfg.Cancel.URLPath != nil {
					mp = *cfg.Cancel.URLPath
				} else if cfg.Cancel.TaskIDPath != nil {
					mp = *cfg.Cancel.TaskIDPath
				}
				diag.RecordEvent("submit", "Provider cancel URL was rejected; cancel will be skipped", mp, cerr.Error(), nil, nil)
			}
		}

		dl := time.Now().UTC().Add(time.Duration(cfg.Poll.TimeoutSeconds) * time.Second)
		task = &remoteTask{
			taskID:       tid,
			statusURL:    statusURL,
			resultURL:    resURL,
			cancelURL:    canURL,
			deadline:     dl,
			submitResult: submitRes,
		}
		if hooks.Checkpoint != nil {
			orig, _ := secrets.CanonicalOrigin(stateAPIURL)
			cp := copyMap(remoteState)
			cp["phase"] = "submitted"
			cp["api_url"] = stateAPIURL
			cp["origin"] = orig
			cp["provider_config"] = cfg.Snapshot
			cp["deadline_at"] = dl.Format(time.RFC3339Nano)
			cp["task_id"] = nullIfEmpty(tid)
			cp["status_url"] = statusURL
			cp["result_url"] = nullIfEmpty(resURL)
			cp["cancel_url"] = nullIfEmpty(canURL)
			if cerr := hooks.Checkpoint(ctx, cp); cerr != nil {
				return nil, "", cerr
			}
		}
	}

	pollResult, err := s.pollUntilDone(ctx, cfg, task, client, headers, hooks, apiKey, socks5Proxy)
	if err != nil {
		var tErr *pollTimeoutError
		if errors.As(err, &tErr) {
			if diag != nil {
				diag.SetCode("poll_timeout")
			}
			s.cancelRemote(cfg, client, task.cancelURL, headers, apiKey, socks5Proxy)
			return nil, "", &UpstreamAPIError{Message: fmt.Sprintf("Provider task did not finish within %d seconds", cfg.Poll.TimeoutSeconds)}
		}
		if ctx.Err() != nil && errors.Is(err, context.Canceled) {
			allowCancel := true
			if hooks.ShouldCancelRemote != nil {
				cctx, ccancel := context.WithTimeout(context.Background(), 5*time.Second)
				allowCancel = hooks.ShouldCancelRemote(cctx)
				ccancel()
			}
			if allowCancel {
				s.cancelRemote(cfg, client, task.cancelURL, headers, apiKey, socks5Proxy)
			}
		}
		return nil, "", err
	}

	// Fetch results
	var source any = pollResult
	resultURL := task.resultURL
	if resultURL == "" {
		resultURL, err = s.resolveMappedURL(ctx, cfg.Result.URLPath, cfg.Result.TaskIDPath, cfg.Result.URLTemplate, "result", []map[string]any{task.submitResult, pollResult}, task.taskID, stateAPIURL, true, apiKey, socks5Proxy)
		if err != nil {
			if diag != nil {
				diag.SetCode("result_url_missing")
				mp := ""
				if cfg.Result.URLPath != nil {
					mp = *cfg.Result.URLPath
				} else if cfg.Result.TaskIDPath != nil {
					mp = *cfg.Result.TaskIDPath
				}
				diag.RecordEvent("result", err.Error(), mp, err.Error(), nil, nil)
			}
			return nil, "", err
		}
	}
	if resultURL != "" {
		if hooks.Progress != nil {
			hooks.Progress("fetching_provider_result", "Fetching provider result")
		}
		targetResURL, err := s.validatedProviderURL(ctx, resultURL, apiKey, socks5Proxy)
		if err != nil {
			return nil, "", err
		}
		fetched, _, err := s.requestJSON(ctx, client, http.MethodGet, targetResURL, headers, nil, s.maxJSONBytes(), apiKey, socks5Proxy)
		if err != nil {
			return nil, "", err
		}
		source = fetched
	}

	items := imageItemsFromResult(source, cfg)
	if len(items) == 0 {
		if diag != nil {
			diag.SetCode("result_extraction_failed")
			u := resultURL
			if u == "" {
				u = task.statusURL
			}
			diag.RecordHTTP("result", http.MethodGet, u, nil, source, cfg.Result.ImagesPath, "", nil)
		}
		return nil, "", &UpstreamAPIError{Message: fmt.Sprintf("Provider result did not include any images at %s", cfg.Result.ImagesPath)}
	}
	return items, fmt.Sprintf("%s result: %d image(s)", asyncProviderLabel, len(items)), nil
}

func (s *Service) pollUntilDone(
	ctx context.Context,
	cfg *provider.ResolvedProviderConfig,
	task *remoteTask,
	client *http.Client,
	headers http.Header,
	hooks ExecutionHooks,
	secretVals ...string,
) (map[string]any, error) {
	pollMethod := cfg.Poll.Method
	if pollMethod == "" {
		pollMethod = http.MethodGet
	}
	delay := time.Duration(cfg.Poll.IntervalSeconds * float64(time.Second))
	baseInterval := delay
	pollCount := 0
	lastStatus := ""
	diag := hooks.Diagnostics

	// The status URL is immutable for this task's lifetime: validate it once
	// before polling instead of resolving DNS on every tick. The transport's
	// dial layer still blocks private/internal IPs on every connection, so
	// DNS-rebinding protection is unchanged.
	targetStatusURL, err := s.validatedProviderURL(ctx, task.statusURL, secretVals...)
	if err != nil {
		return nil, err
	}

	for {
		remaining := time.Until(task.deadline)
		if remaining <= 0 {
			return nil, &pollTimeoutError{}
		}
		pollCtx, pcancel := context.WithTimeout(ctx, remaining)
		pollRes, pollStatus, perr := s.pollJSON(pollCtx, client, pollMethod, targetStatusURL, headers, secretVals...)
		pcancel()

		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if perr != nil {
			var rErr *retryablePollError
			var hErr *pollHTTPError
			if errors.As(perr, &rErr) {
				if diag != nil {
					st := rErr.status
					diag.RecordHTTP("poll", pollMethod, task.statusURL, &st, nil, "", rErr.Error(), map[string]any{"retryable": true})
				}
			} else if errors.As(perr, &hErr) {
				if diag != nil {
					st := hErr.status
					diag.RecordHTTP("poll", pollMethod, task.statusURL, &st, nil, "", hErr.Error(), nil)
				}
				return nil, hErr.err
			} else {
				if diag != nil {
					diag.RecordEvent("poll", "Provider poll request failed", "", perr.Error(), nil, nil)
				}
			}
		} else {
			pollCount++
			rawSt, _ := providermapping.SelectFirst(pollRes, cfg.Poll.StatusPath)
			stStr := ""
			if rawSt != nil {
				stStr = fmt.Sprint(rawSt)
			}
			if diag != nil && (pollCount == 1 || stStr != lastStatus) {
				diag.RecordHTTP("poll", pollMethod, task.statusURL, &pollStatus, pollRes, "", "", map[string]any{"status": stStr, "poll_count": pollCount})
			}
			lastStatus = stStr
			for _, d := range cfg.Poll.Done {
				if stStr == d {
					return pollRes, nil
				}
			}
			for _, f := range cfg.Poll.Failed {
				if stStr == f {
					if diag != nil {
						diag.SetCode("provider_task_failed")
					}
					return nil, &UpstreamAPIError{Message: redaction.RedactSensitiveText(fmt.Sprintf("Provider task failed with status %s", stStr), secretVals...)}
				}
			}
			if hooks.Progress != nil {
				label := stStr
				if label == "" {
					label = "unknown"
				}
				hooks.Progress("polling_provider", "Provider task status: "+label)
			}
		}

		if !time.Now().UTC().Before(task.deadline) {
			return nil, &pollTimeoutError{}
		}
		if perr != nil && hooks.Progress != nil {
			hooks.Progress("polling_provider", "Provider poll request failed; retrying")
		}
		sleepDur := minDuration(delay, time.Until(task.deadline))
		if sleepDur > 0 {
			timer := time.NewTimer(sleepDur)
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil, ctx.Err()
			case <-timer.C:
			}
		}
		maxDelay := maxPollDelay
		if baseInterval > maxDelay {
			maxDelay = baseInterval
		}
		nextDelay := time.Duration(float64(delay) * 1.25)
		if nextDelay > maxDelay {
			nextDelay = maxDelay
		}
		delay = nextDelay
	}
}

func minDuration(a, b time.Duration) time.Duration {
	if a < b {
		return a
	}
	return b
}

func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}
