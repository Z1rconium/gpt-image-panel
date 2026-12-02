package assistant

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"strings"

	coreerrors "github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/errors"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/utils"
	assistantschema "github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/assistant"
	galleryschema "github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/gallery"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/gallery_jobs"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/coordination"
	gallerystore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/gallery"
)

const (
	MaxActiveAIAnalyzeJobs = 1
	AIAnalyzeJobBatchSize  = 25
)

func randomJobHex(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func (s *Service) batchMaxImages() int {
	if s.cfgStore != nil {
		if cfg := s.cfgStore.Load(); cfg != nil && cfg.AIAssistantBatchMaxImages > 0 {
			return cfg.AIAssistantBatchMaxImages
		}
	}
	return 100
}

// BatchAnalyzeGallery validates runtime & selection, enqueues a KindAIAnalyze job (202), and kicks the dispatcher.
func (s *Service) BatchAnalyzeGallery(ctx context.Context, req assistantschema.AssistantGalleryBatchAnalyzeRequest) (assistantschema.AssistantGalleryBatchJobStatus, error) {
	// Validate AI Assistant vision runtime BEFORE reserving job capacity so invalid config fails 400/422 cleanly.
	if _, _, err := s.ResolveRuntime(ctx, true, false, nil); err != nil {
		return assistantschema.AssistantGalleryBatchJobStatus{}, err
	}

	maxImages := s.batchMaxImages()
	payload := map[string]any{
		"target_language": req.TargetLanguage,
	}
	var (
		requestedCount int
		message        = "Queued AI gallery analysis"
	)

	if len(req.IDs) > 0 {
		entries, err := s.gallery.GetGalleryEntriesByIDs(ctx, req.IDs)
		if err != nil {
			return assistantschema.AssistantGalleryBatchJobStatus{}, err
		}
		byID := make(map[string]galleryschema.GalleryEntry, len(entries))
		for _, e := range entries {
			byID[e.ID] = e
		}
		rasterIDs := make([]string, 0, len(req.IDs))
		for _, id := range req.IDs {
			e, ok := byID[id]
			if !ok {
				continue
			}
			if isSVGEntry(&e) {
				continue
			}
			rasterIDs = append(rasterIDs, id)
		}
		if len(rasterIDs) == 0 {
			if len(entries) == 0 {
				return assistantschema.AssistantGalleryBatchJobStatus{}, &coreerrors.DomainError{
					Status: http.StatusNotFound,
					Detail: "No matching gallery images found",
				}
			}
			return assistantschema.AssistantGalleryBatchJobStatus{}, &coreerrors.DomainError{
				Status: http.StatusBadRequest,
				Detail: "SVG images are not supported by vision assistant",
			}
		}
		if len(rasterIDs) > maxImages {
			return assistantschema.AssistantGalleryBatchJobStatus{}, &coreerrors.DomainError{
				Status: http.StatusRequestEntityTooLarge,
				Detail: fmt.Sprintf("At most %d images can be analyzed in a single batch job", maxImages),
			}
		}
		payload["ids"] = rasterIDs
		requestedCount = len(rasterIDs)
	} else {
		tok := ""
		if req.SelectionToken != nil {
			tok = strings.TrimSpace(*req.SelectionToken)
		}
		filters, rawFilterMap, err := s.galleryJobs.ResolveSelectionToken(ctx, tok)
		if err != nil {
			return assistantschema.AssistantGalleryBatchJobStatus{}, err
		}
		snap, err := s.gallery.GetGallerySelectionSnapshot(ctx, filters)
		if err != nil {
			return assistantschema.AssistantGalleryBatchJobStatus{}, err
		}
		if snap.Count <= 0 {
			return assistantschema.AssistantGalleryBatchJobStatus{}, &coreerrors.DomainError{
				Status: http.StatusNotFound,
				Detail: "No images match selection",
			}
		}
		if snap.Count > maxImages {
			return assistantschema.AssistantGalleryBatchJobStatus{}, &coreerrors.DomainError{
				Status: http.StatusRequestEntityTooLarge,
				Detail: fmt.Sprintf("At most %d images can be analyzed in a single batch job", maxImages),
			}
		}
		payload["filters"] = rawFilterMap
		if snap.Boundary != nil {
			payload["snapshot"] = map[string]any{
				"sort_seq": snap.Boundary.SortSeq,
				"id":       snap.Boundary.ID,
			}
		}
		requestedCount = snap.Count
	}

	now := s.now()
	nowStr := utils.UTCNow(now)
	stage := "queued"
	desc := galleryjobs.JobKinds[galleryjobs.KindAIAnalyze]
	job := &coordination.GalleryJob{
		JobID:          randomJobHex(16),
		Kind:           galleryjobs.KindAIAnalyze,
		Status:         "queued",
		Stage:          &stage,
		Message:        &message,
		Progress:       0,
		RequestedCount: int64(requestedCount),
		ProcessedCount: 0,
		ExportedCount:  0,
		MissingCount:   0,
		FailedCount:    0,
		CreatedAt:      nowStr,
		UpdatedAt:      nowStr,
		Payload:        payload,
	}

	reserved, err := s.coord.ReserveGalleryJobCapacity(ctx, job, desc.CountedKinds, MaxActiveAIAnalyzeJobs, now)
	if err != nil {
		return assistantschema.AssistantGalleryBatchJobStatus{}, err
	}
	if reserved == nil {
		return assistantschema.AssistantGalleryBatchJobStatus{}, &coreerrors.DomainError{
			Status: http.StatusTooManyRequests,
			Detail: "An AI gallery analysis job is already queued or running",
		}
	}

	s.galleryJobs.PublishJobSSE(reserved)
	s.galleryJobs.Kick(galleryjobs.KindAIAnalyze)
	return galleryjobs.BuildAIAnalyzePayload(reserved), nil
}

// GetBatchAnalyzeJob fetches the current status of a gallery AI analyze job.
func (s *Service) GetBatchAnalyzeJob(ctx context.Context, jobID string) (assistantschema.AssistantGalleryBatchJobStatus, error) {
	job, err := s.galleryJobs.GetJob(ctx, galleryjobs.KindAIAnalyze, jobID)
	if err != nil {
		return assistantschema.AssistantGalleryBatchJobStatus{}, err
	}
	return galleryjobs.BuildAIAnalyzePayload(job), nil
}

// StreamBatchAnalyzeJob streams SSE status events for one AI analyze job.
func (s *Service) StreamBatchAnalyzeJob(ctx context.Context, jobID, clientIP string, w http.ResponseWriter) error {
	return s.galleryJobs.StreamJobSSE(ctx, galleryjobs.KindAIAnalyze, jobID, clientIP, w)
}

type batchLeaseLostError struct{}

func (batchLeaseLostError) Error() string { return "AI analyze job lease lost" }

// RunAIAnalyzeJob executes one claimed "ai_analyze" job under RunDispatcher lease renewal.
func (s *Service) RunAIAnalyzeJob(ctx context.Context, job *coordination.GalleryJob, leaseOwner string) error {
	if job == nil {
		return nil
	}
	payload := job.Payload
	if payload == nil {
		payload = map[string]any{}
	}
	targetLang := "en"
	if tl, _ := payload["target_language"].(string); strings.TrimSpace(tl) == "zh-CN" {
		targetLang = "zh-CN"
	}

	failJob := func(msg string, extra map[string]any) {
		errMsg := msg
		_ = s.galleryJobs.UpdateAndPublish(
			context.Background(),
			job.JobID,
			s.galleryJobs.TerminalUpdate("error", "error", msg, &errMsg, extra),
			leaseOwner,
			"fail_gallery_ai_analyze_job",
		)
	}

	rt, _, err := s.ResolveRuntime(ctx, true, false, nil)
	if err != nil {
		msg := err.Error()
		var domErr *coreerrors.DomainError
		if errors.As(err, &domErr) && strings.TrimSpace(domErr.Detail) != "" {
			msg = domErr.Detail
		}
		failJob(msg, nil)
		return nil
	}

	var explicitIDs []string
	if rawIDs, ok := payload["ids"].([]any); ok {
		for _, item := range rawIDs {
			if id, ok := item.(string); ok && strings.TrimSpace(id) != "" {
				explicitIDs = append(explicitIDs, strings.TrimSpace(id))
			}
		}
	}

	var filters *gallerystore.Filters
	var beforeSeq *int64
	var beforeID *string
	if rawFilters, ok := payload["filters"].(map[string]any); ok && len(explicitIDs) == 0 {
		var f gallerystore.Filters
		if v, ok := rawFilters["prompt"].(string); ok {
			f.Prompt = v
		}
		if v, ok := rawFilters["model"].(string); ok {
			f.Model = v
		}
		if v, ok := rawFilters["preset"].(string); ok {
			f.Preset = v
		}
		if v, ok := rawFilters["size"].(string); ok {
			f.Size = v
		}
		if v, ok := rawFilters["date_from"].(string); ok {
			f.DateFrom = v
		}
		if v, ok := rawFilters["date_to"].(string); ok {
			f.DateTo = v
		}
		if v, ok := rawFilters["favorite"]; ok {
			f.Favorite = gallerystore.NormalizeGalleryFilterBool(v)
		}
		if v, ok := rawFilters["mask_only"]; ok {
			f.MaskOnly = gallerystore.NormalizeGalleryFilterBool(v)
		}
		if v, ok := rawFilters["collection_id"].(string); ok {
			f.CollectionID = v
		}
		filters = &f
		if snap, ok := payload["snapshot"].(map[string]any); ok {
			switch ss := snap["sort_seq"].(type) {
			case int64:
				beforeSeq = &ss
			case int:
				v := int64(ss)
				beforeSeq = &v
			case float64:
				v := int64(ss)
				beforeSeq = &v
			}
			if bid, ok := snap["id"].(string); ok && bid != "" {
				beforeID = &bid
			}
		}
	}

	totalRequested := job.RequestedCount
	if len(explicitIDs) > 0 && totalRequested == 0 {
		totalRequested = int64(len(explicitIDs))
	}

	upd := s.galleryJobs.UpdateAndPublish(ctx, job.JobID, map[string]any{
		"status":          "running",
		"stage":           "analyzing",
		"message":         "Analyzing gallery images",
		"progress":        0,
		"requested_count": totalRequested,
	}, leaseOwner, "start_gallery_ai_analyze_job")
	if upd == nil {
		return nil
	}

	var (
		processedCount int64
		analyzedCount  int64
		skippedCount   int64
		failedCount    int64
	)
	var firstErr string

	publishProgress := func(stage, msg string) error {
		pct := 0
		if totalRequested > 0 {
			pct = min(99, int(math.RoundToEven(float64(min(processedCount, totalRequested))/float64(totalRequested)*100.0)))
		}
		res := s.galleryJobs.UpdateAndPublish(ctx, job.JobID, map[string]any{
			"status":          "running",
			"stage":           stage,
			"message":         msg,
			"progress":        pct,
			"requested_count": totalRequested,
			"processed_count": processedCount,
			"exported_count":  analyzedCount,
			"missing_count":   skippedCount,
			"failed_count":    failedCount,
		}, leaseOwner, "progress_gallery_ai_analyze_job")
		if res == nil {
			return batchLeaseLostError{}
		}
		return nil
	}

	processBatch := func(ids []string) error {
		entries, err := s.gallery.GetGalleryEntriesByIDs(ctx, ids)
		if err != nil {
			return err
		}
		entryByID := make(map[string]galleryschema.GalleryEntry, len(entries))
		for _, e := range entries {
			entryByID[e.ID] = e
		}
		for _, imgID := range ids {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			entry, exists := entryByID[imgID]
			if !exists {
				skippedCount++
				processedCount++
				continue
			}
			if isSVGEntry(&entry) {
				skippedCount++
				processedCount++
				continue
			}
			if _, aErr := s.AnalyzeGalleryImageWithRuntime(ctx, rt, imgID, targetLang, true); aErr != nil {
				failedCount++
				if firstErr == "" {
					firstErr = aErr.Error()
				}
			} else {
				analyzedCount++
			}
			processedCount++
			if perr := publishProgress("analyzing", fmt.Sprintf("Analyzed %d/%d images", processedCount, max(int64(1), totalRequested))); perr != nil {
				return perr
			}
		}
		return nil
	}

	var runErr error
	if len(explicitIDs) > 0 {
		for start := 0; start < len(explicitIDs); start += AIAnalyzeJobBatchSize {
			end := min(len(explicitIDs), start+AIAnalyzeJobBatchSize)
			if runErr = processBatch(explicitIDs[start:end]); runErr != nil {
				break
			}
		}
	} else if filters != nil {
		var afterSeq *int64
		var afterID *string
		for {
			rows, bErr := s.gallery.GetGalleryIDBatch(ctx, filters, afterSeq, afterID, beforeSeq, beforeID, AIAnalyzeJobBatchSize)
			if bErr != nil {
				runErr = bErr
				break
			}
			if len(rows) == 0 {
				break
			}
			batchIDs := make([]string, len(rows))
			for i, r := range rows {
				batchIDs[i] = r.ID
			}
			if runErr = processBatch(batchIDs); runErr != nil {
				break
			}
			last := rows[len(rows)-1]
			seqVal := last.SortSeq
			idVal := last.ID
			afterSeq = &seqVal
			afterID = &idVal
		}
	}

	if errors.Is(runErr, batchLeaseLostError{}) || errors.Is(runErr, context.Canceled) {
		if s.logger != nil {
			s.logger.Debug("AI analyze job interrupted or lease lost", slog.String("job_id", job.JobID))
		}
		return nil
	}
	if runErr != nil {
		failJob(runErr.Error(), map[string]any{
			"processed_count": processedCount,
			"exported_count":  analyzedCount,
			"missing_count":   skippedCount,
			"failed_count":    failedCount,
		})
		return nil
	}

	extra := map[string]any{
		"requested_count": totalRequested,
		"processed_count": processedCount,
		"exported_count":  analyzedCount,
		"missing_count":   skippedCount,
		"failed_count":    failedCount,
	}
	if failedCount > 0 && analyzedCount == 0 && skippedCount == 0 {
		errMsg := firstErr
		if errMsg == "" {
			errMsg = "All gallery image analyses failed"
		}
		_ = s.galleryJobs.UpdateAndPublish(
			context.Background(),
			job.JobID,
			s.galleryJobs.TerminalUpdate("error", "completed", "Gallery AI analysis failed", &errMsg, extra),
			leaseOwner,
			"complete_gallery_ai_analyze_job",
		)
		return nil
	}
	finalMsg := fmt.Sprintf("Completed AI analysis (%d analyzed, %d skipped, %d failed)", analyzedCount, skippedCount, failedCount)
	_ = s.galleryJobs.UpdateAndPublish(
		context.Background(),
		job.JobID,
		s.galleryJobs.TerminalUpdate("success", "completed", finalMsg, nil, extra),
		leaseOwner,
		"complete_gallery_ai_analyze_job",
	)
	return nil
}
