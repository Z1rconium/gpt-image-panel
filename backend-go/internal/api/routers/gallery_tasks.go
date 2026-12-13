package routers

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/api/middleware"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	galleryschema "github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/gallery"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/gallery_archive"
	galleryjobs "github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/gallery_jobs"
)

const exportFileStreamChunkSize = 1024 * 1024

// exportChunkPool recycles the 1MB streaming buffer of export downloads:
// these are low-concurrency long transactions, so a pool keeps concurrent
// downloads from stacking multi-MB allocations.
var exportChunkPool = sync.Pool{
	New: func() any {
		b := make([]byte, exportFileStreamChunkSize)
		return &b
	},
}

// GalleryTasksHandler serves the 18 P3 gallery task, download-all, import, and SSE endpoints.
type GalleryTasksHandler struct {
	cfgStore *config.Store
	jobs     *galleryjobs.Service
}

// NewGalleryTasksHandler constructs a GalleryTasksHandler.
func NewGalleryTasksHandler(cfgStore *config.Store, jobs *galleryjobs.Service) *GalleryTasksHandler {
	return &GalleryTasksHandler{cfgStore: cfgStore, jobs: jobs}
}

func (h *GalleryTasksHandler) streamJobEvents(w http.ResponseWriter, r *http.Request, kind string) {
	jobID := r.PathValue("job_id")
	clientIP := middleware.ClientIPFromContext(r.Context())
	if err := h.jobs.StreamJobSSE(r.Context(), kind, jobID, clientIP, w); err != nil {
		writeServiceError(w, r, h.cfgStore, err)
	}
}

// CreateDirectExportJob handles POST /api/gallery/direct-export-jobs.
func (h *GalleryTasksHandler) CreateDirectExportJob(w http.ResponseWriter, r *http.Request) {
	job, err := h.jobs.StartDirectExport(r.Context())
	if err != nil {
		writeServiceError(w, r, h.cfgStore, err)
		return
	}
	middleware.WriteJSON(w, http.StatusAccepted, galleryjobs.BuildExportPayload(job))
}

// GetDirectExportJob handles GET /api/gallery/direct-export-jobs/{job_id}.
func (h *GalleryTasksHandler) GetDirectExportJob(w http.ResponseWriter, r *http.Request) {
	job, err := h.jobs.GetJob(r.Context(), galleryjobs.KindExportDirect, r.PathValue("job_id"))
	if err != nil {
		writeServiceError(w, r, h.cfgStore, err)
		return
	}
	middleware.WriteJSON(w, http.StatusOK, galleryjobs.BuildExportPayload(job))
}

// StreamDirectExportJobEvents handles GET /api/gallery/direct-export-jobs/{job_id}/events.
func (h *GalleryTasksHandler) StreamDirectExportJobEvents(w http.ResponseWriter, r *http.Request) {
	h.streamJobEvents(w, r, galleryjobs.KindExportDirect)
}

// CreateExportJob handles POST /api/gallery/export-jobs (optional JSON body).
func (h *GalleryTasksHandler) CreateExportJob(w http.ResponseWriter, r *http.Request) {
	raw, ok := readJSONBody(w, r, h.cfgStore)
	if !ok {
		return
	}
	var req galleryschema.GalleryExportRequest
	if len(bytes.TrimSpace(raw)) > 0 {
		decoded, vErrs := galleryschema.DecodeGalleryExportRequest(raw)
		if vErrs != nil {
			writeRouteError(w, r, h.cfgStore, http.StatusUnprocessableEntity, "validation_error", vErrs.Detail(), nil)
			return
		}
		req = decoded
	}

	job, err := h.jobs.StartExport(r.Context(), req)
	if err != nil {
		writeServiceError(w, r, h.cfgStore, err)
		return
	}
	middleware.WriteJSON(w, http.StatusAccepted, galleryjobs.BuildExportPayload(job))
}

// GetExportJob handles GET /api/gallery/export-jobs/{job_id}.
func (h *GalleryTasksHandler) GetExportJob(w http.ResponseWriter, r *http.Request) {
	job, err := h.jobs.GetJob(r.Context(), galleryjobs.KindExport, r.PathValue("job_id"))
	if err != nil {
		writeServiceError(w, r, h.cfgStore, err)
		return
	}
	middleware.WriteJSON(w, http.StatusOK, galleryjobs.BuildExportPayload(job))
}

// StreamExportJobEvents handles GET /api/gallery/export-jobs/{job_id}/events.
func (h *GalleryTasksHandler) StreamExportJobEvents(w http.ResponseWriter, r *http.Request) {
	h.streamJobEvents(w, r, galleryjobs.KindExport)
}

