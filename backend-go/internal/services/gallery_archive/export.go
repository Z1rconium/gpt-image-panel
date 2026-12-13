package galleryarchive

import (
	"archive/zip"
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/media"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/utils"
	gallerystore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/gallery"
)

// ZipFileResult summarizes a completed gallery ZIP archive export.
type ZipFileResult struct {
	RequestedCount int64
	ExportedCount  int64
	MissingCount   int64
	BytesTotal     int64
}

// SkippedEntry describes an omitted entry recorded in metadata.json skipped[] and metadata.ndjson.
type SkippedEntry struct {
	ID       *string `json:"id"`
	Filename string  `json:"filename,omitempty"`
	Reason   string  `json:"reason"`
}

// CollectionSummary identifies the primary exported collection when exporting one collection.
type CollectionSummary struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// ProgressCallback receives progress updates compatible with gallery_jobs DB columns.
type ProgressCallback func(updates map[string]any)

// ExportMetadataImage serializes a GalleryEntry for archive metadata without URL or thumbnail fields.
type ExportMetadataImage struct {
	ID                 string   `json:"id"`
	Prompt             string   `json:"prompt"`
	Size               string   `json:"size"`
	Filename           string   `json:"filename"`
	CreatedAt          string   `json:"created_at"`
	CompletedAt        *string  `json:"completed_at"`
	ImageWidth         *int     `json:"image_width"`
	ImageHeight        *int     `json:"image_height"`
	SentPrompt         *string  `json:"sent_prompt"`
	RevisedPrompt      *string  `json:"revised_prompt"`
	ReportedSize       *string  `json:"reported_size"`
	ReportedQuality    *string  `json:"reported_quality"`
	UpstreamDurationMs *int     `json:"upstream_duration_ms"`
	ChromaStatus       *string  `json:"chroma_status"`
	Diagnostics        []string `json:"diagnostics"`
	Model              *string  `json:"model"`
	Quality            *string  `json:"quality"`
	OutputFormat       *string  `json:"output_format"`
	OutputCompression  *int     `json:"output_compression"`
	Complexity         *string  `json:"complexity"`
	FrameCount         *int     `json:"frame_count"`
	FrameDurationMs    *int     `json:"frame_duration_ms"`
	MarkupApplied      *bool    `json:"markup_applied"`
	Background         *string  `json:"background"`
	ResponseFormat     *string  `json:"response_format"`
	SafetyIdentifier   *string  `json:"safety_identifier"`
	N                  *int     `json:"n"`
	APIPath            *string  `json:"api_path"`
	APIPresetName      *string  `json:"api_preset_name"`
	Duration           *string  `json:"duration"`
	Favorite           bool     `json:"favorite"`
	Bytes              *int64   `json:"bytes"`
	MaskCoverage       *float64 `json:"mask_coverage"`
	PasteBack          *string  `json:"paste_back"`
	PasteBackScale     *float64 `json:"paste_back_scale"`
	SHA256             *string  `json:"sha256,omitempty"`
}

func buildExportMetadataImage(row gallerystore.ExportRow, archiveFilename string, diskSize int64) ExportMetadataImage {
	e := row.Entry
	bytesPtr := e.Bytes
	if bytesPtr == nil && diskSize >= 0 {
		b := diskSize
		bytesPtr = &b
	}
	diag := e.Diagnostics
	if diag == nil {
		diag = []string{}
	}
	return ExportMetadataImage{
		ID:                 e.ID,
		Prompt:             e.Prompt,
		Size:               e.Size,
		Filename:           archiveFilename,
		CreatedAt:          e.CreatedAt,
		CompletedAt:        e.CompletedAt,
		ImageWidth:         e.ImageWidth,
		ImageHeight:        e.ImageHeight,
		SentPrompt:         e.SentPrompt,
		RevisedPrompt:      e.RevisedPrompt,
		ReportedSize:       e.ReportedSize,
		ReportedQuality:    e.ReportedQuality,
		UpstreamDurationMs: e.UpstreamDurationMs,
		ChromaStatus:       e.ChromaStatus,
		Diagnostics:        diag,
		Model:              e.Model,
		Quality:            e.Quality,
		OutputFormat:       e.OutputFormat,
		OutputCompression:  e.OutputCompression,
		Complexity:         e.Complexity,
		FrameCount:         e.FrameCount,
		FrameDurationMs:    e.FrameDurationMs,
		MarkupApplied:      e.MarkupApplied,
		Background:         e.Background,
		ResponseFormat:     e.ResponseFormat,
		SafetyIdentifier:   e.SafetyIdentifier,
		N:                  e.N,
		APIPath:            e.APIPath,
		APIPresetName:      e.APIPresetName,
		Duration:           e.Duration,
		Favorite:           e.Favorite,
		Bytes:              bytesPtr,
		MaskCoverage:       e.MaskCoverage,
		PasteBack:          e.PasteBack,
		PasteBackScale:     e.PasteBackScale,
		SHA256:             row.SHA256,
	}
}

