package galleryarchive

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/media"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/utils"
	galleryschema "github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/gallery"
	gallerystore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/gallery"
)

// exportManifestMaxBytes bounds the preflight manifest temp file of a direct
// (synchronous) ZIP export. At roughly 150 bytes per row several million rows
// fit; lowering it only trades maximum gallery size for temp-disk safety.
var exportManifestMaxBytes = int64(256 << 20)

// exportTempFileMaxBytes bounds the archive's own metadata temp files
// (metadata.json / metadata.ndjson) that spill between the streaming passes.
var exportTempFileMaxBytes = int64(1 << 30)

// manifestBatchSize matches the store's export iterator batch size so the
// manifest-driven encoder fetches entry payloads in similarly bounded chunks.
const manifestBatchSize = 500

// directExportManifestLine is one slim preflight line: row identity, preflight
// file size, the preflight sha256 snapshot (metadata.json carries it and the
// batched re-fetch below cannot see the digest column), and the preflight skip
// decision (empty Reason = exportable).
type directExportManifestLine struct {
	ID     string  `json:"id"`
	Name   string  `json:"name"`
	Bytes  int64   `json:"bytes"`
	SHA256 *string `json:"sha256,omitempty"`
	Reason string  `json:"reason,omitempty"`
}

// DirectExportManifest is the preflight result of one direct (synchronous) ZIP
// export: a task-specific temp ndjson file with one slim line per candidate row,
// plus the measured preflight counts. Every count is a real observation (each
// row's image file was stat'ed); callers must never fabricate or extrapolate
// them, and the HTTP 200 plus count headers are only sent after the manifest is
// fully written. The consumer owns the file and must Discard it on every exit
// path — success, error, and cancellation; Discard is idempotent.
//
// Selection semantics (P1-7): the manifest freezes sort order and selection at
// preflight time. Rows inserted afterwards are never exported. A row deleted
// from the gallery between preflight and encoding is reported in skipped[] as
// "gallery_entry_missing"; an image file deleted in the same window is
// re-checked at encode time and reported as "image_file_missing"; a file
// replaced under the same name streams the replacement's bytes while metadata
// (including sha256) reflects the preflight DB snapshot. A preflight-decided
// skip ("image_file_missing") is reported as recorded, without re-checking.
type DirectExportManifest struct {
	Path            string
	MatchedCount    int64 // rows seen by preflight (exportable + skipped)
	ExportableCount int64
	SkippedCount    int64
}

// Discard removes the manifest temp file; safe to call more than once.
func (m *DirectExportManifest) Discard() {
	if m == nil || m.Path == "" {
		return
	}
	_ = os.Remove(m.Path)
	m.Path = ""
}

// ExportRowFetcher loads export rows for explicit IDs, preserving input order and
// dropping IDs that no longer exist (a wrapped Store.GetGalleryEntriesByIDs).
type ExportRowFetcher func(ctx context.Context, ids []string) ([]gallerystore.ExportRow, error)

// PreflightDirectExport streams rows from source once, stats every row's image
// file, and appends one slim manifest line per row to a task-specific temp file
// under tempDir. Peak memory is one row plus counters — no row collection (P1-7).
// On any error (context cancellation, quota, disk full) the temp file is removed
// and no manifest is returned.
func PreflightDirectExport(
	ctx context.Context,
	cfg *config.Config,
	source ExportRowSource,
	tempDir string,
	taskLabel string,
) (*DirectExportManifest, error) {
	if err := os.MkdirAll(tempDir, 0o755); err != nil {
		return nil, wrapDiskWriteError(err)
	}
	mf, err := os.CreateTemp(tempDir, "gallery-manifest-"+sanitizeTaskLabel(taskLabel)+"-*.ndjson")
	if err != nil {
		return nil, wrapDiskWriteError(err)
	}
	manifest := &DirectExportManifest{Path: mf.Name()}
	abandon := func() {
		_ = mf.Close()
		manifest.Discard()
	}

	w := bufio.NewWriterSize(mf, 64*1024)
	var written int64
	err = source(func(row gallerystore.ExportRow, skipReason string) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		line := directExportManifestLine{
			ID:     row.Entry.ID,
			Name:   row.Entry.Filename,
			SHA256: row.SHA256,
			Reason: skipReason,
		}
		if line.Reason == "" {
			if p, ok := media.SafeImagePath(cfg.ImagesDir, row.Entry.Filename); ok {
				if info, stErr := os.Stat(p); stErr == nil && info.Mode().IsRegular() {
					line.Bytes = info.Size()
				} else {
					line.Reason = "image_file_missing"
				}
			} else {
				line.Reason = "image_file_missing"
			}
		}
		if line.Reason != "" {
			manifest.SkippedCount++
		} else {
			manifest.ExportableCount++
		}
		manifest.MatchedCount++
		b, mErr := utils.MarshalNoEscapeHTML(line)
		if mErr != nil {
			return mErr
		}
		if written+int64(len(b))+1 > exportManifestMaxBytes {
			return fmt.Errorf("gallery export preflight manifest exceeded temp file quota (%d bytes)", exportManifestMaxBytes)
		}
		if _, wErr := w.Write(b); wErr != nil {
			return wErr
		}
		if wErr := w.WriteByte('\n'); wErr != nil {
			return wErr
		}
		written += int64(len(b)) + 1
		return nil
	})
	if err == nil {
		err = w.Flush()
	}
	if err == nil {
		err = mf.Close()
	}
	if err != nil {
		abandon()
		return nil, wrapDiskWriteError(err)
	}
	return manifest, nil
}

