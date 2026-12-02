package provider

import (
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/providermapping"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/validate"
)

// ResolvedSubmit mirrors backend/app/schemas/provider/v2.py:ResolvedSubmit.
type ResolvedSubmit struct {
	Path              string
	Body              map[string]any
	IdempotencyHeader string
	Method            string
	Query             [][2]string
	BodyFormat        string
}

// ResolvedPoll mirrors backend/app/schemas/provider/resolved.py:ResolvedPoll.
type ResolvedPoll struct {
	URLPath         *string
	TaskIDPath      *string
	URLTemplate     *string
	StatusPath      string
	Done            []string
	Failed          []string
	IntervalSeconds float64
	TimeoutSeconds  int
	Method          string
	Query           [][2]string
}

// ResolvedResult mirrors backend/app/schemas/provider/resolved.py:ResolvedResult.
type ResolvedResult struct {
	URLPath     *string
	TaskIDPath  *string
	URLTemplate *string
	ImagesPath  string
	ImageKind   string
}

// ResolvedCancel mirrors backend/app/schemas/provider/resolved.py:ResolvedCancel.
type ResolvedCancel struct {
	URLPath     *string
	TaskIDPath  *string
	URLTemplate *string
	Method      string
}

// ResolvedEditSubmit mirrors backend/app/schemas/provider/resolved.py:ResolvedEditSubmit.
type ResolvedEditSubmit struct {
	Path        string
	Method      string
	Query       [][2]string
	Body        map[string]any
	BodyFormat  string
	FilesImages string
	FilesMask   string
	FilesMarkup string
}

// ProviderCapabilities mirrors backend/app/schemas/provider/resolved.py:ProviderCapabilities.
type ProviderCapabilities struct {
	Generate              bool     `json:"generate"`
	Edit                  bool     `json:"edit"`
	Mask                  bool     `json:"mask"`
	Markup                bool     `json:"markup"`
	Complexity            bool     `json:"complexity"`
	Animation             bool     `json:"animation"`
	Stream                bool     `json:"stream"`
	TransparentBackground bool     `json:"transparent_background"`
	Formats               []string `json:"formats"`
}

// DefaultCapabilities returns conservative generate-only capabilities.
func DefaultCapabilities() ProviderCapabilities {
	return ProviderCapabilities{
		Generate: true,
		Formats:  append([]string(nil), AppImageFormats...),
	}
}

// AsMap returns a map[string]any representation matching ProviderCapabilities.as_dict().
func (c ProviderCapabilities) AsMap() map[string]any {
	formats := append([]string(nil), c.Formats...)
	if formats == nil {
		formats = append([]string(nil), AppImageFormats...)
	}
	return map[string]any{
		"generate":               c.Generate,
		"edit":                   c.Edit,
		"mask":                   c.Mask,
		"markup":                 c.Markup,
		"complexity":             c.Complexity,
		"animation":              c.Animation,
		"stream":                 c.Stream,
		"transparent_background": c.TransparentBackground,
		"formats":                formats,
	}
}

// ResolvedProviderConfig mirrors backend/app/schemas/provider/resolved.py:ResolvedProviderConfig.
type ResolvedProviderConfig struct {
	Version      int
	Auth         ProviderAuth
	Submit       ResolvedSubmit
	Poll         *ResolvedPoll
	Result       ResolvedResult
	Cancel       *ResolvedCancel
	Mode         string
	EditSubmit   *ResolvedEditSubmit
	Capabilities ProviderCapabilities
	Snapshot     map[string]any
}

// ProviderCapabilitiesFromRaw returns a best-effort capability view matching Python's provider_capabilities().
func ProviderCapabilitiesFromRaw(raw any) ProviderCapabilities {
	res, err := ResolveProviderConfig(raw)
	if err != nil {
		return DefaultCapabilities()
	}
	return res.Capabilities
}

// ResolveProviderConfig validates and normalizes any v1 or v2 mapping (JSON string or object).
func ResolveProviderConfig(raw any) (*ResolvedProviderConfig, error) {
	if existing, ok := raw.(*ResolvedProviderConfig); ok && existing != nil {
		return existing, nil
	}
	var obj map[string]any
	switch v := raw.(type) {
	case string:
		decoded, err := validate.DecodeJSONObject([]byte(v))
		if err != nil {
			if !strings.HasPrefix(strings.TrimSpace(v), "{") {
				return nil, fmt.Errorf("provider_config must be a JSON object")
			}
			return nil, fmt.Errorf("provider_config is not valid JSON: %v", err)
		}
		obj = decoded
	case []byte:
		decoded, err := validate.DecodeJSONObject(v)
		if err != nil {
			return nil, fmt.Errorf("provider_config is not valid JSON: %v", err)
		}
		obj = decoded
	case map[string]any:
		obj = cloneMap(v)
	default:
		return nil, fmt.Errorf("provider_config must be a JSON object")
	}
	if obj == nil {
		return nil, fmt.Errorf("provider_config must be a JSON object")
	}

	if _, hasVersion := obj["version"]; !hasVersion {
		obj["version"] = json.Number("1")
	}
	errs := &validate.ValidationErrors{}
	version, ok := parseExactInt(obj["version"])
	if !ok || (version != 1 && version != 2) {
		errs.Add("Input should be 1 or 2", "version")
		return nil, errs
	}
	if version == 2 {
		cfg, ok := parseProviderConfigV2(obj, errs)
		if !ok || errs.HasErrors() {
			return nil, errs
		}
		return resolveV2(cfg), nil
	}
	cfg, ok := parseProviderConfigV1(obj, errs)
	if !ok || errs.HasErrors() {
		return nil, errs
	}
	return resolveV1(cfg), nil
}

