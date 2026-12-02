package provider

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/providermapping"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/validate"
)

const (
	MaxProviderConfigBytes = 16 * 1024
	MaxQueryParams         = 16
)

var (
	AppImageFormats  = []string{"jpeg", "png", "webp"}
	AllImageFormats  = []string{"jpeg", "png", "webp", "svg", "gif"}
	FormatOrderIndex = map[string]int{"jpeg": 0, "png": 1, "webp": 2, "svg": 3, "gif": 4}

	EditTemplateVariables = mergeVarSets(providermapping.TemplateVariables, "reference_images", "mask", "markup")
	ModelVarOnly          = map[string]bool{"model": true}
	TaskIDVarOnly         = map[string]bool{"task_id": true}

	modelPlaceholderRe  = regexp.MustCompile(`\{\{\s*model\s*\}\}`)
	taskIDPlaceholderRe = regexp.MustCompile(`\{\{\s*task_id\s*\}\}`)
	anyPlaceholderRe    = regexp.MustCompile(`\{\{`)
	httpTokenRe         = regexp.MustCompile(`^[A-Za-z0-9!#$%&'*+\-.^_` + "`" + `|~]+$`)
	plainPathRe         = regexp.MustCompile(`^(/[A-Za-z0-9._~\-/]*)?$`)
	formFieldRe         = regexp.MustCompile(`^[A-Za-z0-9._\-]{1,64}$`)
	querySafeLiteralRe  = regexp.MustCompile(`^[A-Za-z0-9\-_.~]*$`)
	splitPlaceholderRe  = regexp.MustCompile(`\{\{\s*[A-Za-z_][A-Za-z0-9_]*\s*\}\}`)

	ReservedIdempotencyHeaders = map[string]bool{
		"authorization": true, "proxy-authorization": true, "x-api-key": true, "api-key": true,
		"x-auth-token": true, "cookie": true, "set-cookie": true, "host": true,
		"content-length": true, "content-type": true, "content-encoding": true,
		"transfer-encoding": true, "connection": true, "keep-alive": true, "te": true,
		"trailer": true, "upgrade": true, "expect": true, "user-agent": true, "proxy-connection": true,
	}
)

func mergeVarSets(base map[string]bool, extra ...string) map[string]bool {
	out := make(map[string]bool, len(base)+len(extra))
	for k, v := range base {
		out[k] = v
	}
	for _, k := range extra {
		out[k] = true
	}
	return out
}

// ProviderAuth mirrors backend/app/schemas/provider/v1.py:ProviderAuth.
type ProviderAuth struct {
	Header string `json:"header"`
	Scheme string `json:"scheme"`
}

// ProviderSubmitV1 mirrors backend/app/schemas/provider/v1.py:ProviderSubmit.
type ProviderSubmitV1 struct {
	Path string         `json:"path"`
	Body map[string]any `json:"body"`
}

// ProviderPollV1 mirrors backend/app/schemas/provider/v1.py:ProviderPoll.
type ProviderPollV1 struct {
	URLPath         string   `json:"url_path"`
	StatusPath      string   `json:"status_path"`
	Done            []string `json:"done"`
	Failed          []string `json:"failed"`
	IntervalSeconds float64  `json:"interval_seconds"`
	TimeoutSeconds  int      `json:"timeout_seconds"`
}

// ProviderResultV1 mirrors backend/app/schemas/provider/v1.py:ProviderResult.
type ProviderResultV1 struct {
	URLPath    *string `json:"url_path"`
	ImagesPath string  `json:"images_path"`
	ImageKind  string  `json:"image_kind"`
}

// ProviderCancelV1 mirrors backend/app/schemas/provider/v1.py:ProviderCancel.
type ProviderCancelV1 struct {
	URLPath string `json:"url_path"`
	Method  string `json:"method"`
}

// ProviderConfigV1 mirrors backend/app/schemas/provider/v1.py:ProviderConfig.
type ProviderConfigV1 struct {
	Version int               `json:"version"`
	Auth    ProviderAuth      `json:"auth"`
	Submit  ProviderSubmitV1  `json:"submit"`
	Poll    ProviderPollV1    `json:"poll"`
	Result  ProviderResultV1  `json:"result"`
	Cancel  *ProviderCancelV1 `json:"cancel"`
}

// ProviderSubmitV2 mirrors backend/app/schemas/provider/v2.py:ProviderSubmitV2.
type ProviderSubmitV2 struct {
	Path              string            `json:"path"`
	Body              map[string]any    `json:"body"`
	IdempotencyHeader string            `json:"idempotency_header"`
	Method            string            `json:"method"`
	Query             map[string]string `json:"query"`
	BodyFormat        string            `json:"body_format"`
}

// ProviderPollV2 mirrors backend/app/schemas/provider/v2.py:ProviderPollV2.
type ProviderPollV2 struct {
	URLPath         *string           `json:"url_path"`
	TaskIDPath      *string           `json:"task_id_path"`
	URLTemplate     *string           `json:"url_template"`
	Method          string            `json:"method"`
	Query           map[string]string `json:"query"`
	StatusPath      string            `json:"status_path"`
	Done            []string          `json:"done"`
	Failed          []string          `json:"failed"`
	IntervalSeconds float64           `json:"interval_seconds"`
	TimeoutSeconds  int               `json:"timeout_seconds"`
}