// UniqueExportName returns a unique archive filename inside usedNames. The set is
// compact (map[string]struct{}); it still grows with the number of distinct
// exported filenames, as does the ZIP central directory (P1-7: no constant-memory
// promise for these).
func UniqueExportName(origName string, usedNames map[string]struct{}) string {
	ext := filepath.Ext(origName)
	base := strings.TrimSuffix(origName, ext)
	cand := origName
	counter := 1
	for {
		if _, used := usedNames[cand]; !used {
			break
		}
		cand = fmt.Sprintf("%s_%d%s", base, counter, ext)
		counter++
	}
	usedNames[cand] = struct{}{}
	return cand
}

type countingWriter struct {
	w     io.Writer
	count atomic.Int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.count.Add(int64(n))
	return n, err
}

// ExportOptions configures StreamGalleryZip / WriteGalleryZipFile.
type ExportOptions struct {
	RequestedCount          int64
	InitialSkipped          []SkippedEntry
	Collection              *CollectionSummary
	IncludeEmptyCollections bool
	ProgressStage           string // "packing" (file) or "streaming" (HTTP)
	Progress                ProgressCallback
}

// ExportRowSource pushes export rows into a streaming ZIP encoder. skipReason is
// empty for rows to archive; a non-empty reason records the row in the archive's
// skipped[] list without archiving its image file (used by the direct-export
// preflight manifest for rows whose image vanished or whose gallery row was
// deleted between preflight and encoding). Sources are single-use.
type ExportRowSource func(yield func(row gallerystore.ExportRow, skipReason string) error) error

// sliceExportRowSource adapts a materialized row slice (explicit-ID selections,
// bounded by the requested IDs) to ExportRowSource.
func sliceExportRowSource(rows []gallerystore.ExportRow) ExportRowSource {
	return func(yield func(row gallerystore.ExportRow, skipReason string) error) error {
		for _, row := range rows {
			if err := yield(row, ""); err != nil {
				return err
			}
		}
		return nil
	}
}

// boundedWriter fails once it has accepted more than maxBytes, bounding runaway
// growth of archive temp files (P1-7 temp-file quota).
type boundedWriter struct {
	w        io.Writer
	maxBytes int64
	written  int64
}

func (b *boundedWriter) Write(p []byte) (int, error) {
	if b.written+int64(len(p)) > b.maxBytes {
		return 0, fmt.Errorf("gallery export temp file exceeded %d byte quota", b.maxBytes)
	}
	n, err := b.w.Write(p)
	b.written += int64(n)
	return n, err
}

func writeCompact(w *bufio.Writer, v any) error {
	b, err := utils.MarshalNoEscapeHTML(v)
	if err != nil {
		return err
	}
	_, err = w.Write(b)
	return err
}

// galleryZipEncoder holds the streaming state of one gallery ZIP export. The
// metadata.json / metadata.ndjson / skipped[] intermediates spill to bounded temp
// files; in-memory state is the archive-name dedupe set and the exported-ID list,
// both compact but still growing with entry count — as does the ZIP central
// directory built by archive/zip, so overall memory is not constant (P1-7).
type galleryZipEncoder struct {
	cfg  *config.Config
	cw   *countingWriter
	zw   *zip.Writer
	emit func(updates map[string]any)

	jsonF, ndjsonF, skippedF *os.File
	jsonW, ndjsonW, skippedW *bufio.Writer

	usedNames    map[string]struct{}
	exportedIDs  []string
	copyBuf      []byte
	firstImage   bool
	firstSkipped bool

	requestedCount      int64
	processedCount      int64
	sourceSkippedCount  int64
	exportedCount       int64
	missingCount        int64
	initialSkippedCount int64
}

