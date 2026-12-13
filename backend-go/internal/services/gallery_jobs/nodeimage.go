package galleryjobs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math"
	"os"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/media"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/utils"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/nodeimage"
	galleryschema "github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/gallery"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/coordination"
)

// InspectNodeImageFile verifies path is a regular readable file before uploading to NodeImage.
func InspectNodeImageFile(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return domainNotFound("Image file not found")
		}
		return domainNotFound("Image file could not be read")
	}
	if !info.Mode().IsRegular() {
		return domainNotFound("Image file not found")
	}
	f, err := os.Open(path)
	if err != nil {
		return domainNotFound("Image file could not be read")
	}
	defer func() { _ = f.Close() }()
	var buf [1]byte
	if _, err := f.Read(buf[:]); err != nil && !errors.Is(err, io.EOF) {
		return domainNotFound("Image file could not be read")
	}
	return nil
}

// InspectNodeImageBatchFile validates path existence, size bounds, and readability for batch NodeImage jobs.
func InspectNodeImageBatchFile(path string, maxFileMB int) error {
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return domainNotFound("Image file not found")
		}
		return domainNotFound("Image file could not be read")
	}
	if !info.Mode().IsRegular() {
		return domainNotFound("Image file not found")
	}
	maxBytes := int64(max(0, maxFileMB)) * 1024 * 1024
	if info.Size() > maxBytes {
		return domainNotFound(fmt.Sprintf("Image file is too large. Max size is %d MB", max(0, maxFileMB)))
	}
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return domainNotFound("Image file not found")
		}
		return domainNotFound("Image file could not be read")
	}
	defer func() { _ = f.Close() }()
	var buf [1]byte
	if _, err := f.Read(buf[:]); err != nil && !errors.Is(err, io.EOF) {
		return domainNotFound("Image file could not be read")
	}
	if info.Size() <= 0 {
		return domainNotFound("Image file is empty")
	}
	return nil
}

// ReserveNodeImageUploadJob reserves capacity and inserts a queued "nodeimage_upload" job.
func (s *Service) ReserveNodeImageUploadJob(ctx context.Context, ids []string, missingIDs []string) (*coordination.GalleryJob, error) {
	now := s.now()
	nowStr := utils.UTCNow(now)
	stage := "queued"
	msg := "Queued NodeImage upload"
	reqIDs := make([]any, 0, len(ids))
	for _, id := range ids {
		if id != "" {
			reqIDs = append(reqIDs, id)
		}
	}
	initialResults := make([]any, 0, len(missingIDs))
	missingErr := "Gallery entry not found"
	for _, id := range missingIDs {
		if id != "" {
			initialResults = append(initialResults, nodeImageResultItem(id, nil, "error", nil, nil, &missingErr))
		}
	}
	procCount := int64(len(initialResults))
	failCount := int64(len(initialResults))
	reqCount := int64(len(reqIDs))
	pct := int(math.RoundToEven(float64(procCount) / float64(max(int64(1), reqCount)) * 100.0))
	job := &coordination.GalleryJob{
		JobID:          randomHex(16),
		Kind:           KindNodeImageUpload,
		Status:         "queued",
		Stage:          &stage,
		Message:        &msg,
		Progress:       pct,
		RequestedCount: reqCount,
		ProcessedCount: procCount,
		UploadedCount:  0,
		FailedCount:    failCount,
		CreatedAt:      nowStr,
		UpdatedAt:      nowStr,
		Payload: map[string]any{
			"ids":              reqIDs,
			"results":          initialResults,
			"cancel_requested": false,
		},
	}
	reserved, err := s.coord.ReserveGalleryJobCapacity(ctx, job, JobKinds[KindNodeImageUpload].CountedKinds, MaxActiveNodeImageUploadJobs, now)
	if err != nil {
		return nil, err
	}
	if reserved == nil {
		activeCount, _ := s.coord.CountActiveGalleryJobs(ctx, KindNodeImageUpload, now)
		return nil, domainRateLimited(fmt.Sprintf("Too many active NodeImage upload jobs (%d). Please wait for the existing upload to complete.", activeCount))
	}
	return reserved, nil
}

