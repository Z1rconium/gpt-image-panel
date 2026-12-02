package galleryarchive

import (
	"archive/zip"
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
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

// UniqueExportName returns a unique archive filename inside usedNames.
func UniqueExportName(origName string, usedNames map[string]bool) string {
	ext := filepath.Ext(origName)
	base := strings.TrimSuffix(origName, ext)
	cand := origName
	for counter := 1; usedNames[cand]; counter++ {
		cand = fmt.Sprintf("%s_%d%s", base, counter, ext)
	}
	usedNames[cand] = true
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

// StreamGalleryZip writes a STORE-mode ZIP archive (images/* + metadata.json + metadata.ndjson) directly to dst.
func StreamGalleryZip(
	ctx context.Context,
	cfg *config.Config,
	collections []gallerystore.ExportedCollection,
	entries []gallerystore.ExportRow,
	dst io.Writer,
	opts ExportOptions,
) (ZipFileResult, error) {
	emit := func(updates map[string]any) {
		if opts.Progress != nil {
			opts.Progress(updates)
		}
	}

	writeStage := opts.ProgressStage
	if writeStage == "" {
		writeStage = "streaming"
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
		return ZipFileResult{}, err
	}
	metaJSONPath := metaJSONFile.Name()
	defer func() {
		_ = metaJSONFile.Close()
		_ = os.Remove(metaJSONPath)
	}()

	metaNDJSONFile, err := os.CreateTemp("", "gallery-metadata-*.ndjson")
	if err != nil {
		return ZipFileResult{}, err
	}
	metaNDJSONPath := metaNDJSONFile.Name()
	defer func() {
		_ = metaNDJSONFile.Close()
		_ = os.Remove(metaNDJSONPath)
	}()

	skippedTempFile, err := os.CreateTemp("", "gallery-skipped-*.json")
	if err != nil {
		return ZipFileResult{}, err
	}
	skippedTempPath := skippedTempFile.Name()
	defer func() {
		_ = skippedTempFile.Close()
		_ = os.Remove(skippedTempPath)
	}()

	jsonW := bufio.NewWriter(metaJSONFile)
	ndjsonW := bufio.NewWriter(metaNDJSONFile)
	skippedW := bufio.NewWriter(skippedTempFile)

	cw := &countingWriter{w: dst}
	zw := zip.NewWriter(cw)
	defer func() { _ = zw.Close() }()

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

	writeCompact := func(w *bufio.Writer, v any) error {
		b, err := utils.MarshalNoEscapeHTML(v)
		if err != nil {
			return err
		}
		_, err = w.Write(b)
		return err
	}

	_, _ = jsonW.WriteString("{")
	verBytes, _ := utils.MarshalNoEscapeHTML(1)
	expBytes, _ := utils.MarshalNoEscapeHTML(header["exported_at"])
	appBytes, _ := utils.MarshalNoEscapeHTML(header["app"])
	_, _ = jsonW.WriteString(`"schema_version":` + string(verBytes))
	_, _ = jsonW.WriteString(`,"exported_at":` + string(expBytes))
	_, _ = jsonW.WriteString(`,"app":` + string(appBytes))
	if opts.Collection != nil {
		colBytes, _ := utils.MarshalNoEscapeHTML(opts.Collection)
		_, _ = jsonW.WriteString(`,"collection":` + string(colBytes))
	}
	_, _ = jsonW.WriteString(`,"images":[`)

	ndHeader := map[string]any{
		"type":           "header",
		"schema_version": header["schema_version"],
		"exported_at":    header["exported_at"],
		"app":            header["app"],
	}
	if opts.Collection != nil {
		ndHeader["collection"] = opts.Collection
	}
	if err := writeCompact(ndjsonW, ndHeader); err != nil {
		return ZipFileResult{}, err
	}
	_ = ndjsonW.WriteByte('\n')

	usedNames := make(map[string]bool)
	exportedIDs := make(map[string]bool)
	var processedCount, exportedCount, missingCount int64
	firstSkipped := true
	appendSkipped := func(sk SkippedEntry) error {
		if !firstSkipped {
			_ = skippedW.WriteByte(',')
		}
		firstSkipped = false
		if err := writeCompact(skippedW, sk); err != nil {
			return err
		}
		if err := writeCompact(ndjsonW, map[string]any{"type": "skipped", "entry": sk}); err != nil {
			return err
		}
		_ = ndjsonW.WriteByte('\n')
		missingCount++
		return nil
	}

	for _, sk := range opts.InitialSkipped {
		if err := appendSkipped(sk); err != nil {
			return ZipFileResult{}, err
		}
	}
	initialSkippedCount := missingCount

	firstImage := true
	copyBuf := make([]byte, 256*1024)
	for _, row := range entries {
		if ctx.Err() != nil {
			return ZipFileResult{}, ctx.Err()
		}
		processedCount++
		imgPath, ok := media.SafeImagePath(cfg.ImagesDir, row.Entry.Filename)
		var info os.FileInfo
		var statErr error
		if ok {
			info, statErr = os.Stat(imgPath)
		}
		if !ok || statErr != nil || !info.Mode().IsRegular() {
			idCopy := row.Entry.ID
			if err := appendSkipped(SkippedEntry{
				ID:       &idCopy,
				Filename: row.Entry.Filename,
				Reason:   "image_file_missing",
			}); err != nil {
				return ZipFileResult{}, err
			}
		} else {
			arcBase := UniqueExportName(filepath.Base(imgPath), usedNames)
			metaEntry := buildExportMetadataImage(row, arcBase, info.Size())
			exportedIDs[metaEntry.ID] = true
			if !firstImage {
				_ = jsonW.WriteByte(',')
			}
			firstImage = false
			if err := writeCompact(jsonW, metaEntry); err != nil {
				return ZipFileResult{}, err
			}
			if err := writeCompact(ndjsonW, map[string]any{"type": "image", "image": metaEntry}); err != nil {
				return ZipFileResult{}, err
			}
			_ = ndjsonW.WriteByte('\n')
			exportedCount++

			hdr := &zip.FileHeader{
				Name:     "images/" + arcBase,
				Method:   zip.Store,
				Modified: info.ModTime().UTC(),
			}
			hdr.UncompressedSize64 = uint64(info.Size())
			w, err := zw.CreateHeader(hdr)
			if err != nil {
				return ZipFileResult{}, err
			}
			f, err := os.Open(imgPath)
			if err != nil {
				return ZipFileResult{}, err
			}
			_, copyErr := io.CopyBuffer(w, f, copyBuf)
			_ = f.Close()
			if copyErr != nil {
				return ZipFileResult{}, copyErr
			}
		}

		denom := max(int64(1), max(opts.RequestedCount, processedCount+initialSkippedCount))
		prepUnits := min(denom, processedCount+initialSkippedCount)
		if processedCount == 1 || processedCount%10 == 0 || prepUnits >= denom {
			pct := min(20, int((prepUnits*20+denom/2)/denom))
			emit(map[string]any{
				"status":          "running",
				"stage":           "preparing",
				"message":         "Preparing gallery ZIP entries",
				"progress":        pct,
				"processed_count": prepUnits,
				"requested_count": denom,
				"exported_count":  exportedCount,
				"missing_count":   missingCount,
			})
		}
	}

	_, _ = jsonW.WriteString("]")
	archiveCols := make([]gallerystore.ExportedCollection, 0, len(collections))
	for _, col := range collections {
		ids := make([]string, 0, len(col.ImageIDs))
		for _, id := range col.ImageIDs {
			if exportedIDs[id] {
				ids = append(ids, id)
			}
		}
		if len(ids) > 0 || opts.IncludeEmptyCollections || (opts.Collection != nil && col.ID == opts.Collection.ID) {
			cp := col
			cp.ImageIDs = ids
			archiveCols = append(archiveCols, cp)
		}
	}
	_, _ = jsonW.WriteString(`,"collections":`)
	if err := writeCompact(jsonW, archiveCols); err != nil {
		return ZipFileResult{}, err
	}
	for _, col := range archiveCols {
		if err := writeCompact(ndjsonW, map[string]any{"type": "collection", "collection": col}); err != nil {
			return ZipFileResult{}, err
		}
		_ = ndjsonW.WriteByte('\n')
	}

	_ = skippedW.Flush()
	_ = skippedTempFile.Close()
	if missingCount > 0 {
		_, _ = jsonW.WriteString(`,"skipped":[`)
		sf, err := os.Open(skippedTempPath)
		if err != nil {
			return ZipFileResult{}, err
		}
		_, copyErr := io.CopyBuffer(jsonW, sf, copyBuf)
		_ = sf.Close()
		if copyErr != nil {
			return ZipFileResult{}, copyErr
		}
		_, _ = jsonW.WriteString("]")
	}
	_, _ = jsonW.WriteString("}")
	if err := jsonW.Flush(); err != nil {
		return ZipFileResult{}, err
	}
	if err := ndjsonW.Flush(); err != nil {
		return ZipFileResult{}, err
	}
	_ = metaJSONFile.Close()
	_ = metaNDJSONFile.Close()

	addFileToZip := func(srcPath, arcName string) error {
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
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			return err
		}
		f, err := os.Open(srcPath)
		if err != nil {
			return err
		}
		_, copyErr := io.CopyBuffer(w, f, copyBuf)
		_ = f.Close()
		return copyErr
	}

	if err := addFileToZip(metaJSONPath, "metadata.json"); err != nil {
		return ZipFileResult{}, err
	}
	if err := addFileToZip(metaNDJSONPath, "metadata.ndjson"); err != nil {
		return ZipFileResult{}, err
	}
	if err := zw.Close(); err != nil {
		return ZipFileResult{}, err
	}

	bytesTotal := cw.count.Load()
	finalReq := max(opts.RequestedCount, processedCount+initialSkippedCount)
	emit(map[string]any{
		"status":         "running",
		"stage":          writeStage,
		"message":        "Writing ZIP archive",
		"progress":       100,
		"bytes_total":    bytesTotal,
		"bytes_written":  bytesTotal,
		"exported_count": exportedCount,
		"missing_count":  missingCount,
	})

	return ZipFileResult{
		RequestedCount: finalReq,
		ExportedCount:  exportedCount,
		MissingCount:   missingCount,
		BytesTotal:     bytesTotal,
	}, nil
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
	res, err := StreamGalleryZip(ctx, cfg, collections, entries, bw, opts)
	if err != nil {
		cleanup()
		return ZipFileResult{}, err
	}
	if err := bw.Flush(); err != nil {
		cleanup()
		return ZipFileResult{}, err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return ZipFileResult{}, err
	}
	if err := os.Rename(tmpPath, destination); err != nil {
		_ = os.Remove(tmpPath)
		return ZipFileResult{}, err
	}
	return res, nil
}
