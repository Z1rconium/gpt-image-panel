package r2

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/media"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/utils"
	settingsschema "github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/settings"
)

// SyncEntry represents one filename-unique local gallery record to compare/sync.
type SyncEntry struct {
	ID       string
	Filename string
	Bytes    int64
	SHA256   string
}

// SyncStateRow represents a confirmed remote object row written to r2_sync_state.
type SyncStateRow struct {
	Filename         string
	SHA256           string
	Bytes            int64
	Key              string
	ETag             string
	LastRemoteSeenAt string
}

// ProgressCallback receives progress maps matching Python r2/sync.py.
type ProgressCallback func(updates map[string]any)

// StateRecorder persists confirmed synced rows in SQLite r2_sync_state.
type StateRecorder func(ctx context.Context, rows []SyncStateRow) error

// SyncOptions configures one SyncGalleryToR2 execution.
type SyncOptions struct {
	TotalCount    int64
	FullReconcile bool
	DryRun        bool
	Concurrency   int
	BatchSize     int
	ImagesDir     string
	ClientFactory func(EffectiveSettings, int) S3Client
	ProgressCB    ProgressCallback
	StateRecorder StateRecorder
}

type remoteKeyLookup struct {
	keys  map[string]bool
	etags map[string]string
}

type localCandidate struct {
	entry    SyncEntry
	filename string
	path     string
	byteSize int64
	key      string
}

type candidateOutcome struct {
	candidate       localCandidate
	uploaded        bool
	skippedExisting bool
	errMsg          string
}

func localCandidatesForBatch(eff EffectiveSettings, imagesDir string, batch []SyncEntry) ([]localCandidate, SyncResult, map[string]bool) {
	candidates := make([]localCandidate, 0, len(batch))
	var res SyncResult
	candidateKeys := make(map[string]bool, len(batch))
	for _, entry := range batch {
		filename := strings.TrimSpace(entry.Filename)
		if filename == "" {
			res.MissingLocalCount++
			res.ComparedCount++
			continue
		}
		fullPath, ok := media.SafeImagePath(imagesDir, filename)
		if !ok {
			res.MissingLocalCount++
			res.ComparedCount++
			continue
		}
		info, err := os.Stat(fullPath)
		if err != nil || !info.Mode().IsRegular() {
			res.MissingLocalCount++
			res.ComparedCount++
			continue
		}
		byteSize := entry.Bytes
		if byteSize <= 0 {
			byteSize = info.Size()
		}
		key := eff.KeyPrefix + filename
		candidates = append(candidates, localCandidate{
			entry:    entry,
			filename: filename,
			path:     fullPath,
			byteSize: byteSize,
			key:      key,
		})
		candidateKeys[key] = true
		res.BytesTotal += byteSize
	}
	return candidates, res, candidateKeys
}

// remoteListSession amortizes one full prefix listing across a full
// reconcile's batches (P2-3). The store streams batches in ascending filename
// order (ORDER BY filename with a filename cursor) and S3 listings are
// ascending too, so one shared cursor walks the remote listing once instead
// of every batch re-listing the whole prefix from the first page.
type remoteListSession struct {
	client    S3Client
	bucket    string
	prefix    string
	threshold int

	buffer  []ListedObject
	token   string
	done    bool
	scanned int
	// listDenied latches a permission-denied listing: later batches fall
	// back to bounded HEADs instead of re-probing LIST each time.
	listDenied bool
}

// fill advances the shared listing until the buffer holds at least one key
// at or after minKey (or the listing is exhausted). Keys below minKey can
// never match this or a later batch — batch filenames strictly increase — so
// buffered pages ahead of the batch are dropped as they are passed.
func (s *remoteListSession) fill(ctx context.Context, minKey string) error {
	for {
		for len(s.buffer) > 0 && s.buffer[0].Key < minKey {
			s.buffer = s.buffer[1:]
		}
		if len(s.buffer) > 0 || s.done {
			return nil
		}
		page, err := s.client.ListObjectsV2(ctx, s.bucket, s.prefix, s.token, 1000)
		if err != nil {
			return err
		}
		s.scanned += len(page.Objects)
		s.buffer = append(s.buffer, page.Objects...)
		s.token = page.NextContinuationToken
		s.done = !page.IsTruncated || page.NextContinuationToken == ""
	}
}