func newGalleryZipEncoder(cfg *config.Config, dst io.Writer, opts ExportOptions) (*galleryZipEncoder, error) {
	emit := func(updates map[string]any) {
		if opts.Progress != nil {
			opts.Progress(updates)
		}
	}

	emit(map[string]any{
		"status":          "running",
		"stage":           "preparing",
		"message":         "Preparing gallery ZIP entries",
		"progress":        0,
		"processed_count": int64(0),
		"requested_count": opts.RequestedCount,
	})

	metaJSONFile, err := os.CreateTemp("", "gallery-metadata-*.json")
	if err != nil {
		return nil, wrapDiskWriteError(err)
	}
	metaNDJSONFile, err := os.CreateTemp("", "gallery-metadata-*.ndjson")
	if err != nil {
		_ = metaJSONFile.Close()
		_ = os.Remove(metaJSONFile.Name())
		return nil, wrapDiskWriteError(err)
	}
	skippedTempFile, err := os.CreateTemp("", "gallery-skipped-*.json")
	if err != nil {
		_ = metaJSONFile.Close()
		_ = os.Remove(metaJSONFile.Name())
		_ = metaNDJSONFile.Close()
		_ = os.Remove(metaNDJSONFile.Name())
		return nil, wrapDiskWriteError(err)
	}

	cw := &countingWriter{w: dst}
	e := &galleryZipEncoder{
		cfg:          cfg,
		cw:           cw,
		zw:           zip.NewWriter(cw),
		emit:         emit,
		jsonF:        metaJSONFile,
		ndjsonF:      metaNDJSONFile,
		skippedF:     skippedTempFile,
		jsonW:        bufio.NewWriter(&boundedWriter{w: metaJSONFile, maxBytes: exportTempFileMaxBytes}),
		ndjsonW:      bufio.NewWriter(&boundedWriter{w: metaNDJSONFile, maxBytes: exportTempFileMaxBytes}),
		skippedW:     bufio.NewWriter(&boundedWriter{w: skippedTempFile, maxBytes: exportTempFileMaxBytes}),
		usedNames:    make(map[string]struct{}),
		copyBuf:      make([]byte, 256*1024),
		firstImage:   true,
		firstSkipped: true,
	}

	header := map[string]any{
		"schema_version": 1,
		"exported_at":    utils.UTCNow(time.Now().UTC()),
		"app": map[string]string{
			"name":    "gpt-image-linux",
			"version": cfg.ReadAppVersion(os.Getenv),
		},
	}
	if opts.Collection != nil {
		header["collection"] = opts.Collection
	}

	_, _ = e.jsonW.WriteString("{")
	verBytes, _ := utils.MarshalNoEscapeHTML(1)
	expBytes, _ := utils.MarshalNoEscapeHTML(header["exported_at"])
	appBytes, _ := utils.MarshalNoEscapeHTML(header["app"])
	_, _ = e.jsonW.WriteString(`"schema_version":` + string(verBytes))
	_, _ = e.jsonW.WriteString(`,"exported_at":` + string(expBytes))
	_, _ = e.jsonW.WriteString(`,"app":` + string(appBytes))
	if opts.Collection != nil {
		colBytes, _ := utils.MarshalNoEscapeHTML(opts.Collection)
		_, _ = e.jsonW.WriteString(`,"collection":` + string(colBytes))
	}
	_, _ = e.jsonW.WriteString(`,"images":[`)

	ndHeader := map[string]any{
		"type":           "header",
		"schema_version": header["schema_version"],
		"exported_at":    header["exported_at"],
		"app":            header["app"],
	}
	if opts.Collection != nil {
		ndHeader["collection"] = opts.Collection
	}
	if err := writeCompact(e.ndjsonW, ndHeader); err != nil {
		e.cleanup()
		return nil, wrapDiskWriteError(err)
	}
	_ = e.ndjsonW.WriteByte('\n')
	e.requestedCount = opts.RequestedCount
	return e, nil
}

// cleanup closes and removes the metadata temp files; safe after finish().
func (e *galleryZipEncoder) cleanup() {
	_ = e.zw.Close()
	for _, f := range []*os.File{e.jsonF, e.ndjsonF, e.skippedF} {
		if f == nil {
			continue
		}
		_ = f.Close()
		_ = os.Remove(f.Name())
	}
}