// StreamGalleryZipFromManifest encodes a STORE-mode ZIP archive from a manifest
// produced by PreflightDirectExport, fetching entry payloads in bounded batches
// through fetchRows. dst receives bytes as soon as the first manifest batch is
// resolved; the caller remains responsible for Discarding the manifest.
func StreamGalleryZipFromManifest(
	ctx context.Context,
	cfg *config.Config,
	collections []gallerystore.ExportedCollection,
	manifest *DirectExportManifest,
	fetchRows ExportRowFetcher,
	dst io.Writer,
	opts ExportOptions,
) (ZipFileResult, error) {
	if manifest == nil || manifest.Path == "" {
		return ZipFileResult{}, errors.New("gallery export manifest is required")
	}
	return streamGalleryZipRows(ctx, cfg, collections, manifestRowSource(ctx, manifest.Path, fetchRows), dst, opts)
}

// manifestRowSource replays a preflight manifest in bounded batches: the frozen
// selection and order come from the manifest lines, and entry payloads are
// fetched per batch via fetchRows. Peak memory is one batch of rows plus the
// streaming reader.
func manifestRowSource(ctx context.Context, path string, fetchRows ExportRowFetcher) ExportRowSource {
	return func(yield func(row gallerystore.ExportRow, skipReason string) error) error {
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		defer func() { _ = f.Close() }()
		dec := json.NewDecoder(bufio.NewReaderSize(f, 64*1024))
		batch := make([]directExportManifestLine, 0, manifestBatchSize)
		for {
			var line directExportManifestLine
			if err := dec.Decode(&line); err != nil {
				if errors.Is(err, io.EOF) {
					break
				}
				return fmt.Errorf("gallery export manifest is unreadable: %w", err)
			}
			batch = append(batch, line)
			if len(batch) < manifestBatchSize {
				continue
			}
			if err := yieldManifestBatch(ctx, batch, fetchRows, yield); err != nil {
				return err
			}
			batch = batch[:0]
		}
		return yieldManifestBatch(ctx, batch, fetchRows, yield)
	}
}

// yieldManifestBatch fetches entry payloads for one manifest batch and yields
// rows in manifest order. Rows that vanished from the gallery since preflight
// are yielded as skipped with reason gallery_entry_missing; preflight-decided
// skips keep their recorded reason.
func yieldManifestBatch(
	ctx context.Context,
	batch []directExportManifestLine,
	fetchRows ExportRowFetcher,
	yield func(row gallerystore.ExportRow, skipReason string) error,
) error {
	if len(batch) == 0 {
		return nil
	}
	var exportableIDs []string
	for _, line := range batch {
		if line.Reason == "" {
			exportableIDs = append(exportableIDs, line.ID)
		}
	}
	byID := make(map[string]gallerystore.ExportRow, len(exportableIDs))
	if len(exportableIDs) > 0 {
		rows, err := fetchRows(ctx, exportableIDs)
		if err != nil {
			return err
		}
		for _, row := range rows {
			byID[row.Entry.ID] = row
		}
	}
	for _, line := range batch {
		if line.Reason != "" {
			if err := yield(skeletonRow(line), line.Reason); err != nil {
				return err
			}
			continue
		}
		row, ok := byID[line.ID]
		if !ok {
			// Row deleted between preflight and encoding.
			if err := yield(skeletonRow(line), "gallery_entry_missing"); err != nil {
				return err
			}
			continue
		}
		// The digest column is only visible to the preflight read; prefer a
		// fresher value from the fetcher when it provides one.
		if row.SHA256 == nil {
			row.SHA256 = line.SHA256
		}
		if err := yield(row, ""); err != nil {
			return err
		}
	}
	return nil
}

// skeletonRow carries just enough identity for a skipped[] record.
func skeletonRow(line directExportManifestLine) gallerystore.ExportRow {
	return gallerystore.ExportRow{Entry: galleryschema.GalleryEntry{ID: line.ID, Filename: line.Name}}
}

// sanitizeTaskLabel keeps the task-specific manifest filename filesystem-safe.
func sanitizeTaskLabel(label string) string {
	label = strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			return r
		default:
			return '-'
		}
	}, label)
	if len(label) > 64 {
		label = label[:64]
	}
	return label
}