func parseExactInt(v any) (int64, bool) {
	switch x := v.(type) {
	case int:
		return int64(x), true
	case int64:
		return x, true
	case float64:
		if math.Trunc(x) == x {
			return int64(x), true
		}
		return 0, false
	case json.Number:
		if i, err := strconv.ParseInt(x.String(), 10, 64); err == nil {
			return i, true
		}
		return 0, false
	default:
		return 0, false
	}
}

func parseFloatLax(v any, loc []string, errs *validate.ValidationErrors) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	case json.Number:
		f, err := strconv.ParseFloat(x.String(), 64)
		if err != nil {
			errs.Add("Input should be a valid number", loc...)
			return 0, false
		}
		return f, true
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(x), 64)
		if err != nil {
			errs.Add("Input should be a valid number, unable to parse string as a number", loc...)
			return 0, false
		}
		return f, true
	default:
		errs.Add("Input should be a valid number", loc...)
		return 0, false
	}
}

func parseStringList(v any, minLen, maxLen int, loc []string, errs *validate.ValidationErrors) ([]string, bool) {
	arr, ok := v.([]any)
	if !ok {
		if strArr, ok := v.([]string); ok {
			arr = make([]any, len(strArr))
			for i, s := range strArr {
				arr[i] = s
			}
		} else {
			errs.Add("Input should be a valid list", loc...)
			return nil, false
		}
	}
	if minLen > 0 && len(arr) < minLen {
		errs.Add(fmt.Sprintf("List should have at least %d item after validation, not %d", minLen, len(arr)), loc...)
		return nil, false
	}
	if maxLen > 0 && len(arr) > maxLen {
		errs.Add(fmt.Sprintf("List should have at most %d items after validation, not %d", maxLen, len(arr)), loc...)
		return nil, false
	}
	out := make([]string, 0, len(arr))
	for idx, item := range arr {
		s, ok := validate.AsString(item, append(append([]string{}, loc...), strconv.Itoa(idx)), errs)
		if !ok {
			return nil, false
		}
		out = append(out, s)
	}
	return out, true
}

func parseOptionalStr(obj map[string]any, key string, maxLen int, prefix []string, errs *validate.ValidationErrors) (*string, bool) {
	val, exists := obj[key]
	if !exists || val == nil {
		return nil, true
	}
	loc := append(append([]string{}, prefix...), key)
	s, ok := validate.AsString(val, loc, errs)
	if !ok {
		return nil, false
	}
	if maxLen > 0 && !validate.CheckStringBounds(s, 0, maxLen, nil, loc, errs) {
		return nil, false
	}
	return &s, true
}

func parseAuth(raw any, loc []string, errs *validate.ValidationErrors) (ProviderAuth, bool) {
	auth := ProviderAuth{Header: "Authorization", Scheme: "Bearer"}
	if raw == nil {
		return auth, true
	}
	obj, ok := raw.(map[string]any)
	if !ok {
		errs.Add("Input should be a valid dictionary", loc...)
		return auth, false
	}
	allowed := map[string]struct{}{"header": {}, "scheme": {}}
	validate.CheckAllowedFields(obj, allowed, loc, errs)
	if v, ok := obj["header"]; ok {
		s, ok := validate.AsString(v, append(loc, "header"), errs)
		if ok && validate.CheckLiteral(s, []string{"Authorization", "X-API-Key"}, append(loc, "header"), errs) {
			auth.Header = s
		}
	}
	if v, ok := obj["scheme"]; ok {
		s, ok := validate.AsString(v, append(loc, "scheme"), errs)
		if ok && validate.CheckLiteral(s, []string{"Bearer", "Key", "Token", ""}, append(loc, "scheme"), errs) {
			auth.Scheme = s
		}
	}
	return auth, !errs.HasErrors()
}

func parseSubmitBase(obj map[string]any, loc []string, errs *validate.ValidationErrors) (string, map[string]any, bool) {
	pathVal := ""
	if v, ok := obj["path"]; ok && v != nil {
		s, ok := validate.AsString(v, append(loc, "path"), errs)
		if ok && validate.CheckStringBounds(s, 0, 512, nil, append(loc, "path"), errs) {
			trimmed := strings.TrimSpace(s)
			plain := modelPlaceholderRe.ReplaceAllString(trimmed, "m")
			if strings.Contains(plain, "..") || strings.Contains(plain, "//") || !plainPathRe.MatchString(plain) {
				errs.Add("submit.path must be a plain path starting with '/' (letters, digits, . _ ~ - /) that may contain {{model}}", append(loc, "path")...)
			} else {
				pathVal = trimmed
			}
		}
	}
	rawBody, hasBody := obj["body"]
	if !hasBody {
		errs.Add("Field required", append(loc, "body")...)
		return pathVal, nil, false
	}
	bodyObj, ok := rawBody.(map[string]any)
	if !ok {
		errs.Add("Input should be a valid dictionary", append(loc, "body")...)
		return pathVal, nil, false
	}
	if err := providermapping.ValidateTemplateShape(bodyObj); err != nil {
		errs.Add(fmt.Sprintf("submit.body: %s", err.Error()), append(loc, "body")...)
		return pathVal, nil, false
	}
	var unknown []string
	for _, name := range providermapping.ExtractTemplateVariables(bodyObj) {
		if !providermapping.TemplateVariables[name] {
			unknown = append(unknown, name)
		}
	}
	if len(unknown) > 0 {
		errs.Add(fmt.Sprintf("unknown template variables: %s", strings.Join(unknown, ", ")), loc...)
	}
	for _, name := range providermapping.ExtractTemplateVariables(pathVal) {
		if name != "model" {
			errs.Add("submit.path may only use the {{model}} variable", loc...)
			break
		}
	}
	return pathVal, bodyObj, !errs.HasErrors()
}

