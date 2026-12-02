package galleryjobs

import (
	"maps"
	"net/url"
	"strings"

	assistantschema "github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/assistant"
	galleryschema "github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/gallery"
	nodeimageschema "github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/nodeimage"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/coordination"
)

func strCopyPtr(s string) *string {
	if s == "" {
		return nil
	}
	v := s
	return &v
}

// BuildExportPayload shapes GalleryExportJobStatus from a coordination.GalleryJob row.
func BuildExportPayload(job *coordination.GalleryJob) galleryschema.GalleryExportJobStatus {
	if job == nil {
		return galleryschema.GalleryExportJobStatus{}
	}
	return galleryschema.GalleryExportJobStatus{
		JobID:          job.JobID,
		Status:         job.Status,
		Stage:          job.Stage,
		Message:        job.Message,
		Progress:       job.Progress,
		Filename:       job.Filename,
		DownloadURL:    job.DownloadURL,
		RequestedCount: int(job.RequestedCount),
		ProcessedCount: int(job.ProcessedCount),
		ExportedCount:  int(job.ExportedCount),
		MissingCount:   int(job.MissingCount),
		BytesTotal:     job.BytesTotal,
		BytesWritten:   job.BytesWritten,
		CreatedAt:      strCopyPtr(job.CreatedAt),
		UpdatedAt:      strCopyPtr(job.UpdatedAt),
		Error:          job.Error,
	}
}

// BuildSyncPayload shapes GallerySyncJobStatus from a coordination.GalleryJob row.
func BuildSyncPayload(job *coordination.GalleryJob) galleryschema.GallerySyncJobStatus {
	if job == nil {
		return galleryschema.GallerySyncJobStatus{}
	}
	dryRun, _ := job.Payload["dry_run"].(bool)
	var checkpoint *string
	if raw, ok := job.Payload["start_after_filename"].(string); ok && strings.TrimSpace(raw) != "" {
		trimmed := strings.TrimSpace(raw)
		checkpoint = &trimmed
	}
	return galleryschema.GallerySyncJobStatus{
		JobID:                job.JobID,
		Status:               job.Status,
		Stage:                job.Stage,
		Message:              job.Message,
		Progress:             job.Progress,
		CreatedAt:            strCopyPtr(job.CreatedAt),
		UpdatedAt:            strCopyPtr(job.UpdatedAt),
		Error:                job.Error,
		TotalCount:           job.TotalCount,
		ComparedCount:        job.ComparedCount,
		UploadedCount:        job.UploadedCount,
		PendingUploadCount:   job.PendingUploadCount,
		SkippedExistingCount: job.SkippedExistingCount,
		MissingLocalCount:    job.MissingLocalCount,
		FailedCount:          job.FailedCount,
		BytesTotal:           job.BytesTotal,
		BytesUploaded:        job.BytesUploaded,
		DryRun:               dryRun,
		CheckpointFilename:   checkpoint,
	}
}

// BuildImportPayload shapes GalleryImportJobStatus from a coordination.GalleryJob row.
func BuildImportPayload(job *coordination.GalleryJob) galleryschema.GalleryImportJobStatus {
	if job == nil {
		return galleryschema.GalleryImportJobStatus{}
	}
	return galleryschema.GalleryImportJobStatus{
		JobID:          job.JobID,
		Status:         job.Status,
		Stage:          job.Stage,
		Message:        job.Message,
		Progress:       job.Progress,
		RequestedCount: int(job.RequestedCount),
		ProcessedCount: int(job.ProcessedCount),
		ImportedCount:  int(job.ExportedCount),
		SkippedCount:   int(job.MissingCount),
		CreatedAt:      strCopyPtr(job.CreatedAt),
		UpdatedAt:      strCopyPtr(job.UpdatedAt),
		Error:          job.Error,
	}
}

func extractNodeImageResults(payload map[string]any) ([]string, []nodeimageschema.NodeImageBatchUploadItem) {
	ids := make([]string, 0)
	if rawIDs, ok := payload["ids"].([]any); ok {
		for _, v := range rawIDs {
			if s, ok := v.(string); ok && s != "" {
				ids = append(ids, s)
			}
		}
	} else if sIDs, ok := payload["ids"].([]string); ok {
		for _, s := range sIDs {
			if s != "" {
				ids = append(ids, s)
			}
		}
	}

	byID := make(map[string]nodeimageschema.NodeImageBatchUploadItem)
	switch rawRes := payload["results"].(type) {
	case []any:
		for _, elem := range rawRes {
			m, ok := elem.(map[string]any)
			if !ok {
				continue
			}
			imgID, _ := m["image_id"].(string)
			if imgID == "" {
				continue
			}
			if _, exists := byID[imgID]; exists {
				continue
			}
			item := nodeimageschema.NodeImageBatchUploadItem{
				ImageID: imgID,
			}
			if s, ok := m["status"].(string); ok {
				item.Status = s
			}
			if s, ok := m["filename"].(string); ok && s != "" {
				item.Filename = &s
			}
			if s, ok := m["url"].(string); ok && s != "" {
				item.URL = &s
			}
			if s, ok := m["markdown"].(string); ok && s != "" {
				item.Markdown = &s
			}
			if s, ok := m["error"].(string); ok && s != "" {
				item.Error = &s
			}
			byID[imgID] = item
		}
	case []map[string]any:
		for _, m := range rawRes {
			imgID, _ := m["image_id"].(string)
			if imgID == "" {
				continue
			}
			if _, exists := byID[imgID]; exists {
				continue
			}
			item := nodeimageschema.NodeImageBatchUploadItem{ImageID: imgID}
			if s, ok := m["status"].(string); ok {
				item.Status = s
			}
			if s, ok := m["filename"].(string); ok && s != "" {
				item.Filename = &s
			}
			if s, ok := m["url"].(string); ok && s != "" {
				item.URL = &s
			}
			if s, ok := m["markdown"].(string); ok && s != "" {
				item.Markdown = &s
			}
			if s, ok := m["error"].(string); ok && s != "" {
				item.Error = &s
			}
			byID[imgID] = item
		}
	}

	ordered := make([]nodeimageschema.NodeImageBatchUploadItem, 0, len(ids))
	for _, id := range ids {
		if item, ok := byID[id]; ok {
			ordered = append(ordered, item)
		}
	}
	return ids, ordered
}

