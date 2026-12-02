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
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/api/middleware"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/utils"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/r2"
	galleryschema "github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/gallery"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/gallery_archive"
	galleryjobs "github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/gallery_jobs"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/coordination"
	gallerystore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/gallery"
	settingsstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/settings"
)

const exportFileStreamChunkSize = 1024 * 1024

// GalleryTasksHandler serves the 18 P3 gallery task, download-all, import, and SSE endpoints.
type GalleryTasksHandler struct {
	cfgStore *config.Store
	coord    *coordination.Store
	gallery  *gallerystore.Store
	settings *settingsstore.Store
	jobs     *galleryjobs.Service
	nowFn    func() time.Time
}

// NewGalleryTasksHandler constructs a GalleryTasksHandler.
func NewGalleryTasksHandler(
	cfgStore *config.Store,
	coord *coordination.Store,
	gallery *gallerystore.Store,
	settings *settingsstore.Store,
	jobs *galleryjobs.Service,
) *GalleryTasksHandler {
	return &GalleryTasksHandler{
		cfgStore: cfgStore,
		coord:    coord,
		gallery:  gallery,
		settings: settings,
		jobs:     jobs,
		nowFn:    func() time.Time { return time.Now().UTC() },
	}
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
	count, err := h.gallery.GetGalleryCount(r.Context(), nil)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusInternalServerError, "internal_error", "Internal Server Error", nil)
		return
	}
	if count == 0 {
		hasAssets, aErr := h.gallery.HasAssetCollections(r.Context())
		if aErr != nil {
			writeRouteError(w, r, h.cfgStore, http.StatusInternalServerError, "internal_error", "Internal Server Error", nil)
			return
		}
		if !hasAssets {
			writeRouteError(w, r, h.cfgStore, http.StatusNotFound, "", "No images in gallery", nil)
			return
		}
	}
	job, err := h.jobs.ReserveDirectExportSlot(r.Context(), "gpt-images", count, "queued", "Waiting for direct gallery ZIP download", map[string]any{
		"ids":             nil,
		"filename_prefix": "gpt-images",
	})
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
	raw, err := readRequestBody(r)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusBadRequest, "", "Failed to read request body", nil)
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

	var filenamePrefix string
	var requestedCount int
	var payload map[string]any

	switch {
	case req.CollectionID != nil && *req.CollectionID != "":
		colID := *req.CollectionID
		col, err := h.gallery.GetGalleryCollection(r.Context(), colID)
		if err != nil {
			writeRouteError(w, r, h.cfgStore, http.StatusInternalServerError, "internal_error", "Internal Server Error", nil)
			return
		}
		if col == nil {
			writeRouteError(w, r, h.cfgStore, http.StatusNotFound, "", "Collection not found", nil)
			return
		}
		filters := &gallerystore.Filters{CollectionID: colID}
		cnt, err := h.gallery.GetGalleryCount(r.Context(), filters)
		if err != nil {
			writeRouteError(w, r, h.cfgStore, http.StatusInternalServerError, "internal_error", "Internal Server Error", nil)
			return
		}
		if cnt <= 0 && (col.AssetAlias == nil || *col.AssetAlias == "") {
			writeRouteError(w, r, h.cfgStore, http.StatusNotFound, "", "Collection is empty", nil)
			return
		}
		requestedCount = cnt
		filenamePrefix = "gpt-images-" + galleryjobs.CollectionFilenameSlug(col.Name)
		payload = map[string]any{
			"ids":             nil,
			"filters":         map[string]any{"collection_id": colID},
			"filename_prefix": filenamePrefix,
			"collection":      map[string]any{"id": col.ID, "name": col.Name},
		}
	case req.SelectionToken != nil && *req.SelectionToken != "":
		filters, rawFilters, err := h.jobs.ResolveSelectionToken(r.Context(), *req.SelectionToken)
		if err != nil {
			writeServiceError(w, r, h.cfgStore, err)
			return
		}
		cnt, err := h.gallery.GetGalleryCount(r.Context(), filters)
		if err != nil {
			writeRouteError(w, r, h.cfgStore, http.StatusInternalServerError, "internal_error", "Internal Server Error", nil)
			return
		}
		if cnt <= 0 {
			writeRouteError(w, r, h.cfgStore, http.StatusNotFound, "", "Gallery entries not found", nil)
			return
		}
		requestedCount = cnt
		filenamePrefix = "gpt-images-selected"
		payload = map[string]any{
			"ids":             nil,
			"selection_token": *req.SelectionToken,
			"filters":         rawFilters,
			"filename_prefix": filenamePrefix,
		}
	case len(req.IDs) > 0:
		entries, err := h.gallery.GetGalleryEntriesByIDs(r.Context(), req.IDs)
		if err != nil {
			writeRouteError(w, r, h.cfgStore, http.StatusInternalServerError, "internal_error", "Internal Server Error", nil)
			return
		}
		if len(entries) == 0 {
			writeRouteError(w, r, h.cfgStore, http.StatusNotFound, "", "Gallery entries not found", nil)
			return
		}
		requestedCount = len(req.IDs)
		filenamePrefix = "gpt-images-selected"
		payload = map[string]any{
			"ids":             req.IDs,
			"filename_prefix": filenamePrefix,
		}
	default:
		cnt, err := h.gallery.GetGalleryCount(r.Context(), nil)
		if err != nil {
			writeRouteError(w, r, h.cfgStore, http.StatusInternalServerError, "internal_error", "Internal Server Error", nil)
			return
		}
		if cnt == 0 {
			hasAssets, aErr := h.gallery.HasAssetCollections(r.Context())
			if aErr != nil {
				writeRouteError(w, r, h.cfgStore, http.StatusInternalServerError, "internal_error", "Internal Server Error", nil)
				return
			}
			if !hasAssets {
				writeRouteError(w, r, h.cfgStore, http.StatusNotFound, "", "No images in gallery", nil)
				return
			}
		}
		requestedCount = cnt
		filenamePrefix = "gpt-images"
		payload = map[string]any{
			"ids":             nil,
			"filename_prefix": filenamePrefix,
		}
	}

	job, err := h.jobs.ReserveExportJob(r.Context(), filenamePrefix, requestedCount, payload)
	if err != nil {
		writeServiceError(w, r, h.cfgStore, err)
		return
	}
	h.jobs.Kick(galleryjobs.KindExport)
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

	buf := make([]byte, exportFileStreamChunkSize)
	_, _ = io.CopyBuffer(w, f, buf)
}