func parseProviderConfigV1(obj map[string]any, errs *validate.ValidationErrors) (*ProviderConfigV1, bool) {
	allowed := map[string]struct{}{
		"version": {}, "auth": {}, "submit": {}, "poll": {}, "result": {}, "cancel": {},
	}
	validate.CheckAllowedFields(obj, allowed, nil, errs)

	cfg := &ProviderConfigV1{Version: 1, Auth: ProviderAuth{Header: "Authorization", Scheme: "Bearer"}}
	if v, ok := obj["auth"]; ok {
		cfg.Auth, _ = parseAuth(v, []string{"auth"}, errs)
	}

	if rawSubmit, ok := obj["submit"]; !ok {
		errs.Add("Field required", "submit")
	} else if submitObj, ok := rawSubmit.(map[string]any); !ok {
		errs.Add("Input should be a valid dictionary", "submit")
	} else {
		validate.CheckAllowedFields(submitObj, map[string]struct{}{"path": {}, "body": {}}, []string{"submit"}, errs)
		cfg.Submit.Path, cfg.Submit.Body, _ = parseSubmitBase(submitObj, []string{"submit"}, errs)
	}

	if rawPoll, ok := obj["poll"]; !ok {
		errs.Add("Field required", "poll")
	} else if pollObj, ok := rawPoll.(map[string]any); !ok {
		errs.Add("Input should be a valid dictionary", "poll")
	} else {
		validate.CheckAllowedFields(pollObj, map[string]struct{}{
			"url_path": {}, "status_path": {}, "done": {}, "failed": {}, "interval_seconds": {}, "timeout_seconds": {},
		}, []string{"poll"}, errs)
		cfg.Poll = ProviderPollV1{IntervalSeconds: 2.0, TimeoutSeconds: 600, Failed: []string{}}
		if v, ok := pollObj["url_path"]; !ok {
			errs.Add("Field required", "poll", "url_path")
		} else if s, ok := validate.AsString(v, []string{"poll", "url_path"}, errs); ok && validate.CheckStringBounds(s, 0, 200, nil, []string{"poll", "url_path"}, errs) {
			cfg.Poll.URLPath, _ = checkPath(s, "poll.url_path", errs, "poll", "url_path")
		}
		if v, ok := pollObj["status_path"]; !ok {
			errs.Add("Field required", "poll", "status_path")
		} else if s, ok := validate.AsString(v, []string{"poll", "status_path"}, errs); ok && validate.CheckStringBounds(s, 0, 200, nil, []string{"poll", "status_path"}, errs) {
			cfg.Poll.StatusPath, _ = checkPath(s, "poll.status_path", errs, "poll", "status_path")
		}
		if v, ok := pollObj["done"]; !ok {
			errs.Add("Field required", "poll", "done")
		} else {
			cfg.Poll.Done, _ = parseStringList(v, 1, 16, []string{"poll", "done"}, errs)
		}
		if v, ok := pollObj["failed"]; ok && v != nil {
			cfg.Poll.Failed, _ = parseStringList(v, 0, 16, []string{"poll", "failed"}, errs)
		}
		if v, ok := pollObj["interval_seconds"]; ok && v != nil {
			if f, ok := parseFloatLax(v, []string{"poll", "interval_seconds"}, errs); ok {
				if f < 0.5 {
					errs.Add("Input should be greater than or equal to 0.5", "poll", "interval_seconds")
				} else if f > 30 {
					errs.Add("Input should be less than or equal to 30", "poll", "interval_seconds")
				} else {
					cfg.Poll.IntervalSeconds = f
				}
			}
		}
		if v, ok := pollObj["timeout_seconds"]; ok && v != nil {
			if t, ok := validate.AsIntLax(v, []string{"poll", "timeout_seconds"}, errs); ok && validate.CheckIntBounds(t, 10, 3600, true, true, []string{"poll", "timeout_seconds"}, errs) {
				cfg.Poll.TimeoutSeconds = int(t)
			}
		}
	}

	if rawRes, ok := obj["result"]; !ok {
		errs.Add("Field required", "result")
	} else if resObj, ok := rawRes.(map[string]any); !ok {
		errs.Add("Input should be a valid dictionary", "result")
	} else {
		validate.CheckAllowedFields(resObj, map[string]struct{}{
			"url_path": {}, "images_path": {}, "image_kind": {},
		}, []string{"result"}, errs)
		cfg.Result = ProviderResultV1{ImageKind: "url"}
		if s, ok := parseOptionalStr(resObj, "url_path", 200, []string{"result"}, errs); ok && s != nil {
			if p, ok := checkPath(*s, "result.url_path", errs, "result", "url_path"); ok {
				cfg.Result.URLPath = &p
			}
		}
		if v, ok := resObj["images_path"]; !ok {
			errs.Add("Field required", "result", "images_path")
		} else if s, ok := validate.AsString(v, []string{"result", "images_path"}, errs); ok && validate.CheckStringBounds(s, 0, 200, nil, []string{"result", "images_path"}, errs) {
			cfg.Result.ImagesPath, _ = checkPath(s, "result.images_path", errs, "result", "images_path")
		}
		if v, ok := resObj["image_kind"]; ok && v != nil {
			if s, ok := validate.AsString(v, []string{"result", "image_kind"}, errs); ok && validate.CheckLiteral(s, []string{"url", "b64_json"}, []string{"result", "image_kind"}, errs) {
				cfg.Result.ImageKind = s
			}
		}
	}

	if rawCancel, ok := obj["cancel"]; ok && rawCancel != nil {
		if cancelObj, ok := rawCancel.(map[string]any); !ok {
			errs.Add("Input should be a valid dictionary", "cancel")
		} else {
			validate.CheckAllowedFields(cancelObj, map[string]struct{}{"url_path": {}, "method": {}}, []string{"cancel"}, errs)
			c := ProviderCancelV1{Method: "PUT"}
			if v, ok := cancelObj["url_path"]; !ok {
				errs.Add("Field required", "cancel", "url_path")
			} else if s, ok := validate.AsString(v, []string{"cancel", "url_path"}, errs); ok && validate.CheckStringBounds(s, 0, 200, nil, []string{"cancel", "url_path"}, errs) {
				c.URLPath, _ = checkPath(s, "cancel.url_path", errs, "cancel", "url_path")
			}
			if v, ok := cancelObj["method"]; ok && v != nil {
				if s, ok := validate.AsString(v, []string{"cancel", "method"}, errs); ok && validate.CheckLiteral(s, []string{"PUT", "POST", "DELETE"}, []string{"cancel", "method"}, errs) {
					c.Method = s
				}
			}
			cfg.Cancel = &c
		}
	}

	if errs.HasErrors() {
		return nil, false
	}
	checkConfigSize(cfg, "provider_config", errs)
	return cfg, !errs.HasErrors()
}

