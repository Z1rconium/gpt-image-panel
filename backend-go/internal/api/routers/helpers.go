package routers

import (
	"errors"
	"io"
	"net/http"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/api/middleware"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	coreerrors "github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/errors"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/security"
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
	cfg := cfgStore.Load()
	nets := security.ParseTrustedProxyNetworks(cfg.TrustedProxyIPs)
	hsts := middleware.RequestIsHTTPS(r, cfg, nets)
	middleware.WriteError(
		w,
		middleware.CorrelationIDFromContext(r.Context()),
		statusCode,
		errorCode,
		detail,
		extraHeaders,
		hsts,
		cfg.ActiveSecretValues()...,
	)
}

func readRequestBody(r *http.Request) ([]byte, error) {
	if r.Body == nil {
		return nil, nil
	}
	return io.ReadAll(r.Body)
}

func writeServiceError(w http.ResponseWriter, r *http.Request, cfgStore *config.Store, err error) {
	var domErr *coreerrors.DomainError
	if errors.As(err, &domErr) {
		code := ""
		if domErr.Status == http.StatusUnprocessableEntity {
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
