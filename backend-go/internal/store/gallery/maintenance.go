package gallery

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/media"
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
// Scanned counts directory entries that matched the pass filter and were
// considered; referenced entries are skipped without consuming any budget.
type OrphanGCStats struct {
	Scanned           int
	RemovedImages     int
	RemovedThumbnails int
	Failed            int
}
