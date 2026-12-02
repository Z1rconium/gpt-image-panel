package gallery

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/media"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/db"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/thumbnails"
)

const (
	// DefaultOrphanFileTTLSeconds matches GALLERY_ORPHAN_FILE_TTL_SECONDS = 300.
	DefaultOrphanFileTTLSeconds = 300
	// DefaultOrphanGCBatchSize matches GALLERY_ORPHAN_GC_BATCH_SIZE = 500.
	DefaultOrphanGCBatchSize = 500
)

func getAllFilenamesOnConn(ctx context.Context, conn *sql.Conn) (map[string]bool, error) {
	rows, err := conn.QueryContext(ctx, `SELECT DISTINCT filename FROM gallery_entries WHERE filename IS NOT NULL AND trim(filename) != ''`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := make(map[string]bool)
	for rows.Next() {
		var fn string
		if err := rows.Scan(&fn); err != nil {
			return nil, err
		}
		out[fn] = true
	}
	return out, rows.Err()
}

func scanImageFiles(imagesDir string) map[string]bool {
	entries, err := os.ReadDir(imagesDir)
	if err != nil {
		return map[string]bool{}
	}
	out := make(map[string]bool, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		ext := strings.ToLower(filepath.Ext(entry.Name()))
		if media.ImageFileExtensions[ext] {
			out[entry.Name()] = true
		}
	}
	return out
}

// OrphanGCStats captures counts from one CleanupOrphanGalleryFiles run.
type OrphanGCStats struct {
	Scanned           int
	RemovedImages     int
	RemovedThumbnails int
	Failed            int
}

// CleanupOrphanGalleryFiles removes unreferenced images and thumbnails older than ttlSeconds.
func (s *Store) CleanupOrphanGalleryFiles(ctx context.Context, ttlSeconds, batchSize int, now time.Time) (OrphanGCStats, error) {
	if ttlSeconds < 0 {
		ttlSeconds = DefaultOrphanFileTTLSeconds
	}
	if batchSize <= 0 {
		batchSize = DefaultOrphanGCBatchSize
	}
	cfg := s.db.Config()
	cutoff := now.Add(-time.Duration(ttlSeconds) * time.Second)
	var stats OrphanGCStats

	var referenced map[string]bool
	err := s.db.Read(ctx, func(conn *sql.Conn) error {
		var err error
		referenced, err = getAllFilenamesOnConn(ctx, conn)
		return err
	}, db.WithMetricName("gc_referenced_filenames"))
	if err != nil {
		return stats, err
	}

	referencedThumbs := make(map[string]bool, len(referenced))
	for fn := range referenced {
		if thumb, ok := media.ThumbnailFilenameForImage(fn); ok {
			referencedThumbs[thumb] = true
		}
	}

	if entries, err := os.ReadDir(cfg.ImagesDir); err == nil {
		for _, entry := range entries {
			if stats.Scanned >= batchSize {
				break
			}
			if entry.IsDir() || !media.ImageFileExtensions[strings.ToLower(filepath.Ext(entry.Name()))] {
				continue
			}
			stats.Scanned++
			fn := entry.Name()
			if referenced[fn] {
				continue
			}
			info, ierr := entry.Info()
			if ierr != nil || !info.ModTime().Before(cutoff) {
				continue
			}
			if imgPath, ok := media.SafeImagePath(cfg.ImagesDir, fn); ok {
				if err := os.Remove(imgPath); err == nil {
					stats.RemovedImages++
				} else if !os.IsNotExist(err) {
					stats.Failed++
				}
			}
		}
	}

	sameDir := false
	if rImg, err1 := filepath.EvalSymlinks(cfg.ImagesDir); err1 == nil {
		if rThumb, err2 := filepath.EvalSymlinks(cfg.ThumbnailsDir); err2 == nil {
			sameDir = rImg == rThumb
		}
	}

	if stats.Scanned < batchSize {
		if entries, err := os.ReadDir(cfg.ThumbnailsDir); err == nil {
			protected := referencedThumbs
			if sameDir {
				protected = make(map[string]bool, len(referencedThumbs)+len(referenced))
				for k := range referencedThumbs {
					protected[k] = true
				}
				for k := range referenced {
					protected[k] = true
				}
			}
			for _, entry := range entries {
				if stats.Scanned >= batchSize {
					break
				}
				if entry.IsDir() || strings.ToLower(filepath.Ext(entry.Name())) != media.ThumbnailExtension {
					continue
				}
				stats.Scanned++
				thumbName := entry.Name()
				if protected[thumbName] {
					continue
				}
				thumbPath, ok := media.SafeThumbnailPath(cfg.ThumbnailsDir, thumbName)
				if !ok {
					continue
				}
				info, ierr := entry.Info()
				if ierr != nil || !info.ModTime().Before(cutoff) {
					continue
				}
				if err := os.Remove(thumbPath); err == nil {
					stats.RemovedThumbnails++
				} else if !os.IsNotExist(err) {
					stats.Failed++
				}
			}
		}
	}

	_ = thumbnails.DefaultLeaseSeconds // reference keeps thumbnail helper alignment visible
	return stats, nil
}