// lookupForBatch resolves one batch's candidate keys through the shared
// listing. Because listing pages arrive in key order, keys left unresolved
// once the cursor passes the batch's max key genuinely do not exist remotely
// — the previous per-batch re-list could not tell absence from an unscanned
// page and fell back to a HEAD per key.
func (s *remoteListSession) lookupForBatch(
	ctx context.Context,
	candidateKeys map[string]bool,
	concurrency int,
) (remoteKeyLookup, error) {
	if len(candidateKeys) == 0 {
		return remoteKeyLookup{keys: map[string]bool{}}, nil
	}
	if s.listDenied {
		return headRemoteKeys(ctx, s.client, s.bucket, candidateKeys, concurrency)
	}
	minKey, maxKey := "", ""
	for k := range candidateKeys {
		if minKey == "" || k < minKey {
			minKey = k
		}
		if k > maxKey {
			maxKey = k
		}
	}
	lookup := remoteKeyLookup{
		keys:  make(map[string]bool, len(candidateKeys)),
		etags: make(map[string]string, len(candidateKeys)),
	}
	scannedAtStart := s.scanned
	thresholdHit := false
	for {
		if err := s.fill(ctx, minKey); err != nil {
			if isListingPermissionError(err) {
				s.listDenied = true
				return headRemoteKeys(ctx, s.client, s.bucket, candidateKeys, concurrency)
			}
			return lookup, err
		}
		if len(s.buffer) == 0 || s.buffer[0].Key > maxKey {
			// The cursor passed the batch range: unresolved candidates are
			// genuinely absent.
			break
		}
		for len(s.buffer) > 0 && s.buffer[0].Key <= maxKey {
			obj := s.buffer[0]
			s.buffer = s.buffer[1:]
			if candidateKeys[obj.Key] {
				lookup.keys[obj.Key] = true
				if obj.ETag != "" {
					lookup.etags[obj.Key] = obj.ETag
				}
			}
		}
		if s.done && len(s.buffer) == 0 {
			break
		}
		if !s.done && s.scanned-scannedAtStart >= s.threshold {
			// Bounded fallback: this batch's range spans a huge remote set,
			// so HEAD the unresolved keys instead of listing onward.
			thresholdHit = true
			break
		}
	}
	if thresholdHit {
		unresolved := make(map[string]bool)
		for k := range candidateKeys {
			if !lookup.keys[k] {
				unresolved[k] = true
			}
		}
		if len(unresolved) > 0 {
			resolved, err := headRemoteKeys(ctx, s.client, s.bucket, unresolved, concurrency)
			if err != nil {
				return lookup, err
			}
			for k, v := range resolved.keys {
				lookup.keys[k] = v
			}
			for k, v := range resolved.etags {
				lookup.etags[k] = v
			}
		}
	}
	return lookup, nil
}

func isListingPermissionError(err error) bool {
	return err != nil && strings.Contains(err.Error(), "HTTP 403")
}

func headRemoteKeys(
	ctx context.Context,
	client S3Client,
	bucket string,
	candidateKeys map[string]bool,
	concurrency int,
) (remoteKeyLookup, error) {
	lookup := remoteKeyLookup{
		keys:  make(map[string]bool),
		etags: make(map[string]string),
	}
	if len(candidateKeys) == 0 {
		return lookup, nil
	}
	var mu sync.Mutex
	eg, gCtx := errgroup.WithContext(ctx)
	eg.SetLimit(concurrency)
	for key := range candidateKeys {
		// Stop enqueueing once the group failed: queued calls would still fire
		// HEAD requests against a remote that already reported an error.
		if gCtx.Err() != nil {
			break
		}
		k := key
		eg.Go(func() error {
			if gCtx.Err() != nil {
				return gCtx.Err()
			}
			etag, err := client.HeadObject(gCtx, bucket, k)
			if errors.Is(err, ErrObjectNotFound) {
				return nil
			}
			if err != nil {
				return err
			}
			mu.Lock()
			lookup.keys[k] = true
			if etag != "" {
				lookup.etags[k] = etag
			}
			mu.Unlock()
			return nil
		})
	}
	if err := eg.Wait(); err != nil {
		return remoteKeyLookup{}, err
	}
	return lookup, nil
}

func metadataForEntry(entry SyncEntry, byteSize int64) map[string]string {
	m := make(map[string]string)
	if id := strings.TrimSpace(entry.ID); id != "" {
		m["gallery-id"] = id
	}
	if sha := strings.TrimSpace(entry.SHA256); sha != "" {
		m["sha256"] = sha
	}
	if byteSize > 0 {
		m["bytes"] = strconv.FormatInt(byteSize, 10)
	}
	return m
}