func parseProviderConfigV2(obj map[string]any, errs *validate.ValidationErrors) (*ProviderConfigV2, bool) {
	allowed := map[string]struct{}{
		"version": {}, "mode": {}, "auth": {}, "submit": {}, "poll": {},
		"result": {}, "cancel": {}, "edit_submit": {}, "capabilities": {},
	}
	validate.CheckAllowedFields(obj, allowed, nil, errs)

	cfg := &ProviderConfigV2{
		Version:      2,
		Mode:         "async",
		Auth:         ProviderAuth{Header: "Authorization", Scheme: "Bearer"},
		Capabilities: ProviderCapabilitiesV2{Stream: false},
	}
	if v, ok := obj["mode"]; ok && v != nil {
		if s, ok := validate.AsString(v, []string{"mode"}, errs); ok && validate.CheckLiteral(s, []string{"async", "sync"}, []string{"mode"}, errs) {
			cfg.Mode = s
		}
	}
	if v, ok := obj["auth"]; ok {
		cfg.Auth, _ = parseAuth(v, []string{"auth"}, errs)
	}

	if rawSubmit, ok := obj["submit"]; !ok {
		errs.Add("Field required", "submit")
	} else if submitObj, ok := rawSubmit.(map[string]any); !ok {
		errs.Add("Input should be a valid dictionary", "submit")
	} else {
		validate.CheckAllowedFields(submitObj, map[string]struct{}{
			"path": {}, "body": {}, "idempotency_header": {}, "method": {}, "query": {}, "body_format": {},
		}, []string{"submit"}, errs)
		cfg.Submit = ProviderSubmitV2{Method: "POST", Query: map[string]string{}, BodyFormat: "json"}
		cfg.Submit.Path, cfg.Submit.Body, _ = parseSubmitBase(submitObj, []string{"submit"}, errs)
		if v, ok := submitObj["idempotency_header"]; ok && v != nil {
			if s, ok := validate.AsString(v, []string{"submit", "idempotency_header"}, errs); ok && validate.CheckStringBounds(s, 0, 128, nil, []string{"submit", "idempotency_header"}, errs) {
				trimmed := strings.TrimSpace(s)
				if trimmed != "" && !httpTokenRe.MatchString(trimmed) {
					errs.Add("submit.idempotency_header must be a valid HTTP header name", "submit", "idempotency_header")
				} else if ReservedIdempotencyHeaders[strings.ToLower(trimmed)] {
					errs.Add("submit.idempotency_header cannot be an authentication or transport header", "submit", "idempotency_header")
				} else {
					cfg.Submit.IdempotencyHeader = trimmed
				}
			}
		}
		if v, ok := submitObj["method"]; ok && v != nil {
			if s, ok := validate.AsString(v, []string{"submit", "method"}, errs); ok && validate.CheckLiteral(s, []string{"GET", "POST"}, []string{"submit", "method"}, errs) {
				cfg.Submit.Method = s
			}
		}
		if v, ok := submitObj["query"]; ok && v != nil {
			if q, ok := checkQuery(v, "submit.query", providermapping.TemplateVariables, []string{"submit", "query"}, errs); ok {
				cfg.Submit.Query = q
			}
		}
		if v, ok := submitObj["body_format"]; ok && v != nil {
			if s, ok := validate.AsString(v, []string{"submit", "body_format"}, errs); ok && validate.CheckLiteral(s, []string{"json", "multipart"}, []string{"submit", "body_format"}, errs) {
				cfg.Submit.BodyFormat = s
			}
		}
		if cfg.Submit.Method == "GET" && (len(cfg.Submit.Body) > 0 || cfg.Submit.BodyFormat != "json") {
			errs.Add("submit GET requests cannot carry a body or multipart fields", "submit")
		}
	}

	if rawPoll, ok := obj["poll"]; ok && rawPoll != nil {
		if pollObj, ok := rawPoll.(map[string]any); !ok {
			errs.Add("Input should be a valid dictionary", "poll")
		} else {
			validate.CheckAllowedFields(pollObj, map[string]struct{}{
				"url_path": {}, "task_id_path": {}, "url_template": {}, "method": {}, "query": {},
				"status_path": {}, "done": {}, "failed": {}, "interval_seconds": {}, "timeout_seconds": {},
			}, []string{"poll"}, errs)
			p := ProviderPollV2{Method: "GET", Query: map[string]string{}, Failed: []string{}, IntervalSeconds: 2.0, TimeoutSeconds: 600}
			if s, ok := parseOptionalStr(pollObj, "url_path", 200, []string{"poll"}, errs); ok && s != nil {
				if v, ok := checkPath(*s, "poll.url_path", errs, "poll", "url_path"); ok {
					p.URLPath = &v
				}
			}
			if s, ok := parseOptionalStr(pollObj, "task_id_path", 200, []string{"poll"}, errs); ok && s != nil {
				if v, ok := checkPath(*s, "poll.task_id_path", errs, "poll", "task_id_path"); ok {
					p.TaskIDPath = &v
				}
			}
			if s, ok := parseOptionalStr(pollObj, "url_template", 512, []string{"poll"}, errs); ok && s != nil {
				if v, ok := checkURLTemplate(*s, "poll.url_template", errs, "poll", "url_template"); ok {
					p.URLTemplate = &v
				}
			}
			if v, ok := pollObj["method"]; ok && v != nil {
				if s, ok := validate.AsString(v, []string{"poll", "method"}, errs); ok && validate.CheckLiteral(s, []string{"GET", "POST"}, []string{"poll", "method"}, errs) {
					p.Method = s
				}
			}
			if v, ok := pollObj["query"]; ok && v != nil {
				if q, ok := checkQuery(v, "poll.query", TaskIDVarOnly, []string{"poll", "query"}, errs); ok {
					p.Query = q
				}
			}
			if v, ok := pollObj["status_path"]; !ok {
				errs.Add("Field required", "poll", "status_path")
			} else if s, ok := validate.AsString(v, []string{"poll", "status_path"}, errs); ok && validate.CheckStringBounds(s, 0, 200, nil, []string{"poll", "status_path"}, errs) {
				p.StatusPath, _ = checkPath(s, "poll.status_path", errs, "poll", "status_path")
			}
			if v, ok := pollObj["done"]; !ok {
				errs.Add("Field required", "poll", "done")
			} else {
				p.Done, _ = parseStringList(v, 1, 16, []string{"poll", "done"}, errs)
			}
			if v, ok := pollObj["failed"]; ok && v != nil {
				p.Failed, _ = parseStringList(v, 0, 16, []string{"poll", "failed"}, errs)
			}
			if v, ok := pollObj["interval_seconds"]; ok && v != nil {
				if f, ok := parseFloatLax(v, []string{"poll", "interval_seconds"}, errs); ok {
					if f < 0.5 {
						errs.Add("Input should be greater than or equal to 0.5", "poll", "interval_seconds")
					} else if f > 30 {
						errs.Add("Input should be less than or equal to 30", "poll", "interval_seconds")
					} else {
						p.IntervalSeconds = f
					}
				}
			}
			if v, ok := pollObj["timeout_seconds"]; ok && v != nil {
				if t, ok := validate.AsIntLax(v, []string{"poll", "timeout_seconds"}, errs); ok && validate.CheckIntBounds(t, 10, 3600, true, true, []string{"poll", "timeout_seconds"}, errs) {
					p.TimeoutSeconds = int(t)
				}
			}
			if p.URLPath != nil && (p.TaskIDPath != nil || p.URLTemplate != nil) {
				errs.Add("poll may use either url_path or task_id_path with url_template, not both", "poll")
			} else if p.URLPath == nil && p.TaskIDPath == nil && p.URLTemplate == nil {
				errs.Add("poll needs url_path or task_id_path with url_template", "poll")
			} else if p.TaskIDPath != nil && p.URLTemplate == nil {
				errs.Add("poll.url_template is required when poll.task_id_path is set", "poll")
			} else if p.URLTemplate != nil && p.TaskIDPath == nil {
				errs.Add("poll.task_id_path is required when poll.url_template is set", "poll")
			}
			cfg.Poll = &p
		}
	}

	if rawRes, ok := obj["result"]; !ok {
		errs.Add("Field required", "result")
	} else if resObj, ok := rawRes.(map[string]any); !ok {
		errs.Add("Input should be a valid dictionary", "result")
	} else {
		validate.CheckAllowedFields(resObj, map[string]struct{}{
			"url_path": {}, "task_id_path": {}, "url_template": {}, "images_path": {}, "image_kind": {},
		}, []string{"result"}, errs)
		r := ProviderResultV2{ImageKind: "url"}
		if s, ok := parseOptionalStr(resObj, "url_path", 200, []string{"result"}, errs); ok && s != nil {
			if v, ok := checkPath(*s, "result.url_path", errs, "result", "url_path"); ok {
				r.URLPath = &v
			}
		}
		if s, ok := parseOptionalStr(resObj, "task_id_path", 200, []string{"result"}, errs); ok && s != nil {
			if v, ok := checkPath(*s, "result.task_id_path", errs, "result", "task_id_path"); ok {
				r.TaskIDPath = &v
			}
		}
		if s, ok := parseOptionalStr(resObj, "url_template", 512, []string{"result"}, errs); ok && s != nil {
			if v, ok := checkURLTemplate(*s, "result.url_template", errs, "result", "url_template"); ok {
				r.URLTemplate = &v
			}
		}
		if v, ok := resObj["images_path"]; !ok {
			errs.Add("Field required", "result", "images_path")
		} else if s, ok := validate.AsString(v, []string{"result", "images_path"}, errs); ok && validate.CheckStringBounds(s, 0, 200, nil, []string{"result", "images_path"}, errs) {
			r.ImagesPath, _ = checkPath(s, "result.images_path", errs, "result", "images_path")
		}
		if v, ok := resObj["image_kind"]; ok && v != nil {
			if s, ok := validate.AsString(v, []string{"result", "image_kind"}, errs); ok && validate.CheckLiteral(s, []string{"url", "b64_json"}, []string{"result", "image_kind"}, errs) {
				r.ImageKind = s
			}
		}
		if r.URLPath != nil && (r.TaskIDPath != nil || r.URLTemplate != nil) {
			errs.Add("result may use either url_path or task_id_path with url_template, not both", "result")
		} else if r.TaskIDPath != nil && r.URLTemplate == nil {
			errs.Add("result.url_template is required when result.task_id_path is set", "result")
		} else if r.URLTemplate != nil && r.TaskIDPath == nil {
			errs.Add("result.task_id_path is required when result.url_template is set", "result")
		}
		cfg.Result = r
	}

	if rawCancel, ok := obj["cancel"]; ok && rawCancel != nil {
		if cancelObj, ok := rawCancel.(map[string]any); !ok {
			errs.Add("Input should be a valid dictionary", "cancel")
		} else {
			validate.CheckAllowedFields(cancelObj, map[string]struct{}{
				"url_path": {}, "task_id_path": {}, "url_template": {}, "method": {},
			}, []string{"cancel"}, errs)
			c := ProviderCancelV2{Method: "PUT"}
			if s, ok := parseOptionalStr(cancelObj, "url_path", 200, []string{"cancel"}, errs); ok && s != nil {
				if v, ok := checkPath(*s, "cancel.url_path", errs, "cancel", "url_path"); ok {
					c.URLPath = &v
				}
			}
			if s, ok := parseOptionalStr(cancelObj, "task_id_path", 200, []string{"cancel"}, errs); ok && s != nil {
				if v, ok := checkPath(*s, "cancel.task_id_path", errs, "cancel", "task_id_path"); ok {
					c.TaskIDPath = &v
				}
			}
			if s, ok := parseOptionalStr(cancelObj, "url_template", 512, []string{"cancel"}, errs); ok && s != nil {
				if v, ok := checkURLTemplate(*s, "cancel.url_template", errs, "cancel", "url_template"); ok {
					c.URLTemplate = &v
				}
			}
			if v, ok := cancelObj["method"]; ok && v != nil {
				if s, ok := validate.AsString(v, []string{"cancel", "method"}, errs); ok && validate.CheckLiteral(s, []string{"PUT", "POST", "DELETE"}, []string{"cancel", "method"}, errs) {
					c.Method = s
				}
			}
			hasDirect := c.URLPath != nil
			hasTemplate := c.TaskIDPath != nil || c.URLTemplate != nil
			if hasDirect == hasTemplate {
				errs.Add("cancel needs either url_path or task_id_path with url_template", "cancel")
			} else if c.TaskIDPath != nil && c.URLTemplate == nil {
				errs.Add("cancel.url_template is required when cancel.task_id_path is set", "cancel")
			} else if c.URLTemplate != nil && c.TaskIDPath == nil {
				errs.Add("cancel.task_id_path is required when cancel.url_template is set", "cancel")
			}
			cfg.Cancel = &c
		}
	}

	if rawEdit, ok := obj["edit_submit"]; ok && rawEdit != nil {
		if editObj, ok := rawEdit.(map[string]any); !ok {
			errs.Add("Input should be a valid dictionary", "edit_submit")
		} else {
			validate.CheckAllowedFields(editObj, map[string]struct{}{
				"path": {}, "method": {}, "query": {}, "body": {}, "body_format": {}, "files": {},
			}, []string{"edit_submit"}, errs)
			e := ProviderEditSubmitV2{
				Method:     "POST",
				Query:      map[string]string{},
				Body:       map[string]any{},
				BodyFormat: "multipart",
			}
			if v, ok := editObj["path"]; ok && v != nil {
				if s, ok := validate.AsString(v, []string{"edit_submit", "path"}, errs); ok && validate.CheckStringBounds(s, 0, 512, nil, []string{"edit_submit", "path"}, errs) {
					trimmed := strings.TrimSpace(s)
					if trimmed != "" {
						plain := modelPlaceholderRe.ReplaceAllString(trimmed, "m")
						if strings.Contains(plain, "..") || strings.Contains(plain, "//") || !strings.HasPrefix(plain, "/") || !plainPathRe.MatchString(plain) {
							errs.Add("edit_submit.path must be a plain path starting with '/' that may contain {{model}}", "edit_submit", "path")
						} else {
							e.Path = trimmed
						}
					}
				}
			}
			if v, ok := editObj["method"]; ok && v != nil {
				if s, ok := validate.AsString(v, []string{"edit_submit", "method"}, errs); ok && validate.CheckLiteral(s, []string{"GET", "POST"}, []string{"edit_submit", "method"}, errs) {
					e.Method = s
				}
			}
			if v, ok := editObj["query"]; ok && v != nil {
				if q, ok := checkQuery(v, "edit_submit.query", providermapping.TemplateVariables, []string{"edit_submit", "query"}, errs); ok {
					e.Query = q
				}
			}
			if v, ok := editObj["body"]; ok && v != nil {
				if b, ok := v.(map[string]any); !ok {
					errs.Add("Input should be a valid dictionary", "edit_submit", "body")
				} else if err := providermapping.ValidateTemplateShape(b); err != nil {
					errs.Add(fmt.Sprintf("edit_submit.body: %s", err.Error()), "edit_submit", "body")
				} else {
					e.Body = b
				}
			}
			if v, ok := editObj["body_format"]; ok && v != nil {
				if s, ok := validate.AsString(v, []string{"edit_submit", "body_format"}, errs); ok && validate.CheckLiteral(s, []string{"json", "multipart"}, []string{"edit_submit", "body_format"}, errs) {
					e.BodyFormat = s
				}
			}
			if v, ok := editObj["files"]; ok && v != nil {
				if fObj, ok := v.(map[string]any); !ok {
					errs.Add("Input should be a valid dictionary", "edit_submit", "files")
				} else {
					validate.CheckAllowedFields(fObj, map[string]struct{}{"images": {}, "mask": {}, "markup": {}}, []string{"edit_submit", "files"}, errs)
					if iv, ok := fObj["images"]; ok && iv != nil {
						if s, ok := validate.AsString(iv, []string{"edit_submit", "files", "images"}, errs); ok && validate.CheckStringBounds(s, 0, 64, nil, []string{"edit_submit", "files", "images"}, errs) {
							tr := strings.TrimSpace(s)
							if tr != "" && !formFieldRe.MatchString(tr) {
								errs.Add("edit_submit.files.images must be a form field name (letters, digits, . _ -)", "edit_submit", "files", "images")
							} else {
								e.Files.Images = tr
							}
						}
					}
					for _, key := range []string{"mask", "markup"} {
						if mv, ok := fObj[key]; ok && mv != nil {
							if s, ok := validate.AsString(mv, []string{"edit_submit", "files", key}, errs); ok && validate.CheckStringBounds(s, 0, 64, nil, []string{"edit_submit", "files", key}, errs) {
								tr := strings.TrimSpace(s)
								if tr != "" && !formFieldRe.MatchString(tr) {
									errs.Add("edit_submit.files.mask must be a form field name (letters, digits, . _ -)", "edit_submit", "files", key)
								} else if key == "mask" {
									e.Files.Mask = tr
								} else {
									e.Files.Markup = tr
								}
							}
						}
					}
				}
			}
			if !errs.HasErrors() {
				varSet := make(map[string]bool)
				for _, name := range providermapping.ExtractTemplateVariables(e.Body) {
					varSet[name] = true
				}
				for _, name := range providermapping.ExtractTemplateVariables(e.Query) {
					varSet[name] = true
				}
				var unknown []string
				for name := range varSet {
					if !EditTemplateVariables[name] {
						unknown = append(unknown, name)
					}
				}
				sort.Strings(unknown)
				if len(unknown) > 0 {
					errs.Add(fmt.Sprintf("edit_submit unknown template variables: %s", strings.Join(unknown, ", ")), "edit_submit")
				}
				if e.Method == "GET" && (len(e.Body) > 0 || e.BodyFormat != "json") {
					errs.Add("edit_submit GET requests cannot carry a body or multipart fields", "edit_submit")
				}
				if e.BodyFormat == "multipart" {
					if e.Files.Images == "" {
						errs.Add("edit_submit.files.images is required for multipart edits so reference images are never silently dropped", "edit_submit")
					}
					if varSet["reference_images"] || varSet["mask"] || varSet["markup"] {
						errs.Add("edit_submit.body cannot use {{reference_images}} or {{mask}} with multipart bodies; files carry the images instead", "edit_submit")
					}
				} else if e.BodyFormat == "json" {
					if !varSet["reference_images"] {
						errs.Add("edit_submit.body must use {{reference_images}} for JSON edits so reference images are never silently dropped", "edit_submit")
					}
				}
			}
			cfg.EditSubmit = &e
		}
	}

	if rawCap, ok := obj["capabilities"]; ok && rawCap != nil {
		if capObj, ok := rawCap.(map[string]any); !ok {
			errs.Add("Input should be a valid dictionary", "capabilities")
		} else {
			validate.CheckAllowedFields(capObj, map[string]struct{}{
				"stream": {}, "transparent_background": {}, "formats": {},
			}, []string{"capabilities"}, errs)
			if sv, ok := capObj["stream"]; ok && sv != nil {
				if b, ok := validate.AsBoolLax(sv, []string{"capabilities", "stream"}, errs); ok && b {
					errs.Add("Input should be False", "capabilities", "stream")
				}
			}
			if tv, ok := capObj["transparent_background"]; ok && tv != nil {
				if b, ok := validate.AsBoolLax(tv, []string{"capabilities", "transparent_background"}, errs); ok {
					cfg.Capabilities.TransparentBackground = &b
				}
			}
			if fv, ok := capObj["formats"]; ok && fv != nil {
				if fmts, ok := parseStringList(fv, 0, 0, []string{"capabilities", "formats"}, errs); ok {
					if len(fmts) == 0 {
						errs.Add("capabilities.formats must not be empty; use null for every format", "capabilities", "formats")
					} else {
						seen := make(map[string]bool, len(fmts))
						for i, f := range fmts {
							if !validate.CheckLiteral(f, AllImageFormats, []string{"capabilities", "formats", strconv.Itoa(i)}, errs) {
								break
							}
							if seen[f] {
								errs.Add("capabilities.formats must not repeat a format", "capabilities", "formats")
								break
							}
							seen[f] = true
						}
						cfg.Capabilities.Formats = fmts
					}
				}
			}
		}
	}

	if cfg.Mode == "async" {
		if cfg.Poll == nil {
			errs.Add("poll is required in async mode")
		}
	} else {
		if cfg.Poll != nil {
			errs.Add("poll must be omitted in sync mode; the submit response carries the result")
		}
		if cfg.Cancel != nil {
			errs.Add("cancel is only available in async mode")
		}
		if cfg.Result.URLPath != nil || cfg.Result.TaskIDPath != nil {
			errs.Add("sync mode reads images from the submit response; result must not configure url_path or task_id_path")
		}
	}

	if errs.HasErrors() {
		return nil, false
	}
	checkConfigSize(cfg, "provider_config", errs)
	return cfg, !errs.HasErrors()
}

