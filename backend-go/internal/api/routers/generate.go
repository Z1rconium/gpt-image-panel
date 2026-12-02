package routers

import (
	"fmt"
	"net/http"
	"os"
	"strconv"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/api/middleware"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/media"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/common"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/generation"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/validate"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/imagejobs"
)

// GenerateHandler serves the 12 P4 image generation & job endpoints.
type GenerateHandler struct {
	cfgStore *config.Store
	jobs     *imagejobs.Service
}

// NewGenerateHandler constructs a GenerateHandler.
func NewGenerateHandler(cfgStore *config.Store, jobs *imagejobs.Service) *GenerateHandler {
	return &GenerateHandler{cfgStore: cfgStore, jobs: jobs}
}

// Generate handles POST /api/generate -> 202 GenerateJobResponse.
func (h *GenerateHandler) Generate(w http.ResponseWriter, r *http.Request) {
	raw, err := readRequestBody(r)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusBadRequest, "", "Failed to read request body", nil)
		return
	}
	req, err := generation.DecodeGenerateRequest(raw)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusUnprocessableEntity, "validation_error", err.Error(), nil)
		return
	}
	res, err := h.jobs.QueueImageGeneration(r.Context(), req)
	if err != nil {
		writeServiceError(w, r, h.cfgStore, err)
		return
	}
	middleware.WriteJSON(w, http.StatusAccepted, res)
}

// ListJobs handles GET /api/generate/jobs -> raw JSON array []GenerateJobStatus.
func (h *GenerateHandler) ListJobs(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	errs := &validate.ValidationErrors{}

	includeFinished := validate.ParseQueryBool(q, "include_finished", false, errs)
	failedOnly := validate.ParseQueryBool(q, "failed_only", false, errs)
	limit := int(validate.ParseQueryInt(q, "limit", 100, 1, 500, true, true, errs))
	offset := int(validate.ParseQueryInt(q, "offset", 0, 0, 0, true, false, errs))
	beforeUpdatedAt := validate.ParseQueryOptionalString(q, "before_updated_at", 64, errs)
	beforeJobID := validate.ParseQueryOptionalString(q, "before_job_id", 128, errs)

	if errs.HasErrors() {
		writeRouteError(w, r, h.cfgStore, http.StatusUnprocessableEntity, "validation_error", errs.Detail(), nil)
		return
	}

	bUpd, bID := "", ""
	if beforeUpdatedAt != nil {
		bUpd = *beforeUpdatedAt
	}
	if beforeJobID != nil {
		bID = *beforeJobID
	}

	jobs, err := h.jobs.ListJobs(r.Context(), includeFinished, failedOnly, limit, offset, bUpd, bID)
	if err != nil {
		writeServiceError(w, r, h.cfgStore, err)
		return
	}
	if jobs == nil {
		jobs = []generation.GenerateJobStatus{}
	}
	middleware.WriteJSON(w, http.StatusOK, jobs)
}

// StreamJobs handles GET /api/generate/jobs/events -> SSE stream.
func (h *GenerateHandler) StreamJobs(w http.ResponseWriter, r *http.Request) {
	clientIP := middleware.ClientIPFromContext(r.Context())
	if err := h.jobs.StreamGenerateJobs(r.Context(), clientIP, w); err != nil {
		writeServiceError(w, r, h.cfgStore, err)
	}
}

// ClearHistory handles DELETE /api/generate/jobs/history -> MessageResponse.
func (h *GenerateHandler) ClearHistory(w http.ResponseWriter, r *http.Request) {
	deleted, err := h.jobs.ClearJobHistory(r.Context())
	if err != nil {
		writeServiceError(w, r, h.cfgStore, err)
		return
	}
	noun := "entries"
	if deleted == 1 {
		noun = "entry"
	}
	middleware.WriteJSON(w, http.StatusOK, common.MessageResponse{
		Status:  "success",
		Message: fmt.Sprintf("Deleted %d job history %s", deleted, noun),
	})
}

// GetJob handles GET /api/generate/{job_id} -> GenerateJobStatus.
func (h *GenerateHandler) GetJob(w http.ResponseWriter, r *http.Request) {
	job, err := h.jobs.GetJob(r.Context(), r.PathValue("job_id"))
	if err != nil {
		writeServiceError(w, r, h.cfgStore, err)
		return
	}
	middleware.WriteJSON(w, http.StatusOK, job)
}