// DownloadExportJob handles GET /api/gallery/export-jobs/{job_id}/download.
func (h *GalleryTasksHandler) DownloadExportJob(w http.ResponseWriter, r *http.Request) {
	jobID := r.PathValue("job_id")
	job, err := h.jobs.GetJob(r.Context(), galleryjobs.KindExport, jobID)
	if err != nil {
		writeServiceError(w, r, h.cfgStore, err)
		return
	}
	if job.Status != "success" {
		writeRouteError(w, r, h.cfgStore, http.StatusConflict, "", "Gallery export job is not ready", nil)
		return
	}
	rawPath := ""
	if job.Path != nil {
		rawPath = *job.Path
	}
	cfg := h.cfgStore.Load()
	trustedPath, ok := galleryjobs.ResolveTrustedJobPath(cfg, rawPath, galleryjobs.KindExport)
	if !ok {
		writeRouteError(w, r, h.cfgStore, http.StatusNotFound, "", "Gallery export archive not found", nil)
		return
	}
	info, err := os.Stat(trustedPath)
	if err != nil || !info.Mode().IsRegular() {
		writeRouteError(w, r, h.cfgStore, http.StatusNotFound, "", "Gallery export archive not found", nil)
		return
	}
	f, err := os.Open(trustedPath)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusNotFound, "", "Gallery export archive not found", nil)
		return
	}
	defer func() {
		_ = f.Close()
		h.jobs.CleanupDownloadedExportJob(context.Background(), jobID)
	}()

	filename := fmt.Sprintf("gpt-images-%s.zip", jobID)
	if job.Filename != nil && *job.Filename != "" {
		filename = filepath.Base(*job.Filename)
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Encoding", "identity")
	w.Header().Set("Cache-Control", privateGalleryCacheControl)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, filename))
	w.Header().Set("X-Gallery-Requested-Count", strconv.FormatInt(job.RequestedCount, 10))
	w.Header().Set("X-Gallery-Exported-Count", strconv.FormatInt(job.ExportedCount, 10))
	w.Header().Set("X-Gallery-Missing-Count", strconv.FormatInt(job.MissingCount, 10))
	w.Header().Set("Content-Length", strconv.FormatInt(info.Size(), 10))
	w.WriteHeader(http.StatusOK)

	bufPtr := exportChunkPool.Get().(*[]byte)
	_, _ = io.CopyBuffer(w, f, *bufPtr)
	exportChunkPool.Put(bufPtr)
}

// CreateSyncJob handles POST /api/gallery/sync-jobs (optional JSON body).
func (h *GalleryTasksHandler) CreateSyncJob(w http.ResponseWriter, r *http.Request) {
	raw, ok := readJSONBody(w, r, h.cfgStore)
	if !ok {
		return
	}
	var req galleryschema.GallerySyncRequest
	if len(bytes.TrimSpace(raw)) > 0 {
		decoded, vErrs := galleryschema.DecodeGallerySyncRequest(raw)
		if vErrs != nil {
			writeRouteError(w, r, h.cfgStore, http.StatusUnprocessableEntity, "validation_error", vErrs.Detail(), nil)
			return
		}
		req = decoded
	}

	job, err := h.jobs.StartSync(r.Context(), req)
	if err != nil {
		writeServiceError(w, r, h.cfgStore, err)
		return
	}
	middleware.WriteJSON(w, http.StatusAccepted, galleryjobs.BuildSyncPayload(job))
}

// GetSyncJob handles GET /api/gallery/sync-jobs/{job_id}.
func (h *GalleryTasksHandler) GetSyncJob(w http.ResponseWriter, r *http.Request) {
	job, err := h.jobs.GetJob(r.Context(), galleryjobs.KindSync, r.PathValue("job_id"))
	if err != nil {
		writeServiceError(w, r, h.cfgStore, err)
		return
	}
	middleware.WriteJSON(w, http.StatusOK, galleryjobs.BuildSyncPayload(job))
}

// StreamSyncJobEvents handles GET /api/gallery/sync-jobs/{job_id}/events.
func (h *GalleryTasksHandler) StreamSyncJobEvents(w http.ResponseWriter, r *http.Request) {
	h.streamJobEvents(w, r, galleryjobs.KindSync)
}

// GetImportJob handles GET /api/gallery/import-jobs/{job_id}.
func (h *GalleryTasksHandler) GetImportJob(w http.ResponseWriter, r *http.Request) {
	job, err := h.jobs.GetJob(r.Context(), galleryjobs.KindImport, r.PathValue("job_id"))
	if err != nil {
		writeServiceError(w, r, h.cfgStore, err)
		return
	}
	middleware.WriteJSON(w, http.StatusOK, galleryjobs.BuildImportPayload(job))
}