func resolveV1(cfg *ProviderConfigV1) *ResolvedProviderConfig {
	snap := toSnapshotMap(cfg)
	var cancel *ResolvedCancel
	if cfg.Cancel != nil {
		u := cfg.Cancel.URLPath
		cancel = &ResolvedCancel{URLPath: &u, Method: cfg.Cancel.Method}
	}
	pollURL := cfg.Poll.URLPath
	hasBG := false
	for _, v := range providermapping.ExtractTemplateVariables(cfg.Submit.Body) {
		if v == "background" {
			hasBG = true
			break
		}
	}
	caps := DefaultCapabilities()
	caps.TransparentBackground = hasBG
	return &ResolvedProviderConfig{
		Version: 1,
		Auth:    cfg.Auth,
		Submit: ResolvedSubmit{
			Path:       cfg.Submit.Path,
			Body:       cfg.Submit.Body,
			Method:     "POST",
			BodyFormat: "json",
		},
		Poll: &ResolvedPoll{
			URLPath:         &pollURL,
			StatusPath:      cfg.Poll.StatusPath,
			Done:            append([]string(nil), cfg.Poll.Done...),
			Failed:          append([]string(nil), cfg.Poll.Failed...),
			IntervalSeconds: cfg.Poll.IntervalSeconds,
			TimeoutSeconds:  cfg.Poll.TimeoutSeconds,
			Method:          "GET",
		},
		Result: ResolvedResult{
			URLPath:    cfg.Result.URLPath,
			ImagesPath: cfg.Result.ImagesPath,
			ImageKind:  cfg.Result.ImageKind,
		},
		Cancel:       cancel,
		Mode:         "async",
		Capabilities: caps,
		Snapshot:     snap,
	}
}