// GetDiagnostics handles GET /api/generate/{job_id}/diagnostics -> JobDiagnosticsResponse.
func (h *GenerateHandler) GetDiagnostics(w http.ResponseWriter, r *http.Request) {
	diag, err := h.jobs.GetJobDiagnostics(r.Context(), r.PathValue("job_id"))
	if err != nil {
		writeServiceError(w, r, h.cfgStore, err)
		return
	}
	middleware.WriteJSON(w, http.StatusOK, diag)
}

func (h *GenerateHandler) serveLayerFile(w http.ResponseWriter, r *http.Request, path string, coverage *float64, verified bool, filename string) {
	f, err := os.Open(path)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusNotFound, "", "Mask file not found", nil)
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || info.IsDir() {
		writeRouteError(w, r, h.cfgStore, http.StatusNotFound, "", "Mask file not found", nil)
		return
	}

	w.Header().Set("Content-Type", media.MaskContentType)
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, filename))
	if verified {
		w.Header().Set("Cache-Control", "private, no-store")
	} else {
		w.Header().Set("Cache-Control", "private, max-age=31536000, immutable")
	}
	if coverage != nil {
		w.Header().Set("X-Mask-Coverage", strconv.FormatFloat(*coverage, 'f', -1, 64))
	}
	http.ServeContent(w, r, filename, info.ModTime(), f)
}

func (h *GenerateHandler) handleRestoreLayer(w http.ResponseWriter, r *http.Request, isMarkup bool, filename string) {
	jobID := r.PathValue("job_id")
	path, cov, err := h.jobs.LoadJobLayerPath(r.Context(), jobID, isMarkup)
	if err != nil {
		writeServiceError(w, r, h.cfgStore, err)
		return
	}
	_ = r.ParseMultipartForm(1 << 20)
	if r.MultipartForm != nil {
		defer func() { _ = r.MultipartForm.RemoveAll() }()
	}
	sourceSHA256 := r.FormValue("source_sha256")
	galleryID := r.FormValue("gallery_image_id")
	if err := h.jobs.VerifyRestoreLayerSource(r.Context(), jobID, sourceSHA256, galleryID); err != nil {
		writeServiceError(w, r, h.cfgStore, err)
		return
	}
	h.serveLayerFile(w, r, path, cov, true, filename)
}

// RestoreMask handles POST /api/generate/{job_id}/mask/restore.
func (h *GenerateHandler) RestoreMask(w http.ResponseWriter, r *http.Request) {
	h.handleRestoreLayer(w, r, false, "mask.png")
}

// GetMask handles GET /api/generate/{job_id}/mask.
func (h *GenerateHandler) GetMask(w http.ResponseWriter, r *http.Request) {
	path, cov, err := h.jobs.LoadJobLayerPath(r.Context(), r.PathValue("job_id"), false)
	if err != nil {
		writeServiceError(w, r, h.cfgStore, err)
		return
	}
	h.serveLayerFile(w, r, path, cov, false, "mask.png")
}

// RestoreMarkup handles POST /api/generate/{job_id}/markup/restore.
func (h *GenerateHandler) RestoreMarkup(w http.ResponseWriter, r *http.Request) {
	h.handleRestoreLayer(w, r, true, "markup.png")
}

// GetMarkup handles GET /api/generate/{job_id}/markup.
func (h *GenerateHandler) GetMarkup(w http.ResponseWriter, r *http.Request) {
	path, _, err := h.jobs.LoadJobLayerPath(r.Context(), r.PathValue("job_id"), true)
	if err != nil {
		writeServiceError(w, r, h.cfgStore, err)
		return
	}
	h.serveLayerFile(w, r, path, nil, false, "markup.png")
}

// StreamJob handles GET /api/generate/{job_id}/events.
func (h *GenerateHandler) StreamJob(w http.ResponseWriter, r *http.Request) {
	clientIP := middleware.ClientIPFromContext(r.Context())
	if err := h.jobs.StreamGenerateJob(r.Context(), r.PathValue("job_id"), clientIP, w); err != nil {
		writeServiceError(w, r, h.cfgStore, err)
	}
}

// CancelJob handles DELETE /api/generate/{job_id}.
func (h *GenerateHandler) CancelJob(w http.ResponseWriter, r *http.Request) {
	if err := h.jobs.CancelJob(r.Context(), r.PathValue("job_id")); err != nil {
		writeServiceError(w, r, h.cfgStore, err)
		return
	}
	middleware.WriteJSON(w, http.StatusOK, common.MessageResponse{
		Status:  "success",
		Message: "Generation job cancelled",
	})
}