// ProviderResultV2 mirrors backend/app/schemas/provider/v2.py:ProviderResultV2.
type ProviderResultV2 struct {
	URLPath     *string `json:"url_path"`
	TaskIDPath  *string `json:"task_id_path"`
	URLTemplate *string `json:"url_template"`
	ImagesPath  string  `json:"images_path"`
	ImageKind   string  `json:"image_kind"`
}

// ProviderCancelV2 mirrors backend/app/schemas/provider/v2.py:ProviderCancelV2.
type ProviderCancelV2 struct {
	URLPath     *string `json:"url_path"`
	TaskIDPath  *string `json:"task_id_path"`
	URLTemplate *string `json:"url_template"`
	Method      string  `json:"method"`
}

// ProviderEditFilesV2 mirrors backend/app/schemas/provider/v2.py:ProviderEditFilesV2.
type ProviderEditFilesV2 struct {
	Images string `json:"images"`
	Mask   string `json:"mask"`
	Markup string `json:"markup"`
}

// ProviderEditSubmitV2 mirrors backend/app/schemas/provider/v2.py:ProviderEditSubmitV2.
type ProviderEditSubmitV2 struct {
	Path       string              `json:"path"`
	Method     string              `json:"method"`
	Query      map[string]string   `json:"query"`
	Body       map[string]any      `json:"body"`
	BodyFormat string              `json:"body_format"`
	Files      ProviderEditFilesV2 `json:"files"`
}

// ProviderCapabilitiesV2 mirrors backend/app/schemas/provider/v2.py:ProviderCapabilitiesV2.
type ProviderCapabilitiesV2 struct {
	Stream                bool     `json:"stream"`
	TransparentBackground *bool    `json:"transparent_background"`
	Formats               []string `json:"formats"`
}

// ProviderConfigV2 mirrors backend/app/schemas/provider/v2.py:ProviderConfigV2.
type ProviderConfigV2 struct {
	Version      int                    `json:"version"`
	Mode         string                 `json:"mode"`
	Auth         ProviderAuth           `json:"auth"`
	Submit       ProviderSubmitV2       `json:"submit"`
	Poll         *ProviderPollV2        `json:"poll"`
	Result       ProviderResultV2       `json:"result"`
	Cancel       *ProviderCancelV2      `json:"cancel"`
	EditSubmit   *ProviderEditSubmitV2  `json:"edit_submit"`
	Capabilities ProviderCapabilitiesV2 `json:"capabilities"`
}

func checkPath(path, label string, errs *validate.ValidationErrors, loc ...string) (string, bool) {
	if _, err := providermapping.ParseJSONPath(path); err != nil {
		errs.Add(fmt.Sprintf("%s: %s", label, err.Error()), loc...)
		return "", false
	}
	return strings.TrimSpace(path), true
}

func checkURLTemplate(tpl, label string, errs *validate.ValidationErrors, loc ...string) (string, bool) {
	value := strings.TrimSpace(tpl)
	if !taskIDPlaceholderRe.MatchString(value) {
		errs.Add(fmt.Sprintf("%s must contain {{task_id}}", label), loc...)
		return "", false
	}
	plain := taskIDPlaceholderRe.ReplaceAllString(value, "t")
	if !strings.HasPrefix(plain, "/") ||
		len(plain) < 2 ||
		strings.Contains(plain, "..") ||
		strings.Contains(plain, "//") ||
		!plainPathRe.MatchString(plain) ||
		anyPlaceholderRe.MatchString(plain) {
		errs.Add(fmt.Sprintf("%s must be a plain path starting with '/' (letters, digits, . _ ~ - /) and may only contain {{task_id}}", label), loc...)
		return "", false
	}
	return value, true
}

func checkQuery(raw any, label string, allowed map[string]bool, loc []string, errs *validate.ValidationErrors) (map[string]string, bool) {
	obj, ok := raw.(map[string]any)
	if !ok {
		errs.Add("Input should be a valid dictionary", loc...)
		return nil, false
	}
	if len(obj) > MaxQueryParams {
		errs.Add(fmt.Sprintf("%s has too many parameters (max %d)", label, MaxQueryParams), loc...)
		return nil, false
	}
	out := make(map[string]string, len(obj))
	for key, val := range obj {
		template, ok := val.(string)
		if !ok {
			errs.Add(fmt.Sprintf("%s.%s must be a string template", label, key), loc...)
			return nil, false
		}
		if key == "" || len(key) > 64 {
			errs.Add(fmt.Sprintf("%s.%s is not a valid query parameter name", label, key), loc...)
			return nil, false
		}
		if strings.Contains(key, "{{") {
			errs.Add(fmt.Sprintf("%s.%s: placeholders are not allowed in parameter names", label, key), loc...)
			return nil, false
		}
		for _, name := range providermapping.ExtractTemplateVariables(template) {
			if !allowed[name] {
				errs.Add(fmt.Sprintf("%s.%s: template variable '%s' is not allowed here", label, key, name), loc...)
				return nil, false
			}
		}
		for _, chunk := range splitPlaceholderRe.Split(template, -1) {
			if !querySafeLiteralRe.MatchString(chunk) {
				errs.Add(fmt.Sprintf("%s.%s: literal query values may only contain letters, digits and - _ . ~", label, key), loc...)
				return nil, false
			}
		}
		out[key] = template
	}
	return out, true
}

func checkConfigSize(snapshot any, label string, errs *validate.ValidationErrors) bool {
	encoded, err := json.Marshal(snapshot)
	if err != nil || len(encoded) > MaxProviderConfigBytes {
		errs.Add(fmt.Sprintf("%s is too large", label))
		return false
	}
	return true
}