func (e *galleryZipEncoder) appendSkipped(sk SkippedEntry) error {
	if !e.firstSkipped {
		_ = e.skippedW.WriteByte(',')
	}
	e.firstSkipped = false
	if err := writeCompact(e.skippedW, sk); err != nil {
		return err
	}
	if err := writeCompact(e.ndjsonW, map[string]any{"type": "skipped", "entry": sk}); err != nil {
		return err
	}
	_ = e.ndjsonW.WriteByte('\n')
	e.missingCount++
	return nil
}

func (e *galleryZipEncoder) writeInitialSkipped(sks []SkippedEntry) error {
	for _, sk := range sks {
		if err := e.appendSkipped(sk); err != nil {
			return err
		}
	}
	e.initialSkippedCount = e.missingCount
	return nil
}

// recordSourceSkip records a row the source already decided to skip (preflight
// file-missing, or a gallery row deleted between preflight and encoding). The row
// counts towards the processed units so processed+skipped keeps covering the
// matched selection, but its image file is not re-checked or archived.
func (e *galleryZipEncoder) recordSourceSkip(row gallerystore.ExportRow, reason string) error {
	e.sourceSkippedCount++
	id := row.Entry.ID
	return e.appendSkipped(SkippedEntry{
		ID:       &id,
		Filename: row.Entry.Filename,
		Reason:   reason,
	})
}

func (e *galleryZipEncoder) exportRow(row gallerystore.ExportRow) error {
	e.processedCount++
	imgPath, ok := media.SafeImagePath(e.cfg.ImagesDir, row.Entry.Filename)
	var info os.FileInfo
	var statErr error
	if ok {
		info, statErr = os.Stat(imgPath)
	}
	if !ok || statErr != nil || !info.Mode().IsRegular() {
		idCopy := row.Entry.ID
		return e.appendSkipped(SkippedEntry{
			ID:       &idCopy,
			Filename: row.Entry.Filename,
			Reason:   "image_file_missing",
		})
	}
	arcBase := UniqueExportName(filepath.Base(imgPath), e.usedNames)
	metaEntry := buildExportMetadataImage(row, arcBase, info.Size())
	e.exportedIDs = append(e.exportedIDs, metaEntry.ID)
	if !e.firstImage {
		_ = e.jsonW.WriteByte(',')
	}
	e.firstImage = false
	if err := writeCompact(e.jsonW, metaEntry); err != nil {
		return err
	}
	if err := writeCompact(e.ndjsonW, map[string]any{"type": "image", "image": metaEntry}); err != nil {
		return err
	}
	_ = e.ndjsonW.WriteByte('\n')
	e.exportedCount++

	hdr := &zip.FileHeader{
		Name:     "images/" + arcBase,
		Method:   zip.Store,
		Modified: info.ModTime().UTC(),
	}
	hdr.UncompressedSize64 = uint64(info.Size())
	w, err := e.zw.CreateHeader(hdr)
	if err != nil {
		return err
	}
	f, err := os.Open(imgPath)
	if err != nil {
		return err
	}
	_, copyErr := io.CopyBuffer(w, f, e.copyBuf)
	_ = f.Close()
	if copyErr != nil {
		return copyErr
	}
	e.emitRowProgress()
	return nil
}

// emitRowProgress mirrors the throttled per-row progress cadence of the
// single-slice writer.
func (e *galleryZipEncoder) emitRowProgress() {
	denom := max(int64(1), max(e.requestedCount, e.processedCount+e.sourceSkippedCount+e.initialSkippedCount))
	prepUnits := min(denom, e.processedCount+e.sourceSkippedCount+e.initialSkippedCount)
	if e.processedCount == 1 || e.processedCount%10 == 0 || prepUnits >= denom {
		pct := min(20, int((prepUnits*20+denom/2)/denom))
		e.emit(map[string]any{
			"status":          "running",
			"stage":           "preparing",
			"message":         "Preparing gallery ZIP entries",
			"progress":        pct,
			"processed_count": prepUnits,
			"requested_count": denom,
			"exported_count":  e.exportedCount,
			"missing_count":   e.missingCount,
		})
	}
}

