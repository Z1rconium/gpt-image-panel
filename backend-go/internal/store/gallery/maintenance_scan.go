package gallery

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/media"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/db"
)

const (
	// gcReadDirBatch bounds the directory entries held in memory while one
	// open handle streams a directory through repeated ReadDir calls.
	gcReadDirBatch = 256
	// gcCycleTimeBudget bounds one full GC cycle (images + thumbnails passes).
	// A cycle that hits the budget stops early and the next cycle restarts
	// from the top of each directory; that is safe because referenced files
	// never consume the per-batch candidate budget.
	gcCycleTimeBudget = 60 * time.Second
	// gcThumbDigestLen is the hex digest length media.ThumbnailFilenameForImage
	// appends to the sanitized source stem.
	gcThumbDigestLen = 12
)

// gcScanKind selects the file filter and reference columns for one pass.
type gcScanKind int

const (
	gcScanImages gcScanKind = iota
	gcScanThumbnails
)

// gcDeleteGate reports whether deletions may proceed. When it returns false
// the scan only observes candidates; the maintenance service closes the gate
// after losing the GC lease so an unowned pass never deletes files.
type gcDeleteGate func() bool

// gcScanPlan describes one streaming pass over a single directory.
type gcScanPlan struct {
	resolvedDir string
	kind        gcScanKind
	cutoff      time.Time
	batchSize   int
	deadline    time.Time
	canDelete   gcDeleteGate
	// skipWebP yields .webp entries to the thumbnails pass when the images and
	// thumbnails directories coincide; only the thumbnails pass applies the
	// full thumbnail protection set, so the images pass must not touch them.
	skipWebP bool
}

func (p gcScanPlan) matchExtension(name string) bool {
	ext := strings.ToLower(filepath.Ext(name))
	if p.kind == gcScanThumbnails {
		return ext == media.ThumbnailExtension
	}
	if p.skipWebP && ext == media.ThumbnailExtension {
		return false
	}
	return media.ImageFileExtensions[ext]
}

// safePath resolves name inside the pass directory with the media helpers.
func (p gcScanPlan) safePath(name string) (string, bool) {
	if p.kind == gcScanThumbnails {
		path, ok, _ := media.SafeThumbnailPathInResolvedDir(p.resolvedDir, name)
		return path, ok
	}
	return media.SafeImagePathInResolvedDir(p.resolvedDir, name)
}

// CleanupOrphanGalleryFiles removes unreferenced images and thumbnails older
// than ttlSeconds. One call iterates each directory end to end with a single
// open handle per pass, resolving references in per-batch lookups.
func (s *Store) CleanupOrphanGalleryFiles(ctx context.Context, ttlSeconds, batchSize int, now time.Time) (OrphanGCStats, error) {
	return s.cleanupOrphanGalleryFilesGate(ctx, ttlSeconds, batchSize, now, nil)
}

// CleanupOrphanGalleryFilesWithGate is CleanupOrphanGalleryFiles with every
// deletion additionally gated on canDelete. When the gate returns false the
// scan keeps observing candidates but deletes nothing, letting the caller
// stop deleting after losing ownership without aborting the pass abruptly.
func (s *Store) CleanupOrphanGalleryFilesWithGate(ctx context.Context, ttlSeconds, batchSize int, now time.Time, canDelete func() bool) (OrphanGCStats, error) {
	return s.cleanupOrphanGalleryFilesGate(ctx, ttlSeconds, batchSize, now, canDelete)
}

func (s *Store) cleanupOrphanGalleryFilesGate(ctx context.Context, ttlSeconds, batchSize int, now time.Time, canDelete gcDeleteGate) (OrphanGCStats, error) {
	if ttlSeconds < 0 {
		ttlSeconds = DefaultOrphanFileTTLSeconds
	}
	if batchSize <= 0 {
		batchSize = DefaultOrphanGCBatchSize
	}
	cfg := s.db.Config()
	cutoff := now.Add(-time.Duration(ttlSeconds) * time.Second)
	var stats OrphanGCStats

	resolvedImages, imagesOK := media.ResolveSafeDir(cfg.ImagesDir)
	resolvedThumbs, thumbsOK := media.ResolveSafeDir(cfg.ThumbnailsDir)
	if !imagesOK && !thumbsOK {
		return stats, nil
	}
	sameDir := imagesOK && thumbsOK && resolvedImages == resolvedThumbs

	// Each pass gets its own time budget so a huge images directory cannot
	// starve the thumbnails pass (independent quotas and progress).
	imagesPlan := gcScanPlan{
		resolvedDir: resolvedImages,
		kind:        gcScanImages,
		cutoff:      cutoff,
		batchSize:   batchSize,
		deadline:    time.Now().Add(gcCycleTimeBudget),
		canDelete:   canDelete,
		skipWebP:    sameDir,
	}
	if err := s.gcScanPass(ctx, imagesPlan, &stats); err != nil {
		if ctx.Err() != nil {
			return stats, nil
		}
		return stats, err
	}
	if !thumbsOK {
		return stats, nil
	}
	thumbsPlan := gcScanPlan{
		resolvedDir: resolvedThumbs,
		kind:        gcScanThumbnails,
		cutoff:      cutoff,
		batchSize:   batchSize,
		deadline:    time.Now().Add(gcCycleTimeBudget),
		canDelete:   canDelete,
	}
	if err := s.gcScanPass(ctx, thumbsPlan, &stats); err != nil {
		if ctx.Err() != nil {
			return stats, nil
		}
		return stats, err
	}
	return stats, nil
}

