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
	ctxKeyCorrelationID ctxKey = iota + 1
	ctxKeyClientIP
	ctxKeyTrustedProxy
	ctxKeyRequestMeta
)

type requestMeta struct {
	correlationID string
	clientIP      string
	trustedProxy  bool
}

// WithRequestMeta stores correlationID, clientIP, and trustedProxy in a single context value.
func WithRequestMeta(ctx context.Context, corrID, clientIP string, trusted bool) context.Context {
	return context.WithValue(ctx, ctxKeyRequestMeta, requestMeta{
		correlationID: corrID,
		clientIP:      clientIP,
		trustedProxy:  trusted,
	})
}

// WithCorrelationID stores correlationID in ctx.
func WithCorrelationID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, ctxKeyCorrelationID, id)
}

// CorrelationIDFromContext retrieves correlationID from ctx.
func CorrelationIDFromContext(ctx context.Context) string {
	if meta, ok := ctx.Value(ctxKeyRequestMeta).(requestMeta); ok {
		return meta.correlationID
	}
	v, _ := ctx.Value(ctxKeyCorrelationID).(string)
	return v
}

// WithClientIP stores resolved client IP in ctx.
func WithClientIP(ctx context.Context, ip string) context.Context {
	return context.WithValue(ctx, ctxKeyClientIP, ip)
}

// ClientIPFromContext retrieves resolved client IP from ctx.
func ClientIPFromContext(ctx context.Context) string {
	if meta, ok := ctx.Value(ctxKeyRequestMeta).(requestMeta); ok {
		return meta.clientIP
	}
	v, _ := ctx.Value(ctxKeyClientIP).(string)
	return v
}

// WithTrustedProxy stores whether the incoming request came through a trusted proxy.
func WithTrustedProxy(ctx context.Context, trusted bool) context.Context {
	return context.WithValue(ctx, ctxKeyTrustedProxy, trusted)
}

// TrustedProxyFromContext reports whether the request arrived via a trusted proxy.
func TrustedProxyFromContext(ctx context.Context) bool {
	if meta, ok := ctx.Value(ctxKeyRequestMeta).(requestMeta); ok {
		return meta.trustedProxy
	}
	v, _ := ctx.Value(ctxKeyTrustedProxy).(bool)
	return v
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