func (e *galleryZipEncoder) addFileToZip(srcPath, arcName string) error {
	info, err := os.Stat(srcPath)
	if err != nil {
		return err
	}
	hdr := &zip.FileHeader{
		Name:     arcName,
		Method:   zip.Store,
		Modified: info.ModTime().UTC(),
	}
	hdr.UncompressedSize64 = uint64(info.Size())
	w, err := e.zw.CreateHeader(hdr)
	if err != nil {
		return err
	}
	f, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	_, copyErr := io.CopyBuffer(w, f, e.copyBuf)
	_ = f.Close()
	return copyErr
}

// finish closes the metadata sections, adds the metadata files to the archive,
// and reports the final counts.
func (e *galleryZipEncoder) finish(collections []gallerystore.ExportedCollection, opts ExportOptions) (ZipFileResult, error) {
	_, _ = e.jsonW.WriteString("]")
	// Compact the exported-ID set for collection filtering: a sorted slice is
	// smaller than a map and still O(log n) per lookup.
	slices.Sort(e.exportedIDs)
	e.exportedIDs = slices.Compact(e.exportedIDs)
	archiveCols := make([]gallerystore.ExportedCollection, 0, len(collections))
	for _, col := range collections {
		ids := make([]string, 0, len(col.ImageIDs))
		for _, id := range col.ImageIDs {
			if _, ok := slices.BinarySearch(e.exportedIDs, id); ok {
				ids = append(ids, id)
			}
		}
		if len(ids) > 0 || opts.IncludeEmptyCollections || (opts.Collection != nil && col.ID == opts.Collection.ID) {
			cp := col
			cp.ImageIDs = ids
			archiveCols = append(archiveCols, cp)
		}
	}
	_, _ = e.jsonW.WriteString(`,"collections":`)
	if err := writeCompact(e.jsonW, archiveCols); err != nil {
		return ZipFileResult{}, wrapDiskWriteError(err)
	}
	for _, col := range archiveCols {
		if err := writeCompact(e.ndjsonW, map[string]any{"type": "collection", "collection": col}); err != nil {
			return ZipFileResult{}, err
		}
		_ = e.ndjsonW.WriteByte('\n')
	}

	if err := e.skippedW.Flush(); err != nil {
		return ZipFileResult{}, wrapDiskWriteError(err)
	}
	_ = e.skippedF.Close()
	if e.missingCount > 0 {
		_, _ = e.jsonW.WriteString(`,"skipped":[`)
		sf, err := os.Open(e.skippedF.Name())
		if err != nil {
			return ZipFileResult{}, err
		}
		_, copyErr := io.CopyBuffer(e.jsonW, sf, e.copyBuf)
		_ = sf.Close()
		if copyErr != nil {
			return ZipFileResult{}, copyErr
		}
		_, _ = e.jsonW.WriteString("]")
	}
	_, _ = e.jsonW.WriteString("}")
	if err := e.jsonW.Flush(); err != nil {
		return ZipFileResult{}, wrapDiskWriteError(err)
	}
	if err := e.ndjsonW.Flush(); err != nil {
		return ZipFileResult{}, wrapDiskWriteError(err)
	}
	_ = e.jsonF.Close()
	_ = e.ndjsonF.Close()

	if err := e.addFileToZip(e.jsonF.Name(), "metadata.json"); err != nil {
		return ZipFileResult{}, err
	}
	if err := e.addFileToZip(e.ndjsonF.Name(), "metadata.ndjson"); err != nil {
		return ZipFileResult{}, err
	}
	if err := e.zw.Close(); err != nil {
		return ZipFileResult{}, err
	}

	bytesTotal := e.cw.count.Load()
	writeStage := opts.ProgressStage
	if writeStage == "" {
		writeStage = "streaming"
	}
	finalReq := max(opts.RequestedCount, e.processedCount+e.sourceSkippedCount+e.initialSkippedCount)
	e.emit(map[string]any{
		"status":         "running",
		"stage":          writeStage,
		"message":        "Writing ZIP archive",
		"progress":       100,
		"bytes_total":    bytesTotal,
		"bytes_written":  bytesTotal,
		"exported_count": e.exportedCount,
		"missing_count":  e.missingCount,
	})

	return ZipFileResult{
		RequestedCount: finalReq,
		ExportedCount:  e.exportedCount,
		MissingCount:   e.missingCount,
		BytesTotal:     bytesTotal,
	}, nil
}