// gcScanPass streams one directory with a single open handle until EOF,
// cancellation, or the cycle deadline. The OS traversal order is never used
// as a cursor: a pass that stops early is simply redone from the top by the
// next cycle, which is cheap because referenced files consume no budget.
func (s *Store) gcScanPass(ctx context.Context, plan gcScanPlan, stats *OrphanGCStats) error {
	if plan.resolvedDir == "" || plan.batchSize <= 0 {
		return nil
	}
	handle, err := os.Open(plan.resolvedDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	defer func() { _ = handle.Close() }()

	candidates := make([]string, 0, plan.batchSize)
	flush := func() error {
		if len(candidates) == 0 {
			return nil
		}
		err := s.gcProcessBatch(ctx, plan, candidates, stats)
		candidates = candidates[:0]
		return err
	}

	for {
		if err := ctx.Err(); err != nil {
			return nil
		}
		if time.Now().After(plan.deadline) {
			return nil
		}
		entries, readErr := handle.ReadDir(gcReadDirBatch)
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return readErr
		}
		for _, entry := range entries {
			if entry.IsDir() || !plan.matchExtension(entry.Name()) {
				continue
			}
			candidates = append(candidates, entry.Name())
			if len(candidates) >= plan.batchSize {
				if err := flush(); err != nil {
					return err
				}
			}
		}
		if readErr != nil {
			// io.EOF: the directory is fully consumed.
			return flush()
		}
	}
}

// gcProcessBatch resolves references for exactly the given candidate names,
// then deletes the ones that pass the TTL, reference and identity checks.
func (s *Store) gcProcessBatch(ctx context.Context, plan gcScanPlan, names []string, stats *OrphanGCStats) error {
	stats.Scanned += len(names)

	protected, err := s.gcProtectedNames(ctx, plan.kind, names)
	if err != nil {
		return err
	}

	type gcDeletable struct {
		name    string
		size    int64
		modTime time.Time
	}
	deletable := make([]gcDeletable, 0, len(names))
	for _, name := range names {
		if protected[name] {
			continue
		}
		path, ok := plan.safePath(name)
		if !ok {
			continue
		}
		info, statErr := os.Stat(path)
		if statErr != nil || !info.Mode().IsRegular() {
			continue
		}
		if !info.ModTime().Before(plan.cutoff) {
			continue
		}
		deletable = append(deletable, gcDeletable{name: name, size: info.Size(), modTime: info.ModTime()})
	}
	if len(deletable) == 0 {
		return nil
	}

	// Short read just before unlink: re-check references for exactly the
	// deletable names so a reference added since the first lookup wins. On
	// uncertainty the whole batch keeps its files.
	deletableNames := make([]string, 0, len(deletable))
	for _, c := range deletable {
		deletableNames = append(deletableNames, c.name)
	}
	stillProtected, err := s.gcProtectedNames(ctx, plan.kind, deletableNames)
	if err != nil {
		return err
	}

	for _, c := range deletable {
		if err := ctx.Err(); err != nil {
			return nil
		}
		if plan.canDelete != nil && !plan.canDelete() {
			// Ownership lost: observe only, never delete.
			continue
		}
		path, ok := plan.safePath(c.name)
		if !ok {
			continue
		}
		info, statErr := os.Stat(path)
		if statErr != nil || !info.Mode().IsRegular() {
			continue
		}
		if info.Size() != c.size || !info.ModTime().Equal(c.modTime) {
			continue
		}
		if !info.ModTime().Before(plan.cutoff) {
			continue
		}
		if stillProtected[c.name] {
			continue
		}
		if err := os.Remove(path); err != nil {
			if !os.IsNotExist(err) {
				stats.Failed++
			}
			continue
		}
		if plan.kind == gcScanImages {
			stats.RemovedImages++
		} else {
			stats.RemovedThumbnails++
		}
	}
	return nil
}