// CreateSyncJob handles POST /api/gallery/sync-jobs (optional JSON body).
func (h *GalleryTasksHandler) CreateSyncJob(w http.ResponseWriter, r *http.Request) {
	count, err := h.gallery.GetGalleryCount(r.Context(), nil)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusInternalServerError, "internal_error", "Internal Server Error", nil)
		return
	}
	if count == 0 {
		writeRouteError(w, r, h.cfgStore, http.StatusNotFound, "", "No images in gallery", nil)
		return
	}

	raw, err := readRequestBody(r)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusBadRequest, "", "Failed to read request body", nil)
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

	rawSettings, err := h.settings.LoadR2BackupSettings(r.Context())
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusInternalServerError, "internal_error", "Internal Server Error", nil)
		return
	}
	cfg := h.cfgStore.Load()
	eff, err := r2.ResolveBackupSettings(r.Context(), cfg, rawSettings, true, true, nil)
	if err != nil {
		var cfgErr *r2.ConfigurationError
		if errors.As(err, &cfgErr) {
			writeRouteError(w, r, h.cfgStore, http.StatusBadRequest, "", cfgErr.Message, nil)
			return
		}
		writeRouteError(w, r, h.cfgStore, http.StatusBadRequest, "", err.Error(), nil)
		return
	}

	totalCount, err := h.gallery.CountGalleryR2SyncRows(r.Context(), eff.KeyPrefix, req.FullReconcile, "")
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusInternalServerError, "internal_error", "Internal Server Error", nil)
		return
	}
	job, err := h.jobs.ReserveSyncJob(r.Context(), totalCount, map[string]any{
		"full_reconcile": req.FullReconcile,
		"dry_run":        req.DryRun,
	})
	if err != nil {
		writeServiceError(w, r, h.cfgStore, err)
		return
	}
	h.jobs.Kick(galleryjobs.KindSync)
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

	galleryCount, err := h.gallery.GetGalleryCount(r.Context(), nil)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusInternalServerError, "internal_error", "Internal Server Error", nil)
		return
	}
	directJob, err := h.jobs.GetJob(r.Context(), galleryjobs.KindExportDirect, exportJobID)
	if err != nil {
		writeServiceError(w, r, h.cfgStore, err)
		return
	}
	if directJob.Status != "running" || directJob.Stage == nil || *directJob.Stage != "queued" {
		writeRouteError(w, r, h.cfgStore, http.StatusConflict, "", "Direct gallery export job is already active or finished", nil)
		return
	}

	if galleryCount == 0 {
		hasAssets, aErr := h.gallery.HasAssetCollections(r.Context())
		if aErr != nil {
			writeRouteError(w, r, h.cfgStore, http.StatusInternalServerError, "internal_error", "Internal Server Error", nil)
			return
		}
		if !hasAssets {
			errMsg := "No images in gallery"
			upd, _ := h.coord.UpdateGalleryJob(r.Context(), exportJobID, h.jobs.TerminalUpdate("error", "error", errMsg, &errMsg, nil), "", h.nowFn().UTC(), "fail_direct_export_empty")
			if upd != nil {
				h.jobs.PublishJobSSE(upd)
			}
			writeRouteError(w, r, h.cfgStore, http.StatusNotFound, "", "No images in gallery", nil)
			return
		}
	}

	now := h.nowFn().UTC()
	nowStr := utils.UTCNow(now)
	expStr := utils.UTCNow(now.Add(time.Duration(galleryjobs.DirectExportSlotLeaseSeconds) * time.Second))
	updatedJob, err := h.coord.UpdateGalleryJob(r.Context(), exportJobID, map[string]any{
		"status":           "running",
		"stage":            "preparing",
		"message":          "Preparing gallery ZIP entries",
		"progress":         0,
		"requested_count":  galleryCount,
		"started_at":       nowStr,
		"lease_expires_at": expStr,
		"error":            nil,
	}, "", now, "prepare_direct_export_job")
	if err == nil && updatedJob != nil {
		directJob = updatedJob
		h.jobs.PublishJobSSE(directJob)
	}

	var rows []gallerystore.ExportRow
	if err := h.gallery.IterGalleryExportRows(r.Context(), nil, func(row gallerystore.ExportRow) error {
		rows = append(rows, row)
		return nil
	}); err != nil {
		errMsg := err.Error()
		upd, _ := h.coord.UpdateGalleryJob(context.Background(), exportJobID, h.jobs.TerminalUpdate("error", "error", "Failed to build ZIP archive", &errMsg, nil), "", h.nowFn().UTC(), "fail_direct_export_iter")
		if upd != nil {
			h.jobs.PublishJobSSE(upd)
		}
		writeRouteError(w, r, h.cfgStore, http.StatusInternalServerError, "internal_error", "Internal Server Error", nil)
		return
	}

	h.jobs.StreamDirectExportZip(r.Context(), w, rows, "gpt-images", galleryarchive.ExportOptions{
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

	cfg := h.cfgStore.Load()
	reservationBytes := int64(max(0, cfg.ImportArchiveMaxMB)) * 1024 * 1024
	maxTotalBytes := int64(max(1, cfg.ImportTempReservationMaxMB)) * 1024 * 1024
	perIPLimit := max(1, cfg.ImportUploadsPerIPPerMinute)
	ttlSec := max(30, cfg.ImportUploadReservationTTLSeconds)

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

	reservationID := utils.NewCorrelationID()
	now := h.nowFn().UTC()
	exp := now.Add(time.Duration(ttlSec) * time.Second)
	clientIP := middleware.ClientIPFromContext(r.Context())
	reserved, reason, err := h.coord.ReserveImportUploadCapacity(
		r.Context(), reservationID, clientIP, reservationBytes, maxTotalBytes, perIPLimit, exp, now,
	)
	if err != nil {
		writeRouteError(w, r, h.cfgStore, http.StatusInternalServerError, "internal_error", "Internal Server Error", nil)
		return
	}
	if !reserved {
		if reason == "ip_rate" {
			writeRouteError(w, r, h.cfgStore, http.StatusTooManyRequests, "", "Too many import uploads from this IP", nil)
			return
		}
		writeRouteError(w, r, h.cfgStore, http.StatusTooManyRequests, "", "Import temporary storage is full", nil)
		return
	}

	importDir := galleryjobs.TrustedJobDir(cfg, galleryjobs.KindImport)
	var tempPath string
	committed := false
	defer func() {
		if !committed {
			_, _ = h.coord.ReleaseImportUploadReservation(context.Background(), reservationID, h.nowFn().UTC())
			if tempPath != "" {
				_ = os.Remove(tempPath)
			}
		}
	}()

	var uploadedSize int64
	tempPath, uploadedSize, err = galleryarchive.StreamUploadToTempfile(archivePart, reservationBytes, importDir)
	if err != nil {
		writeServiceError(w, r, h.cfgStore, err)
		return
	}
	_, _ = h.coord.ResizeImportUploadReservation(r.Context(), reservationID, uploadedSize, h.nowFn().UTC())

	totalCount, err := galleryarchive.CountImportGalleryEntries(tempPath, cfg)
	if err != nil {
		writeServiceError(w, r, h.cfgStore, err)
		return
	}
	if totalCount <= 0 {
		cols, cErr := galleryarchive.ReadArchiveCollections(tempPath, cfg)
		if cErr != nil {
			writeServiceError(w, r, h.cfgStore, cErr)
			return
		}
		hasItems := false
		for _, c := range cols {
			if len(c.ImageIDs) > 0 {
				hasItems = true
				break
			}
		}
		if len(cols) == 0 || hasItems {
			writeRouteError(w, r, h.cfgStore, http.StatusBadRequest, "", "No importable images found", nil)
			return
		}
	}

	job, err := h.jobs.ReserveImportJob(r.Context(), tempPath, totalCount, map[string]any{
		"filename":       uploadFilename,
		"reservation_id": reservationID,
	})
	if err != nil {
		writeServiceError(w, r, h.cfgStore, err)
		return
	}
	committed = true
	h.jobs.Kick(galleryjobs.KindImport)
	middleware.WriteJSON(w, http.StatusAccepted, galleryjobs.BuildImportPayload(job))
}