// BuildNodeImagePayload shapes NodeImageUploadJobStatus from a coordination.GalleryJob row.
func BuildNodeImagePayload(job *coordination.GalleryJob) nodeimageschema.NodeImageUploadJobStatus {
	if job == nil {
		return nodeimageschema.NodeImageUploadJobStatus{Results: []nodeimageschema.NodeImageBatchUploadItem{}}
	}
	ids, results := extractNodeImageResults(job.Payload)
	var uploaded, failed, cancelled int64
	for _, it := range results {
		switch it.Status {
		case "ok":
			uploaded++
		case "error":
			failed++
		case "cancelled":
			cancelled++
		}
	}
	reqCount := job.RequestedCount
	if reqCount == 0 {
		reqCount = int64(len(ids))
	}
	procCount := job.ProcessedCount
	if procCount == 0 {
		procCount = int64(len(results))
	}
	upCount := job.UploadedCount
	if upCount == 0 {
		upCount = uploaded
	}
	failCount := job.FailedCount
	if failCount == 0 {
		failCount = failed
	}

	var statusURL, eventsURL, cancelURL *string
	if job.JobID != "" {
		esc := url.PathEscape(job.JobID)
		su := "/api/gallery/nodeimage-upload-jobs/" + esc
		eu := "/api/gallery/nodeimage-upload-jobs/" + esc + "/events"
		cu := "/api/gallery/nodeimage-upload-jobs/" + esc + "/cancel"
		statusURL = &su
		eventsURL = &eu
		cancelURL = &cu
	}

	return nodeimageschema.NodeImageUploadJobStatus{
		JobID:          job.JobID,
		Status:         job.Status,
		Stage:          job.Stage,
		Message:        job.Message,
		Progress:       job.Progress,
		RequestedCount: int(reqCount),
		ProcessedCount: int(procCount),
		UploadedCount:  int(upCount),
		FailedCount:    int(failCount),
		CancelledCount: int(cancelled),
		Results:        results,
		CreatedAt:      strCopyPtr(job.CreatedAt),
		StartedAt:      job.StartedAt,
		CompletedAt:    job.CompletedAt,
		UpdatedAt:      strCopyPtr(job.UpdatedAt),
		Error:          job.Error,
		StatusURL:      statusURL,
		EventsURL:      eventsURL,
		CancelURL:      cancelURL,
	}
}

// BuildAIAnalyzePayload shapes AssistantGalleryBatchJobStatus from a coordination.GalleryJob row.
func BuildAIAnalyzePayload(job *coordination.GalleryJob) assistantschema.AssistantGalleryBatchJobStatus {
	if job == nil {
		return assistantschema.AssistantGalleryBatchJobStatus{}
	}
	return assistantschema.AssistantGalleryBatchJobStatus{
		JobID:          job.JobID,
		Status:         job.Status,
		Stage:          job.Stage,
		Message:        job.Message,
		Progress:       job.Progress,
		RequestedCount: job.RequestedCount,
		ProcessedCount: job.ProcessedCount,
		AnalyzedCount:  job.ExportedCount,
		MissingCount:   job.MissingCount,
		FailedCount:    job.FailedCount,
		CreatedAt:      strCopyPtr(job.CreatedAt),
		UpdatedAt:      strCopyPtr(job.UpdatedAt),
		Error:          job.Error,
	}
}

// BuildPayloadForKind constructs the public status payload struct for job according to kind.
func BuildPayloadForKind(kind string, job *coordination.GalleryJob) any {
	switch kind {
	case KindExport, KindExportDirect:
		return BuildExportPayload(job)
	case KindSync:
		return BuildSyncPayload(job)
	case KindImport:
		return BuildImportPayload(job)
	case KindNodeImageUpload:
		return BuildNodeImagePayload(job)
	case KindAIAnalyze:
		return BuildAIAnalyzePayload(job)
	default:
		out := map[string]any{
			"job_id":     job.JobID,
			"status":     job.Status,
			"stage":      job.Stage,
			"message":    job.Message,
			"progress":   job.Progress,
			"error":      job.Error,
			"created_at": job.CreatedAt,
			"updated_at": job.UpdatedAt,
		}
		if job.Payload != nil {
			maps.Copy(out, map[string]any{"payload": job.Payload})
		}
		return out
	}
}