func resolveV2(cfg *ProviderConfigV2) *ResolvedProviderConfig {
	snap := toSnapshotMap(cfg)
	var poll *ResolvedPoll
	if cfg.Poll != nil {
		poll = &ResolvedPoll{
			URLPath:         cfg.Poll.URLPath,
			TaskIDPath:      cfg.Poll.TaskIDPath,
			URLTemplate:     cfg.Poll.URLTemplate,
			StatusPath:      cfg.Poll.StatusPath,
			Done:            append([]string(nil), cfg.Poll.Done...),
			Failed:          append([]string(nil), cfg.Poll.Failed...),
			IntervalSeconds: cfg.Poll.IntervalSeconds,
			TimeoutSeconds:  cfg.Poll.TimeoutSeconds,
			Method:          cfg.Poll.Method,
			Query:           queryPairs(cfg.Poll.Query),
		}
	}
	var editSubmit *ResolvedEditSubmit
	if cfg.EditSubmit != nil {
		editSubmit = &ResolvedEditSubmit{
			Path:        cfg.EditSubmit.Path,
			Method:      cfg.EditSubmit.Method,
			Query:       queryPairs(cfg.EditSubmit.Query),
			Body:        cfg.EditSubmit.Body,
			BodyFormat:  cfg.EditSubmit.BodyFormat,
			FilesImages: cfg.EditSubmit.Files.Images,
			FilesMask:   cfg.EditSubmit.Files.Mask,
			FilesMarkup: cfg.EditSubmit.Files.Markup,
		}
	}
	var cancel *ResolvedCancel
	if cfg.Cancel != nil {
		cancel = &ResolvedCancel{
			URLPath:     cfg.Cancel.URLPath,
			TaskIDPath:  cfg.Cancel.TaskIDPath,
			URLTemplate: cfg.Cancel.URLTemplate,
			Method:      cfg.Cancel.Method,
		}
	}
	return &ResolvedProviderConfig{
		Version: 2,
		Auth:    cfg.Auth,
		Submit: ResolvedSubmit{
			Path:              cfg.Submit.Path,
			Body:              cfg.Submit.Body,
			IdempotencyHeader: cfg.Submit.IdempotencyHeader,
			Method:            cfg.Submit.Method,
			Query:             queryPairs(cfg.Submit.Query),
			BodyFormat:        cfg.Submit.BodyFormat,
		},
		Poll: poll,
		Result: ResolvedResult{
			URLPath:     cfg.Result.URLPath,
			TaskIDPath:  cfg.Result.TaskIDPath,
			URLTemplate: cfg.Result.URLTemplate,
			ImagesPath:  cfg.Result.ImagesPath,
			ImageKind:   cfg.Result.ImageKind,
		},
		Cancel:       cancel,
		Mode:         cfg.Mode,
		EditSubmit:   editSubmit,
		Capabilities: capabilitiesFromV2(cfg),
		Snapshot:     snap,
	}
}