// gcProtectedNames returns the subset of names that must not be deleted,
// resolved with batched IN lookups against gallery_entries for exactly the
// given candidates. gallery_entries.filename is checked for every candidate
// (covering gallery images that share the thumbnails directory), and the
// thumbnail pass additionally checks the thumbnail_filename column plus the
// derived thumbnail names of referenced source images.
func (s *Store) gcProtectedNames(ctx context.Context, kind gcScanKind, names []string) (map[string]bool, error) {
	var protected map[string]bool
	err := s.db.Read(ctx, func(conn *sql.Conn) error {
		// Reset on every invocation: Read may re-run fn after SQLITE_BUSY.
		protected = make(map[string]bool, len(names))
		for _, chunk := range db.IterSQLiteInChunks(names, db.DefaultInClauseChunkSize) {
			placeholders := strings.Repeat("?,", len(chunk)-1) + "?"
			args := make([]any, len(chunk))
			for i, name := range chunk {
				args[i] = name
			}
			if err := gcCollectColumn(ctx, conn,
				`SELECT DISTINCT filename FROM gallery_entries WHERE filename IN (`+placeholders+`)`,
				args, protected); err != nil {
				return err
			}
			if kind != gcScanThumbnails {
				continue
			}
			if err := gcCollectColumn(ctx, conn,
				`SELECT DISTINCT thumbnail_filename FROM gallery_entries WHERE thumbnail_filename IN (`+placeholders+`)`,
				args, protected); err != nil {
				return err
			}
		}
		if kind == gcScanThumbnails {
			if err := s.gcProtectDerivedThumbnails(ctx, conn, names, protected); err != nil {
				return err
			}
		}
		return nil
	}, db.WithMetricName("gc_protected_names"))
	if err != nil {
		return nil, err
	}
	return protected, nil
}

// gcProtectDerivedThumbnails protects thumbnail candidates that are the
// derived thumbnail of a referenced source image. The digest part of a
// thumbnail name is not SQL-expressible, so candidate source filenames are
// matched by their sanitized stem and verified app-side with
// media.ThumbnailFilenameForImage. Source stems that needed sanitization
// (or had trimmed leading/trailing junk) are not matched here; deleting such
// a thumbnail is safe because thumbnail jobs regenerate it on demand.
func (s *Store) gcProtectDerivedThumbnails(ctx context.Context, conn *sql.Conn, names []string, protected map[string]bool) error {
	candidateSet := make(map[string]bool, len(names))
	for _, name := range names {
		candidateSet[name] = true
	}
	unprotected := make([]string, 0, len(names))
	for _, name := range names {
		if !protected[name] {
			unprotected = append(unprotected, name)
		}
	}
	stems := gcThumbnailStemCandidates(unprotected)
	if len(stems) == 0 {
		return nil
	}
	for _, chunk := range db.IterSQLiteInChunks(stems, db.DefaultInClauseChunkSize) {
		placeholders := strings.Repeat("?,", len(chunk)-1) + "?"
		args := make([]any, len(chunk))
		for i, stem := range chunk {
			args[i] = stem
		}
		rows, err := conn.QueryContext(ctx,
			`SELECT DISTINCT filename FROM gallery_entries WHERE filename IN (`+placeholders+`)`,
			args...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var sourceName string
			if err := rows.Scan(&sourceName); err != nil {
				_ = rows.Close()
				return err
			}
			if derived, ok := media.ThumbnailFilenameForImage(sourceName); ok && candidateSet[derived] {
				protected[derived] = true
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		_ = rows.Close()
	}
	return nil
}

// gcThumbnailStemCandidates expands thumbnail names into the possible source
// image filenames (sanitized stem plus every known image extension).
func gcThumbnailStemCandidates(names []string) []string {
	seen := make(map[string]bool)
	out := make([]string, 0, len(names)*4)
	for _, name := range names {
		stem, ok := gcThumbnailStem(name)
		if !ok {
			continue
		}
		for ext := range media.ImageFileExtensions {
			candidate := stem + ext
			if !seen[candidate] {
				seen[candidate] = true
				out = append(out, candidate)
			}
		}
	}
	return out
}

// gcThumbnailStem splits a derived thumbnail name into its sanitized source
// stem, requiring the trailing "-<12 hex>.webp" shape.
func gcThumbnailStem(name string) (string, bool) {
	lower := strings.ToLower(name)
	if !strings.HasSuffix(lower, media.ThumbnailExtension) {
		return "", false
	}
	withoutExt := name[:len(name)-len(media.ThumbnailExtension)]
	idx := strings.LastIndex(withoutExt, "-")
	if idx <= 0 {
		return "", false
	}
	digest := withoutExt[idx+1:]
	if len(digest) != gcThumbDigestLen {
		return "", false
	}
	for _, r := range digest {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return "", false
		}
	}
	return withoutExt[:idx], true
}

// gcCollectColumn scans a single-column query into the protected-name set.
func gcCollectColumn(ctx context.Context, conn *sql.Conn, query string, args []any, into map[string]bool) error {
	rows, err := conn.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var value sql.NullString
		if err := rows.Scan(&value); err != nil {
			return err
		}
		if value.Valid && value.String != "" {
			into[value.String] = true
		}
	}
	return rows.Err()
}
