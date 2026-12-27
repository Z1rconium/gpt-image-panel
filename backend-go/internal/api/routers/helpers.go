package routers

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/api/middleware"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	coreerrors "github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/errors"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/gallery_archive"
)

func writeRouteError(
	w http.ResponseWriter,
	r *http.Request,
	cfgStore *config.Store,
	statusCode int,
	errorCode string,
	detail string,
	extraHeaders http.Header,
) {
	// Reuse the one-pass access resolution stored by the AccessControl
	// middleware; only requests that bypass it pay for a fresh resolve.
	var hsts bool
	var secrets []string
	if access := middleware.AccessStateFromContext(r.Context()); access != nil {
		hsts = access.IsHTTPS()
		secrets = access.Secrets()
	} else {
		d := middleware.RequestConfigFor(cfgStore.Load())
		hsts = middleware.RequestIsHTTPS(r, d)
		secrets = d.Secrets
	}
	middleware.WriteError(
		w,
		middleware.CorrelationIDFromContext(r.Context()),
		statusCode,
		errorCode,
		detail,
		extraHeaders,
		hsts,
		secrets...,
	)
}

func readJSONBody(w http.ResponseWriter, r *http.Request, cfgStore *config.Store) ([]byte, bool) {
	// The body-limit middleware already holds the full JSON body; reuse that
	// buffer instead of copying the whole request body a second time.
	if buffered, ok := middleware.BufferedJSONBody(r.Context()); ok {
		return validateJSONBody(w, r, cfgStore, buffered)
	}
	if r.Body == nil {
		return nil, true
	}
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		writeRouteError(w, r, cfgStore, http.StatusBadRequest, "", "Failed to read request body", nil)
		return nil, false
	}
	return validateJSONBody(w, r, cfgStore, raw)
}

// validateJSONBody applies the content-type and JSON pre-checks for a decoded
// request body. The syntax scan is skipped when the body is empty, matching the
// historical fast path.
func validateJSONBody(w http.ResponseWriter, r *http.Request, cfgStore *config.Store, raw []byte) ([]byte, bool) {
	if len(raw) == 0 {
		return raw, true
	}
	if ct := r.Header.Get("Content-Type"); ct != "" {
		if ct != "application/json" && !strings.EqualFold(ct, "application/json; charset=utf-8") {
			mediaType, _, _ := mime.ParseMediaType(ct)
			if mediaType != "application/json" && !(strings.HasPrefix(mediaType, "application/") && strings.HasSuffix(mediaType, "+json")) {
				writeRouteError(w, r, cfgStore, http.StatusUnprocessableEntity, "validation_error", "Input should be a valid dictionary or object to extract fields from", nil)
				return nil, false
			}
		}
	}
	if !utf8.Valid(raw) {
		writeRouteError(w, r, cfgStore, http.StatusBadRequest, "", "There was an error parsing the body", nil)
		return nil, false
	}
	if !json.Valid(raw) {
		var parsed json.RawMessage
		var syntax *json.SyntaxError
		position := len(raw)
		if errors.As(json.Unmarshal(raw, &parsed), &syntax) && syntax.Error() != "unexpected end of JSON input" {
			position = int(syntax.Offset) - 1
		}
		detail := fmt.Sprintf("%d - JSON decode error", utf8.RuneCount(raw[:position]))
		writeRouteError(w, r, cfgStore, http.StatusUnprocessableEntity, "validation_error", detail, nil)
		return nil, false
	}
	return raw, true
}

func writeServiceError(w http.ResponseWriter, r *http.Request, cfgStore *config.Store, err error) {
	var domErr *coreerrors.DomainError
	if errors.As(err, &domErr) {
		code := domErr.Code
		if code == "" && domErr.Status == http.StatusUnprocessableEntity {
			code = "validation_error"
		}
		writeRouteError(w, r, cfgStore, domErr.StatusCode(), code, domErr.Detail, domErr.Headers)
		return
	}
	var impErr *galleryarchive.ImportValidationError
	if errors.As(err, &impErr) {
		writeRouteError(w, r, cfgStore, http.StatusBadRequest, "", impErr.Message, nil)
		return
	}
	writeRouteError(w, r, cfgStore, http.StatusInternalServerError, "internal_error", "Internal Server Error", nil)
}
