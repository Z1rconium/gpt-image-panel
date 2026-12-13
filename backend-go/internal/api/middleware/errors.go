package middleware

import (
	"context"
	"net/http"
	"strconv"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/redaction"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/utils"
)

type ctxKey int

const (
	ctxKeyRequestMeta ctxKey = iota + 1
)

type requestMeta struct {
	correlationID string
	clientIP      string
	access        *requestAccessState
}

// WithRequestMeta stores correlationID, clientIP, and the one-pass access
// resolution (host/origin/HTTPS) in a single context value.
func WithRequestMeta(ctx context.Context, corrID, clientIP string, access *requestAccessState) context.Context {
	return context.WithValue(ctx, ctxKeyRequestMeta, requestMeta{
		correlationID: corrID,
		clientIP:      clientIP,
		access:        access,
	})
}

// CorrelationIDFromContext retrieves correlationID from ctx.
func CorrelationIDFromContext(ctx context.Context) string {
	if meta, ok := ctx.Value(ctxKeyRequestMeta).(requestMeta); ok {
		return meta.correlationID
	}
	return ""
}

// ClientIPFromContext retrieves resolved client IP from ctx.
func ClientIPFromContext(ctx context.Context) string {
	if meta, ok := ctx.Value(ctxKeyRequestMeta).(requestMeta); ok {
		return meta.clientIP
	}
	return ""
}

// AccessStateFromContext returns the per-request host/origin resolution cached
// by the AccessControl middleware, or nil when the request bypassed it.
func AccessStateFromContext(ctx context.Context) *requestAccessState {
	if meta, ok := ctx.Value(ctxKeyRequestMeta).(requestMeta); ok {
		return meta.access
	}
	return nil
}

// ErrorEnvelope matches backend/app/api/errors.py error_response JSON shape.
type ErrorEnvelope struct {
	Status        string `json:"status"`
	ErrorCode     string `json:"error_code"`
	CorrelationID string `json:"correlation_id"`
	Detail        string `json:"detail,omitempty"`
	Message       string `json:"message,omitempty"`
	Error         string `json:"error,omitempty"`
}

// ErrorCodeForStatus maps HTTP status codes to project error_code strings.
func ErrorCodeForStatus(statusCode int) string {
	switch statusCode {
	case 400:
		return "bad_request"
	case 401:
		return "authentication_required"
	case 403:
		return "forbidden"
	case 404:
		return "not_found"
	case 405:
		return "method_not_allowed"
	case 409:
		return "conflict"
	case 413:
		return "request_too_large"
	case 422:
		return "validation_error"
	case 429:
		return "rate_limited"
	case 502:
		return "upstream_error"
	case 503:
		return "service_unavailable"
	case 504:
		return "upstream_timeout"
	default:
		if statusCode >= 500 {
			return "internal_error"
		}
		return "request_rejected"
	}
}

// WriteError writes the standard redacted JSON error envelope.
func WriteError(
	w http.ResponseWriter,
	correlationID string,
	statusCode int,
	errorCode string,
	detail string,
	extraHeaders http.Header,
	hsts bool,
	secrets ...string,
) {
	if correlationID == "" {
		correlationID = utils.NewCorrelationID()
	}
	if errorCode == "" {
		errorCode = ErrorCodeForStatus(statusCode)
	}
	safeDetail := redaction.RedactSensitiveText(detail, secrets...)
	env := ErrorEnvelope{
		Status:        "error",
		ErrorCode:     errorCode,
		CorrelationID: correlationID,
	}
	if safeDetail != "" {
		env.Detail = safeDetail
		env.Message = safeDetail
		env.Error = safeDetail
	}
	body, err := utils.MarshalNoEscapeHTML(env)
	if err != nil {
		body = []byte(`{"status":"error","error_code":"internal_error","detail":"Internal Server Error"}`)
		statusCode = http.StatusInternalServerError
	}

	h := w.Header()
	for k, vals := range extraHeaders {
		for _, v := range vals {
			h.Add(k, v)
		}
	}
	h.Set("Content-Type", "application/json")
	h.Set("Content-Length", strconv.Itoa(len(body)))
	h.Set("X-Correlation-ID", correlationID)
	h.Set("Cache-Control", "private, no-store")
	ApplySecurityHeaders(h, hsts)
	w.WriteHeader(statusCode)
	_, _ = w.Write(body)
}

// WriteJSON writes a JSON response payload with SetEscapeHTML(false).
func WriteJSON(w http.ResponseWriter, statusCode int, payload any) {
	body, err := utils.MarshalNoEscapeHTML(payload)
	if err != nil {
		http.Error(w, `{"status":"error","detail":"Internal Server Error"}`, http.StatusInternalServerError)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(statusCode)
	_, _ = w.Write(body)
}

type bodyLimitErrorPayload struct {
	Status string `json:"status"`
	Detail string `json:"detail"`
}

// WriteBodyLimitError matches BodyLimitMiddleware's JSONResponse(status_code=408|413, content={"status":"error","detail":...}).
func WriteBodyLimitError(w http.ResponseWriter, statusCode int, detail string) {
	WriteJSON(w, statusCode, bodyLimitErrorPayload{
		Status: "error",
		Detail: detail,
	})
}