// StreamImportJobEvents handles GET /api/gallery/import-jobs/{job_id}/events.
func (h *GalleryTasksHandler) StreamImportJobEvents(w http.ResponseWriter, r *http.Request) {
	h.streamJobEvents(w, r, galleryjobs.KindImport)
}

// GetNodeImageUploadJob handles GET /api/gallery/nodeimage-upload-jobs/{job_id}.
func (h *GalleryTasksHandler) GetNodeImageUploadJob(w http.ResponseWriter, r *http.Request) {
	job, err := h.jobs.GetJob(r.Context(), galleryjobs.KindNodeImageUpload, r.PathValue("job_id"))
	if err != nil {
		writeServiceError(w, r, h.cfgStore, err)
		return
	}
	middleware.WriteJSON(w, http.StatusOK, galleryjobs.BuildNodeImagePayload(job))
}

// StreamNodeImageUploadJobEvents handles GET /api/gallery/nodeimage-upload-jobs/{job_id}/events.
func (h *GalleryTasksHandler) StreamNodeImageUploadJobEvents(w http.ResponseWriter, r *http.Request) {
	h.streamJobEvents(w, r, galleryjobs.KindNodeImageUpload)
}

// CancelNodeImageUploadJob handles DELETE /api/gallery/nodeimage-upload-jobs/{job_id} and POST .../cancel.
func (h *GalleryTasksHandler) CancelNodeImageUploadJob(w http.ResponseWriter, r *http.Request) {
	resp, err := h.jobs.CancelNodeImageUploadJob(r.Context(), r.PathValue("job_id"))
	if err != nil {
		writeServiceError(w, r, h.cfgStore, err)
		return
	}
	middleware.WriteJSON(w, http.StatusOK, resp)
}

// DownloadAll handles GET /api/download-all?export_job_id=...
func (h *GalleryTasksHandler) DownloadAll(w http.ResponseWriter, r *http.Request) {
	exportJobID := strings.TrimSpace(r.URL.Query().Get("export_job_id"))
	if exportJobID == "" {
		writeRouteError(w, r, h.cfgStore, http.StatusUnprocessableEntity, "validation_error", "export_job_id is required", nil)
		return
	}

	manifest, galleryCount, directJob, err := h.jobs.PrepareDirectDownload(r.Context(), exportJobID)
	if err != nil {
		writeServiceError(w, r, h.cfgStore, err)
		return
	}
	defer manifest.Discard()
	h.jobs.StreamDirectExportZip(r.Context(), w, manifest, "gpt-images", galleryarchive.ExportOptions{
		RequestedCount:          int64(galleryCount),
		IncludeEmptyCollections: true,
	}, directJob, false)
}

// ImportArchive handles POST /api/import (multipart form field "archive").
func (h *GalleryTasksHandler) ImportArchive(w http.ResponseWriter, r *http.Request) {
	ct := r.Header.Get("Content-Type")
	mediaType, params, err := mime.ParseMediaType(ct)
	if err != nil || !strings.HasPrefix(mediaType, "multipart/") || params["boundary"] == "" {
		writeRouteError(w, r, h.cfgStore, http.StatusUnprocessableEntity, "validation_error", "archive file is required", nil)
		return
	}

	mr := multipart.NewReader(r.Body, params["boundary"])
	var archivePart *multipart.Part
	var uploadFilename string
	for {
		p, pErr := mr.NextPart()
		if errors.Is(pErr, io.EOF) {
			break
		}
		if pErr != nil {
			writeRouteError(w, r, h.cfgStore, http.StatusBadRequest, "", "Malformed multipart upload", nil)
			return
		}
		if p.FormName() == "archive" {
			archivePart = p
			uploadFilename = p.FileName()
			break
		}
		_ = p.Close()
	}
	if archivePart == nil {
		writeRouteError(w, r, h.cfgStore, http.StatusUnprocessableEntity, "validation_error", "archive file is required", nil)
		return
	}
	defer func() { _ = archivePart.Close() }()

	job, err := h.jobs.StageImportArchive(r.Context(), archivePart, uploadFilename, middleware.ClientIPFromContext(r.Context()))
	if err != nil {
		writeServiceError(w, r, h.cfgStore, err)
		return
	}
	middleware.WriteJSON(w, http.StatusAccepted, galleryjobs.BuildImportPayload(job))
}