func nodeImageResultItem(imageID string, filename *string, status string, urlStr, md, errStr *string) map[string]any {
	return map[string]any{
		"image_id": imageID,
		"filename": filename,
		"status":   status,
		"url":      urlStr,
		"markdown": md,
		"error":    errStr,
	}
}

// RunNodeImageUploadJob executes one claimed "nodeimage_upload" job with auth probe, bounded concurrency, and cancellation.
func (s *Service) RunNodeImageUploadJob(ctx context.Context, job *coordination.GalleryJob, leaseOwner string) error {
	cfg := s.cfgStore.Load()
	payload := maps.Clone(job.Payload)
	if payload == nil {
		payload = map[string]any{}
	}
	ids, _ := extractNodeImageResults(payload)
	reqCount := max(job.RequestedCount, int64(len(ids)))

	failJob := func(errMsg string, message string) error {
		s.updateAndPublish(ctx, job.JobID, s.TerminalUpdate("error", "error", message, &errMsg, map[string]any{
			"requested_count": reqCount,
			"payload":         payload,
		}), leaseOwner, "fail_nodeimage_upload_job")
		return nil
	}

	rawSettings, err := s.settings.LoadNodeImageSettings(ctx)
	if err != nil {
		if isContextError(err) {
			return err
		}
		if s.logger != nil {
			s.logger.Error("Unexpected NodeImage upload settings failure", slog.String("job_id", job.JobID), slog.String("error", err.Error()))
		}
		return failJob("NodeImage upload job failed", "NodeImage upload job failed")
	}

	effective, err := nodeimage.ResolveSettings(cfg, rawSettings, true)
	if err != nil {
		return failJob(s.redactError(err), "NodeImage upload failed")
	}

	entries, err := s.gallery.GetGalleryEntriesByIDs(ctx, ids)
	if err != nil {
		if isContextError(err) {
			return err
		}
		return failJob("NodeImage upload job failed", "NodeImage upload job failed")
	}
	byID := make(map[string]galleryschema.GalleryEntry, len(entries))
	for _, e := range entries {
		byID[e.ID] = e
	}

	resultsByID := make(map[string]map[string]any, len(ids))
	type uploadCandidate struct {
		imageID  string
		filename string
		path     string
	}
	var uploadables []uploadCandidate

	for _, id := range ids {
		entry, ok := byID[id]
		if !ok {
			e := "Gallery entry not found"
			resultsByID[id] = nodeImageResultItem(id, nil, "error", nil, nil, &e)
			continue
		}
		fn := entry.Filename
		p, safeOK := media.SafeImagePath(cfg.ImagesDir, fn)
		if !safeOK {
			e := "Image file not found"
			resultsByID[id] = nodeImageResultItem(id, &fn, "error", nil, nil, &e)
			continue
		}
		if err := InspectNodeImageBatchFile(p, cfg.MaxFileSizeMB); err != nil {
			e := err.Error()
			resultsByID[id] = nodeImageResultItem(id, &fn, "error", nil, nil, &e)
			continue
		}
		uploadables = append(uploadables, uploadCandidate{imageID: id, filename: fn, path: p})
	}

	var mu sync.Mutex
	var authFailedMsg string
	cancelRequested := false
	if cr, _ := payload["cancel_requested"].(bool); cr {
		cancelRequested = true
	}

	buildOrderedResults := func() ([]any, int64, int64, int64, int64) {
		mu.Lock()
		defer mu.Unlock()
		ordered := make([]any, 0, len(ids))
		var uploaded, failed, cancelled int64
		for _, id := range ids {
			item, ok := resultsByID[id]
			if !ok {
				continue
			}
			ordered = append(ordered, item)
			switch item["status"] {
			case "ok":
				uploaded++
			case "error":
				failed++
			case "cancelled":
				cancelled++
			}
		}
		return ordered, int64(len(ordered)), uploaded, failed, cancelled
	}

	persistProgress := func(stage, msg string, force bool) {
		ordered, proc, up, fail, _ := buildOrderedResults()
		pct := 100
		if reqCount > 0 {
			pct = min(99, int(math.RoundToEven(float64(min(proc, reqCount))/float64(reqCount)*100.0)))
		}
		// Concurrent upload workers reach this via the progress throttler,
		// which runs its emit callback outside its own lock: snapshot the
		// shared payload under mu, then publish without holding it.
		mu.Lock()
		payload["results"] = ordered
		payloadSnapshot := maps.Clone(payload)
		mu.Unlock()
		if force {
			upd := s.updateAndPublish(ctx, job.JobID, map[string]any{
				"stage":           stage,
				"message":         msg,
				"progress":        pct,
				"requested_count": reqCount,
				"processed_count": proc,
				"uploaded_count":  up,
				"failed_count":    fail,
				"payload":         payloadSnapshot,
			}, leaseOwner, "progress_nodeimage_upload_job")
			if upd != nil {
				if cr, _ := upd.Payload["cancel_requested"].(bool); cr {
					mu.Lock()
					cancelRequested = true
					mu.Unlock()
				}
			}
			return
		}
		_, _ = s.coord.UpdateGalleryJobProgress(ctx, job.JobID, map[string]any{
			"stage":           stage,
			"message":         msg,
			"progress":        pct,
			"requested_count": reqCount,
			"processed_count": proc,
			"uploaded_count":  up,
			"failed_count":    fail,
			"payload":         payloadSnapshot,
		}, leaseOwner, s.now())
	}

	isCancelSet := func() bool {
		mu.Lock()
		c := cancelRequested
		mu.Unlock()
		if c {
			return true
		}
		cur, gErr := s.coord.GetGalleryJob(ctx, KindNodeImageUpload, job.JobID)
		if gErr == nil && cur != nil {
			if cr, _ := cur.Payload["cancel_requested"].(bool); cr {
				mu.Lock()
				cancelRequested = true
				mu.Unlock()
				return true
			}
		}
		return false
	}

	uploadOne := func(uCtx context.Context, cand uploadCandidate) {
		if isCancelSet() {
			e := "Cancelled before upload"
			mu.Lock()
			resultsByID[cand.imageID] = nodeImageResultItem(cand.imageID, &cand.filename, "cancelled", nil, nil, &e)
			mu.Unlock()
			return
		}
		if err := InspectNodeImageBatchFile(cand.path, cfg.MaxFileSizeMB); err != nil {
			e := err.Error()
			mu.Lock()
			resultsByID[cand.imageID] = nodeImageResultItem(cand.imageID, &cand.filename, "error", nil, nil, &e)
			mu.Unlock()
			return
		}
		res, err := s.nodeImageClient.UploadImageFile(uCtx, cand.path, cand.filename, effective)
		if err == nil {
			uStr := res.URL
			mdStr := res.Markdown
			mu.Lock()
			resultsByID[cand.imageID] = nodeImageResultItem(cand.imageID, &cand.filename, "ok", &uStr, &mdStr, nil)
			mu.Unlock()
			return
		}
		var authErr *nodeimage.AuthError
		var upErr *nodeimage.UploadError
		var cfgErr *nodeimage.ConfigurationError
		switch {
		case errors.As(err, &authErr):
			e := s.redactError(authErr)
			mu.Lock()
			authFailedMsg = e
			resultsByID[cand.imageID] = nodeImageResultItem(cand.imageID, &cand.filename, "error", nil, nil, &e)
			mu.Unlock()
		case errors.As(err, &cfgErr):
			e := s.redactError(cfgErr)
			mu.Lock()
			resultsByID[cand.imageID] = nodeImageResultItem(cand.imageID, &cand.filename, "error", nil, nil, &e)
			mu.Unlock()
		case errors.As(err, &upErr):
			e := s.redactError(upErr)
			mu.Lock()
			resultsByID[cand.imageID] = nodeImageResultItem(cand.imageID, &cand.filename, "error", nil, nil, &e)
			mu.Unlock()
		default:
			if s.logger != nil {
				s.logger.Error("Unexpected NodeImage upload failure",
					slog.String("job_id", job.JobID),
					slog.String("image_id", cand.imageID),
					slog.String("error", s.redactError(err)),
				)
			}
			e := "Unexpected upload failure"
			mu.Lock()
			resultsByID[cand.imageID] = nodeImageResultItem(cand.imageID, &cand.filename, "error", nil, nil, &e)
			mu.Unlock()
		}
	}

	s.updateAndPublish(ctx, job.JobID, map[string]any{
		"stage":           "uploading",
		"message":         "Uploading images to NodeImage",
		"progress":        0,
		"requested_count": reqCount,
	}, leaseOwner, "start_nodeimage_upload_job")

	// Auth probe on the first candidate serially before launching concurrent uploads.
	if len(uploadables) > 0 && !isCancelSet() {
		uploadOne(ctx, uploadables[0])
		persistProgress("uploading", "Uploading images to NodeImage", true)
		mu.Lock()
		authErrStr := authFailedMsg
		mu.Unlock()
		if authErrStr != "" {
			mu.Lock()
			for _, rem := range uploadables[1:] {
				if _, exists := resultsByID[rem.imageID]; !exists {
					e := authErrStr
					fn := rem.filename
					resultsByID[rem.imageID] = nodeImageResultItem(rem.imageID, &fn, "error", nil, nil, &e)
				}
			}
			mu.Unlock()
			ordered, proc, up, fail, _ := buildOrderedResults()
			payload["results"] = ordered
			s.updateAndPublish(ctx, job.JobID, s.TerminalUpdate("partial_failure", "completed", "NodeImage upload completed with failures", nil, map[string]any{
				"requested_count": reqCount,
				"processed_count": proc,
				"uploaded_count":  up,
				"failed_count":    fail,
				"payload":         maps.Clone(payload),
			}), leaseOwner, "fail_nodeimage_auth")
			return nil
		}

		// Upload remaining items with bounded concurrency.
		if len(uploadables) > 1 {
			conc := max(1, min(8, cfg.NodeImageUploadConcurrency))
			throttler := newProgressThrottler(func(u map[string]any) {
				stageStr, _ := u["stage"].(string)
				msgStr, _ := u["message"].(string)
				persistProgress(stageStr, msgStr, true)
			})
			eg, gCtx := errgroup.WithContext(ctx)
			eg.SetLimit(conc)
			for _, c := range uploadables[1:] {
				cand := c
				eg.Go(func() error {
					uploadOne(gCtx, cand)
					if isCancelSet() {
						throttler.Emit(map[string]any{"stage": "cancelling", "message": "Cancelling NodeImage upload"}, false)
					} else {
						throttler.Emit(map[string]any{"stage": "uploading", "message": "Uploading images to NodeImage"}, false)
					}
					return nil
				})
			}
			_ = eg.Wait()
		}
	}

	// Fill any unvisited items as cancelled if cancellation was requested.
	if isCancelSet() {
		mu.Lock()
		for _, id := range ids {
			if _, exists := resultsByID[id]; !exists {
				var fnPtr *string
				if e, ok := byID[id]; ok && e.Filename != "" {
					fn := e.Filename
					fnPtr = &fn
				}
				errMsg := "Cancelled before upload"
				resultsByID[id] = nodeImageResultItem(id, fnPtr, "cancelled", nil, nil, &errMsg)
			}
		}
		mu.Unlock()
	}

	ordered, proc, up, fail, cancelled := buildOrderedResults()
	payload["results"] = ordered
	var finalStatus, finalStage, finalMsg string
	var finalErr *string

	switch {
	case isCancelSet() || cancelled > 0:
		finalStatus = "cancelled"
		finalStage = "cancelled"
		finalMsg = "NodeImage upload cancelled"
	case fail == 0:
		finalStatus = "success"
		finalStage = "completed"
		finalMsg = "NodeImage upload complete"
	default:
		finalStatus = "partial_failure"
		finalStage = "completed"
		finalMsg = "NodeImage upload completed with failures"
	}

	s.updateAndPublish(ctx, job.JobID, s.TerminalUpdate(finalStatus, finalStage, finalMsg, finalErr, map[string]any{
		"requested_count": reqCount,
		"processed_count": proc,
		"uploaded_count":  up,
		"failed_count":    fail,
		"payload":         maps.Clone(payload),
	}), leaseOwner, "finish_nodeimage_upload_job")
	return nil
}

func slogAttrStr(k, v string) slog.Attr         { return slog.String(k, v) }
func slogAttrBool(k string, v bool) slog.Attr   { return slog.Bool(k, v) }
func slogAttrInt64(k string, v int64) slog.Attr { return slog.Int64(k, v) }
func timeNowUTC() time.Time                     { return time.Now().UTC() }

// Avoid unused import check on config in nodeimage.go if cfg fields used directly.
var _ *config.Config