// SyncGalleryToR2 reconciles local gallery files against Cloudflare R2 matching backend/app/integrations/r2/sync.py.
func SyncGalleryToR2(
	ctx context.Context,
	cfg *config.Config,
	rawSettings settingsschema.R2BackupSettings,
	batches <-chan []SyncEntry,
	opts SyncOptions,
) (SyncResult, error) {
	eff, err := ResolveBackupSettings(ctx, cfg, rawSettings, true, true, nil)
	if err != nil {
		return SyncResult{}, err
	}
	concurrency := NormalizeConcurrency(opts.Concurrency)
	var client S3Client
	if opts.ClientFactory != nil {
		client = opts.ClientFactory(eff, concurrency)
	} else {
		client = NewHTTPS3Client(eff, concurrency, nil)
	}

	knownTotal := max(int64(0), opts.TotalCount)
	res := SyncResult{TotalCount: knownTotal}
	var errorsList []string

	// publishSnapshot reports progress from a snapshot of the counters, so
	// concurrent upload workers can publish outside the result mutex: the
	// callback chain may run DB updates and SSE broadcasts and must never
	// stall other workers holding the lock.
	publishSnapshot := func(vals SyncResult, stage, message, lastFilename string) {
		if opts.ProgressCB == nil {
			return
		}
		progress := 100
		if vals.TotalCount > 0 {
			ratio := float64(min(vals.ComparedCount, vals.TotalCount)) / float64(vals.TotalCount)
			progress = int(math.RoundToEven(ratio * 100.0))
		}
		updates := map[string]any{
			"stage":                  stage,
			"message":                message,
			"progress":               progress,
			"total_count":            vals.TotalCount,
			"compared_count":         vals.ComparedCount,
			"uploaded_count":         vals.UploadedCount,
			"pending_upload_count":   vals.PendingUploadCount,
			"skipped_existing_count": vals.SkippedExistingCount,
			"missing_local_count":    vals.MissingLocalCount,
			"failed_count":           vals.FailedCount,
			"bytes_total":            vals.BytesTotal,
			"bytes_uploaded":         vals.BytesUploaded,
		}
		if lastFilename != "" {
			updates["last_filename"] = lastFilename
		}
		opts.ProgressCB(updates)
	}

	publish := func(stage, message, lastFilename string) {
		publishSnapshot(res, stage, message, lastFilename)
	}

	// P2-3: full reconcile shares one listing cursor across batches; the
	// previous per-batch re-list turned a 100k-file sync into one full
	// remote listing per 500-file batch.
	var listing *remoteListSession
	if opts.FullReconcile {
		listing = &remoteListSession{
			client:    client,
			bucket:    eff.BucketName,
			prefix:    eff.KeyPrefix,
			threshold: RemoteListingFallbackThreshold,
		}
	}

	publish("preparing", "Preparing local gallery candidates", "")

	for batch := range batches {
		if ctx.Err() != nil {
			return res, ctx.Err()
		}
		candidates, batchRes, candidateKeys := localCandidatesForBatch(eff, opts.ImagesDir, batch)
		res.MissingLocalCount += batchRes.MissingLocalCount
		res.ComparedCount += batchRes.ComparedCount
		res.BytesTotal += batchRes.BytesTotal
		if knownTotal <= 0 {
			res.TotalCount += int64(len(candidates)) + batchRes.MissingLocalCount
		}

		if len(candidates) == 0 {
			publish("comparing", fmt.Sprintf("Compared %d gallery image(s)", res.ComparedCount), "")
			continue
		}

		publish("listing_remote", "Checking existing R2 objects", "")
		var remoteKeys remoteKeyLookup
		if listing != nil {
			remoteKeys, err = listing.lookupForBatch(ctx, candidateKeys, concurrency)
		} else {
			remoteKeys, err = headRemoteKeys(ctx, client, eff.BucketName, candidateKeys, concurrency)
		}
		if err != nil {
			return res, err
		}
		publish("comparing", "Comparing local gallery with R2 objects", "")

		if opts.DryRun {
			for _, cand := range candidates {
				if remoteKeys.keys[cand.key] {
					res.SkippedExistingCount++
				} else {
					res.PendingUploadCount++
				}
				res.comparedInc(&res)
				publish("preflight", fmt.Sprintf("Compared %d gallery image(s)", res.ComparedCount), "")
			}
			publish("checkpoint", "Checkpoint after "+candidates[len(candidates)-1].filename, candidates[len(candidates)-1].filename)
			continue
		}

		confirmedRows := make([]SyncStateRow, 0, len(candidates))
		var mu sync.Mutex
		eg, gCtx := errgroup.WithContext(ctx)
		eg.SetLimit(concurrency)

		for _, c := range candidates {
			// Stop enqueueing uploads once the group is cancelled: the queue
			// slots would otherwise keep workers issuing PUTs for a dead sync.
			if gCtx.Err() != nil {
				break
			}
			cand := c
			eg.Go(func() error {
				if gCtx.Err() != nil {
					return gCtx.Err()
				}
				var outcome candidateOutcome
				mu.Lock()
				alreadyRemote := remoteKeys.keys[cand.key]
				mu.Unlock()
				if alreadyRemote {
					outcome = candidateOutcome{candidate: cand, skippedExisting: true}
				} else {
					ct := media.ImageContentTypeForFilename(filepath.Base(cand.path))
					meta := metadataForEntry(cand.entry, cand.byteSize)
					if uerr := client.PutObjectFile(gCtx, eff.BucketName, cand.key, cand.path, ct, meta); uerr != nil {
						outcome = candidateOutcome{candidate: cand, errMsg: uerr.Error()}
					} else {
						outcome = candidateOutcome{candidate: cand, uploaded: true}
					}
				}

				mu.Lock()
				nowStr := utils.UTCNow(time.Now().UTC())
				if outcome.skippedExisting {
					res.SkippedExistingCount++
					confirmedRows = append(confirmedRows, SyncStateRow{
						Filename:         outcome.candidate.filename,
						SHA256:           strings.TrimSpace(outcome.candidate.entry.SHA256),
						Bytes:            outcome.candidate.byteSize,
						Key:              outcome.candidate.key,
						ETag:             remoteKeys.etags[outcome.candidate.key],
						LastRemoteSeenAt: nowStr,
					})
				} else if outcome.uploaded {
					remoteKeys.keys[outcome.candidate.key] = true
					res.UploadedCount++
					res.BytesUploaded += outcome.candidate.byteSize
					confirmedRows = append(confirmedRows, SyncStateRow{
						Filename:         outcome.candidate.filename,
						SHA256:           strings.TrimSpace(outcome.candidate.entry.SHA256),
						Bytes:            outcome.candidate.byteSize,
						Key:              outcome.candidate.key,
						LastRemoteSeenAt: nowStr,
					})
				} else {
					res.FailedCount++
					// Keep only the samples shown in the final error; the
					// total count is carried by res.FailedCount.
					if len(errorsList) < maxSyncErrorSamples {
						errorsList = append(errorsList, outcome.candidate.filename+": "+outcome.errMsg)
					}
				}
				res.ComparedCount++
				snap := res
				mu.Unlock()
				publishSnapshot(snap, "uploading", fmt.Sprintf("Compared %d gallery image(s)", snap.ComparedCount), "")
				return nil
			})
		}
		if err := eg.Wait(); err != nil {
			return res, err
		}
		if ctx.Err() != nil {
			// The enqueue loop above may have stopped early on cancellation;
			// never report such a batch (or the whole sync) as completed.
			return res, ctx.Err()
		}

		publish("checkpoint", "Checkpoint after "+candidates[len(candidates)-1].filename, candidates[len(candidates)-1].filename)

		if opts.StateRecorder != nil && len(confirmedRows) > 0 {
			if serr := opts.StateRecorder(ctx, confirmedRows); serr != nil {
				// Count the rows as failed: "uploaded remotely, state missing
				// locally" would silently drift on the next comparison pass.
				res.FailedCount += int64(len(confirmedRows))
				errorsList = append(errorsList, fmt.Sprintf("state recorder: %v", serr))
			}
		}
	}

	if res.FailedCount > 0 {
		sample := errorsList
		more := res.FailedCount - int64(len(sample))
		if more > 0 {
			suffix := fmt.Sprintf("; %d more", more)
			sample = append(append([]string{}, sample...), suffix)
		}
		return res, &SyncError{
			Message: fmt.Sprintf("R2 sync failed for %d image(s): %s", res.FailedCount, strings.Join(sample, "; ")),
			Result:  res,
		}
	}

	publish("completed", "R2 sync completed", "")
	return res, nil
}

func (r *SyncResult) comparedInc(_ *SyncResult) {
	r.ComparedCount++
}
