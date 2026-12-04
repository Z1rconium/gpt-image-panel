package routers

import (
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/api/middleware"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/observability"
	runtimemetrics "github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/runtime_metrics"
)

const prometheusMediaType = "text/plain; version=0.0.4; charset=utf-8"

// MetricsHandler serves /api/metrics and /api/metrics/prometheus.
type MetricsHandler struct {
	cfgStore       *config.Store
	runtimeMetrics *runtimemetrics.Service
}

// NewMetricsHandler constructs a MetricsHandler.
func NewMetricsHandler(cfgStore *config.Store, runtimeMetrics *runtimemetrics.Service) *MetricsHandler {
	return &MetricsHandler{
		cfgStore:       cfgStore,
		runtimeMetrics: runtimeMetrics,
	}
}

func (h *MetricsHandler) ensureEnabled(w http.ResponseWriter, r *http.Request) bool {
	if !h.cfgStore.Load().EnableMetrics {
		writeRouteError(w, r, h.cfgStore, http.StatusNotFound, "", "Metrics endpoint is disabled", nil)
		return false
	}
	return true
}

// GetMetrics handles GET /api/metrics (JSON or Prometheus text when Accept includes text/plain).
func (h *MetricsHandler) GetMetrics(w http.ResponseWriter, r *http.Request) {
	if !h.ensureEnabled(w, r) {
		return
	}
	snap := h.runtimeMetrics.Snapshot(r.Context())
	if strings.Contains(r.Header.Get("Accept"), "text/plain") {
		h.writePrometheus(w, snap)
		return
	}
	middleware.WriteJSON(w, http.StatusOK, snap)
}

// GetPrometheus handles GET /api/metrics/prometheus.
func (h *MetricsHandler) GetPrometheus(w http.ResponseWriter, r *http.Request) {
	if !h.ensureEnabled(w, r) {
		return
	}
	snap := h.runtimeMetrics.Snapshot(r.Context())
	h.writePrometheus(w, snap)
}

func (h *MetricsHandler) writePrometheus(w http.ResponseWriter, snap observability.FullMetricsSnapshot) {
	body := observability.FormatPrometheusMetrics(snap, "gpt_image_panel")
	headers := w.Header()
	headers.Set("Content-Type", prometheusMediaType)
	headers.Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	// Write the string directly: []byte(body) copies the whole scrape payload.
	_, _ = io.WriteString(w, body)
}