func capabilitiesFromV2(cfg *ProviderConfigV2) ProviderCapabilities {
	edit := cfg.EditSubmit != nil
	hasVar := func(node any, name string) bool {
		for _, v := range providermapping.ExtractTemplateVariables(node) {
			if v == name {
				return true
			}
		}
		return false
	}
	mask := false
	markup := false
	if edit {
		if cfg.EditSubmit.BodyFormat == "multipart" {
			mask = cfg.EditSubmit.Files.Mask != ""
			markup = cfg.EditSubmit.Files.Markup != ""
		} else {
			mask = hasVar(cfg.EditSubmit.Body, "mask")
			markup = hasVar(cfg.EditSubmit.Body, "markup")
		}
	}
	var transparent bool
	if cfg.Capabilities.TransparentBackground != nil {
		transparent = *cfg.Capabilities.TransparentBackground
	} else {
		transparent = hasVar(cfg.Submit.Body, "background") || (edit && hasVar(cfg.EditSubmit.Body, "background"))
	}
	fmts := AppImageFormats
	if len(cfg.Capabilities.Formats) > 0 {
		fmts = cfg.Capabilities.Formats
	}
	sortedFmts := append([]string(nil), fmts...)
	sort.Slice(sortedFmts, func(i, j int) bool {
		return FormatOrderIndex[sortedFmts[i]] < FormatOrderIndex[sortedFmts[j]]
	})

	vars := make(map[string]bool)
	for _, v := range providermapping.ExtractTemplateVariables(cfg.Submit.Body) {
		vars[v] = true
	}
	if edit {
		for _, v := range providermapping.ExtractTemplateVariables(cfg.EditSubmit.Body) {
			vars[v] = true
		}
	}
	return ProviderCapabilities{
		Generate:              true,
		Edit:                  edit,
		Mask:                  mask,
		Markup:                markup,
		Complexity:            vars["complexity"],
		Animation:             vars["frame_count"] && vars["frame_duration_ms"],
		Stream:                cfg.Capabilities.Stream,
		TransparentBackground: transparent,
		Formats:               sortedFmts,
	}
}

func queryPairs(m map[string]string) [][2]string {
	if len(m) == 0 {
		return nil
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([][2]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, [2]string{k, m[k]})
	}
	return out
}

func toSnapshotMap(v any) map[string]any {
	b, err := json.Marshal(v)
	if err != nil {
		return map[string]any{}
	}
	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil || out == nil {
		return map[string]any{}
	}
	return out
}

func cloneMap(src map[string]any) map[string]any {
	if src == nil {
		return nil
	}
	out := make(map[string]any, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out
}