// streamGalleryZipRows writes a STORE-mode ZIP archive (images/* + metadata.json +
// metadata.ndjson) to dst, consuming rows from source one batch at a time. Each
// yield runs after the producer's DB rows have been closed and its connection
// returned, so a slow client never holds a read transaction open (P1-7).
func streamGalleryZipRows(
	ctx context.Context,
	cfg *config.Config,
	collections []gallerystore.ExportedCollection,
	source ExportRowSource,
	dst io.Writer,
	opts ExportOptions,
) (ZipFileResult, error) {
	e, err := newGalleryZipEncoder(cfg, dst, opts)
	if err != nil {
		return ZipFileResult{}, err
	}
	defer e.cleanup()

	if err := e.writeInitialSkipped(opts.InitialSkipped); err != nil {
		return ZipFileResult{}, wrapDiskWriteError(err)
	}

	err = source(func(row gallerystore.ExportRow, skipReason string) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if skipReason != "" {
			return e.recordSourceSkip(row, skipReason)
		}
		return e.exportRow(row)
	})
	if err != nil {
		return ZipFileResult{}, wrapDiskWriteError(err)
	}
	res, err := e.finish(collections, opts)
	if err != nil {
		return ZipFileResult{}, err
	}
	return res, nil
}

// StreamGalleryZip writes a STORE-mode ZIP archive (images/* + metadata.json + metadata.ndjson) directly to dst.
// Prefer the streaming variants (WriteGalleryZipFileIter / StreamGalleryZipFromManifest)
// for large galleries; this form needs the full row slice up front.
func StreamGalleryZip(
	ctx context.Context,
	cfg *config.Config,
	collections []gallerystore.ExportedCollection,
	entries []gallerystore.ExportRow,
	dst io.Writer,
	opts ExportOptions,
) (ZipFileResult, error) {
	return streamGalleryZipRows(ctx, cfg, collections, sliceExportRowSource(entries), dst, opts)
}

// wrapDiskWriteError labels disk-space failures so export job errors clearly name
// the cause (P1-7); all other errors pass through untouched.
func wrapDiskWriteError(err error) error {
	if err != nil && errors.Is(err, syscall.ENOSPC) {
		return fmt.Errorf("gallery export failed: disk full while writing archive data: %w", err)
	}
	return err
}

// WriteGalleryZipFileIter streams an export built from source (single-use) into a
// temporary file and renames it into place. Rows are consumed as the producer
// yields them; nothing but the encoder's bounded state lives for the archive
// duration (P1-7).
func WriteGalleryZipFileIter(
	ctx context.Context,
	cfg *config.Config,
	collections []gallerystore.ExportedCollection,
	source ExportRowSource,
	destination string,
	opts ExportOptions,
) (ZipFileResult, error) {
	if err := os.MkdirAll(filepath.Dir(destination), 0o755); err != nil {
		return ZipFileResult{}, err
	}
	tmpPath := destination + ".tmp"
	_ = os.Remove(tmpPath)

	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return ZipFileResult{}, err
	}
	cleanup := func() {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		_ = os.Remove(destination)
	}

	opts.ProgressStage = "packing"
	bw := bufio.NewWriterSize(f, 1024*1024)
	res, err := streamGalleryZipRows(ctx, cfg, collections, source, bw, opts)
	if err != nil {
		cleanup()
		return ZipFileResult{}, err
	}
	if err := bw.Flush(); err != nil {
		cleanup()
		return ZipFileResult{}, wrapDiskWriteError(err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return ZipFileResult{}, wrapDiskWriteError(err)
	}
	if err := os.Rename(tmpPath, destination); err != nil {
		_ = os.Remove(tmpPath)
		return ZipFileResult{}, err
	}
	return res, nil
}

// WriteGalleryZipFile atomically writes an exported gallery ZIP archive to destination.
func WriteGalleryZipFile(
	ctx context.Context,
	cfg *config.Config,
	collections []gallerystore.ExportedCollection,
	entries []gallerystore.ExportRow,
	destination string,
	opts ExportOptions,
) (ZipFileResult, error) {
	return WriteGalleryZipFileIter(ctx, cfg, collections, sliceExportRowSource(entries), destination, opts)
}
