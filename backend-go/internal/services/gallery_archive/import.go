package galleryarchive

import (
	"archive/zip"
	"bufio"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"unicode"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/imaging"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/media"
	galleryschema "github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/gallery"
	gallerystore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/gallery"
)

const (
	MaxImportFilenameBytes          = 240
	ImportFilenameDedupeSuffixBytes = 16
)

var drivePrefixRe = regexp.MustCompile(`^[A-Za-z]:/`)

// ImportValidationError maps to HTTP 400 InvalidRequestError matching Python gallery_archive_import.py.
type ImportValidationError struct {
	Message string
}

func (e *ImportValidationError) Error() string { return e.Message }

// ImportZipManifest captures validated archive file entries and metadata format choice.
type ImportZipManifest struct {
	FilesByName map[string]*zip.File
	UseNDJSON   bool
}

func newImportUUIDv4() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return strings.Trim(s, "._")
	}
	var b strings.Builder
	for _, r := range s {
		rl := len(string(r))
		if b.Len()+rl > maxBytes {
			break
		}
		b.WriteRune(r)
	}
	return strings.Trim(b.String(), "._")
}

// SanitizeImportFilename mirrors backend/app/services/gallery_archive_import.py:sanitize_import_filename.
func SanitizeImportFilename(filename, fallbackExt string) string {
	base := path.Base(strings.ReplaceAll(filename, `\`, "/"))
	suffix := strings.ToLower(path.Ext(base))
	if !media.ImageFileExtensions[suffix] {
		if media.ImageFileExtensions[fallbackExt] {
			suffix = fallbackExt
		} else {
			suffix = ".png"
		}
	}
	stem := strings.TrimSuffix(base, path.Ext(base))
	if stem == "" {
		stem = newImportUUIDv4()
	}
	var b strings.Builder
	for _, r := range stem {
		if unicode.IsLetter(r) || unicode.IsNumber(r) || r == '-' || r == '_' || r == '.' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	safeStem := strings.Trim(b.String(), "._")
	maxStemBytes := max(1, MaxImportFilenameBytes-len(suffix)-ImportFilenameDedupeSuffixBytes)
	if safeStem == "" {
		safeStem = newImportUUIDv4()
	}
	safeStem = truncateUTF8Bytes(safeStem, maxStemBytes)
	if safeStem == "" {
		safeStem = newImportUUIDv4()
	}
	return safeStem + suffix
}

// IsSafeZipMemberName rejects backslashes, absolute paths, drive prefixes, empty or `.`/`..` segments.
func IsSafeZipMemberName(name string) bool {
	if name == "" || strings.Contains(name, `\`) || strings.HasPrefix(name, "/") || drivePrefixRe.MatchString(name) {
		return false
	}
	for _, part := range strings.Split(name, "/") {
		if part == "" || part == "." || part == ".." {
			return false
		}
	}
	return true
}

func isDirInfo(f *zip.File) bool {
	return strings.HasSuffix(f.Name, "/") || f.FileInfo().IsDir()
}

// ValidateImportZip checks all ZIP bomb and path-safety limits matching backend/app/services/gallery_archive_import.py.
func ValidateImportZip(zr *zip.Reader, cfg *config.Config) (ImportZipManifest, error) {
	maxFiles := max(0, cfg.ImportMaxFiles)
	maxUploadBytes := uint64(max(0, cfg.MaxFileSizeMB)) * 1024 * 1024
	maxUncompressed := uint64(max(0, cfg.ImportMaxUncompressedMB)) * 1024 * 1024
	maxMetadataBytes := uint64(max(0, cfg.ImportMaxMetadataBytes))
	maxRatio := cfg.ImportMaxCompressionRatio
	if maxRatio < 0 {
		maxRatio = 0
	}

	var fileCount int
	filesByName := make(map[string]*zip.File)
	var totalUncompressed, totalCompressed uint64
	var metaJSON, metaNDJSON *zip.File

	for _, f := range zr.File {
		if isDirInfo(f) {
			continue
		}
		fileCount++
		if fileCount > maxFiles {
			return ImportZipManifest{}, &ImportValidationError{Message: "Import archive contains too many files"}
		}
		if !IsSafeZipMemberName(f.Name) {
			return ImportZipManifest{}, &ImportValidationError{Message: "Import archive contains unsafe paths"}
		}
		if _, dup := filesByName[f.Name]; dup {
			return ImportZipManifest{}, &ImportValidationError{Message: "Import archive contains duplicate paths"}
		}
		filesByName[f.Name] = f

		switch f.Name {
		case "metadata.json":
			metaJSON = f
		case "metadata.ndjson":
			metaNDJSON = f
		default:
			if media.ImageFileExtensions[strings.ToLower(path.Ext(f.Name))] {
				if f.UncompressedSize64 > maxUploadBytes {
					return ImportZipManifest{}, &ImportValidationError{Message: "Imported image is too large"}
				}
			}
		}

		totalUncompressed += f.UncompressedSize64
		totalCompressed += f.CompressedSize64
		if totalUncompressed > maxUncompressed {
			return ImportZipManifest{}, &ImportValidationError{Message: "Import archive uncompressed size exceeds limit"}
		}
		if f.UncompressedSize64 > 0 {
			if f.CompressedSize64 == 0 || float64(f.UncompressedSize64)/float64(f.CompressedSize64) > maxRatio {
				return ImportZipManifest{}, &ImportValidationError{Message: "Import archive compression ratio exceeds limit"}
			}
		}
	}

	if totalCompressed > 0 && float64(totalUncompressed)/float64(totalCompressed) > maxRatio {
		return ImportZipManifest{}, &ImportValidationError{Message: "Import archive aggregate compression ratio exceeds limit"}
	}
	if metaJSON == nil && metaNDJSON == nil {
		return ImportZipManifest{}, &ImportValidationError{Message: "metadata.json is required"}
	}
	selected := metaNDJSON
	selectedName := "metadata.ndjson"
	if selected == nil {
		selected = metaJSON
		selectedName = "metadata.json"
	}
	if selected.UncompressedSize64 > maxMetadataBytes {
		return ImportZipManifest{}, &ImportValidationError{Message: selectedName + " is too large"}
	}
	return ImportZipManifest{
		FilesByName: filesByName,
		UseNDJSON:   metaNDJSON != nil,
	}, nil
}

func readMemberBounded(f *zip.File, limit uint64, tooLargeErr string) ([]byte, error) {
	rc, err := f.Open()
	if err != nil {
		return nil, err
	}
	defer func() { _ = rc.Close() }()
	data, err := io.ReadAll(io.LimitReader(rc, int64(limit)+1))
	if err != nil {
		return nil, err
	}
	if uint64(len(data)) > limit {
		return nil, &ImportValidationError{Message: tooLargeErr}
	}
	return data, nil
}

func readMetadataJSON(manifest ImportZipManifest, cfg *config.Config) (map[string]any, error) {
	f := manifest.FilesByName["metadata.json"]
	if f == nil {
		return nil, &ImportValidationError{Message: "metadata.json is required"}
	}
	limit := uint64(max(0, cfg.ImportMaxMetadataBytes))
	raw, err := readMemberBounded(f, limit, "metadata.json is too large")
	if err != nil {
		return nil, err
	}
	var parsed map[string]any
	if err := json.Unmarshal(raw, &parsed); err != nil || parsed == nil {
		return nil, &ImportValidationError{Message: "metadata.json is invalid"}
	}
	return parsed, nil
}

func iterNDJSONRecords(manifest ImportZipManifest, cfg *config.Config, fn func(map[string]any) error) error {
	f := manifest.FilesByName["metadata.ndjson"]
	if f == nil {
		return &ImportValidationError{Message: "metadata.ndjson is required"}
	}
	maxTotal := max(0, cfg.ImportMaxMetadataBytes)
	lineLimit := max(0, min(maxTotal, cfg.ImportMaxMetadataLineBytes))

	rc, err := f.Open()
	if err != nil {
		return err
	}
	defer func() { _ = rc.Close() }()

	reader := bufio.NewReaderSize(rc, min(64*1024, lineLimit+1))
	totalBytes := 0
	for {
		line, err := reader.ReadBytes('\n')
		if len(line) > 0 {
			totalBytes += len(line)
			if totalBytes > maxTotal {
				return &ImportValidationError{Message: "metadata.ndjson is too large"}
			}
			// Match Python readline(line_limit + 1) check: a line longer than lineLimit+1 bytes or >lineLimit without trailing \n.
			if len(line) > lineLimit+1 || (len(line) > lineLimit && line[len(line)-1] != '\n') {
				return &ImportValidationError{Message: "metadata.ndjson line is too large"}
			}
			trimmed := strings.TrimSpace(string(line))
			if trimmed != "" {
				var rec map[string]any
				if jerr := json.Unmarshal([]byte(trimmed), &rec); jerr != nil {
					return &ImportValidationError{Message: "metadata.ndjson is invalid"}
				}
				if rec != nil {
					if cbErr := fn(rec); cbErr != nil {
						return cbErr
					}
				}
			}
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return &ImportValidationError{Message: "metadata.ndjson is invalid"}
		}
	}
	return nil
}

func metadataEntryZipName(entry map[string]any, files map[string]*zip.File) string {
	exported, _ := entry["filename"].(string)
	if _, ok := files[exported]; ok {
		return exported
	}
	return "images/" + exported
}

func extractRawImagesFromZip(manifest ImportZipManifest, cfg *config.Config) ([]map[string]any, error) {
	maxEntries := max(0, cfg.ImportMaxEntries)
	if manifest.UseNDJSON {
		var out []map[string]any
		err := iterNDJSONRecords(manifest, cfg, func(rec map[string]any) error {
			typ, _ := rec["type"].(string)
			if typ != "image" {
				return nil
			}
			img, ok := rec["image"].(map[string]any)
			if !ok || img == nil {
				return nil
			}
			out = append(out, img)
			if len(out) > maxEntries {
				return &ImportValidationError{Message: "Import metadata contains too many entries"}
			}
			return nil
		})
		return out, err
	}

	meta, err := readMetadataJSON(manifest, cfg)
	if err != nil {
		return nil, err
	}
	rawList, ok := meta["images"].([]any)
	if !ok {
		return nil, &ImportValidationError{Message: "metadata.json images must be a list"}
	}
	if len(rawList) > maxEntries {
		return nil, &ImportValidationError{Message: "Import metadata contains too many entries"}
	}
	out := make([]map[string]any, 0, len(rawList))
	for _, item := range rawList {
		if m, ok := item.(map[string]any); ok && m != nil {
			out = append(out, m)
		}
	}
	return out, nil
}

// CountImportGalleryEntries validates zipPath and counts importable images matching count_import_gallery_entries.
func CountImportGalleryEntries(zipPath string, cfg *config.Config) (int, error) {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return 0, &ImportValidationError{Message: "Import file must be a valid ZIP"}
	}
	defer func() { _ = zr.Close() }()

	manifest, err := ValidateImportZip(&zr.Reader, cfg)
	if err != nil {
		return 0, err
	}
	rawImages, err := extractRawImagesFromZip(manifest, cfg)
	if err != nil {
		return 0, err
	}

	maxUpload := uint64(max(0, cfg.MaxFileSizeMB)) * 1024 * 1024
	maxEntries := max(0, cfg.ImportMaxEntries)
	maxPixels := int64(cfg.MaxImagePixels)
	if maxPixels <= 0 {
		maxPixels = 100_000_000
	}

	count := 0
	seen := make(map[string]bool)
	for _, rawEntry := range rawImages {
		zipName := metadataEntryZipName(rawEntry, manifest.FilesByName)
		zf, exists := manifest.FilesByName[zipName]
		if !exists {
			continue
		}
		ext := strings.ToLower(path.Ext(zipName))
		if !media.ImageFileExtensions[ext] {
			continue
		}
		if seen[zipName] {
			return 0, &ImportValidationError{Message: "Import metadata references an image more than once"}
		}
		seen[zipName] = true
		if ext == ".svg" {
			data, err := readMemberBounded(zf, maxUpload, "Imported image is too large")
			if err != nil {
				return 0, err
			}
			if _, _, _, err := imaging.ValidateGeneratedImageBytes(data, path.Base(zipName), "image/svg+xml", int(maxUpload), maxPixels); err != nil {
				continue
			}
		}
		count++
		if count > maxEntries {
			return 0, &ImportValidationError{Message: "Import metadata contains too many entries"}
		}
	}
	return count, nil
}

// ReadArchiveCollections reads and validates collection metadata inside zipPath.
func ReadArchiveCollections(zipPath string, cfg *config.Config) ([]gallerystore.ExportedCollection, error) {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return nil, &ImportValidationError{Message: "Import file must be a valid ZIP"}
	}
	defer func() { _ = zr.Close() }()

	manifest, err := ValidateImportZip(&zr.Reader, cfg)
	if err != nil {
		return nil, err
	}

	maxCols := max(0, cfg.ImportMaxCollections)
	maxEntries := max(0, cfg.ImportMaxEntries)

	var rawCols []any
	var sourceIDs []string
	if manifest.UseNDJSON {
		err := iterNDJSONRecords(manifest, cfg, func(rec map[string]any) error {
			switch rec["type"] {
			case "collection":
				if len(rawCols) >= maxCols {
					return &ImportValidationError{Message: "Import metadata contains too many collections"}
				}
				rawCols = append(rawCols, rec["collection"])
			case "image":
				if img, ok := rec["image"].(map[string]any); ok && img != nil {
					if len(sourceIDs) >= maxEntries {
						return &ImportValidationError{Message: "Import metadata contains too many entries"}
					}
					id, _ := img["id"].(string)
					sourceIDs = append(sourceIDs, id)
				}
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	} else {
		meta, err := readMetadataJSON(manifest, cfg)
		if err != nil {
			return nil, err
		}
		if cVal, exists := meta["collections"]; exists && cVal != nil {
			arr, ok := cVal.([]any)
			if !ok {
				return nil, &ImportValidationError{Message: "Import collections must be a list"}
			}
			rawCols = arr
		}
		if imgs, ok := meta["images"].([]any); ok {
			for _, item := range imgs {
				if m, ok := item.(map[string]any); ok && m != nil {
					id, _ := m["id"].(string)
					sourceIDs = append(sourceIDs, id)
				}
			}
		}
	}

	if len(rawCols) > maxCols {
		return nil, &ImportValidationError{Message: "Import metadata contains too many collections"}
	}
	if len(rawCols) > 0 {
		seenSrc := make(map[string]bool)
		for _, id := range sourceIDs {
			if id == "" {
				continue
			}
			if seenSrc[id] {
				return nil, &ImportValidationError{Message: "Import metadata has ambiguous image IDs"}
			}
			seenSrc[id] = true
		}
	}

	cols := make([]gallerystore.ExportedCollection, 0, len(rawCols))
	hasDefault := false
	for _, rawItem := range rawCols {
		item, ok := rawItem.(map[string]any)
		if !ok || item == nil {
			return nil, &ImportValidationError{Message: "Import collection is invalid"}
		}
		rawName, ok := item["name"].(string)
		if !ok {
			return nil, &ImportValidationError{Message: "Import collection is invalid"}
		}
		isDef := false
		if rawDef, hasDefKey := item["is_default"]; hasDefKey && rawDef != nil {
			b, ok := rawDef.(bool)
			if !ok {
				return nil, &ImportValidationError{Message: "Import collection default is invalid"}
			}
			if b && hasDefault {
				return nil, &ImportValidationError{Message: "Import collection default is invalid"}
			}
			isDef = b
			hasDefault = hasDefault || isDef
		}

		var rawAlias *string
		if rawAliasVal, hasAlias := item["asset_alias"]; hasAlias && rawAliasVal != nil {
			s, ok := rawAliasVal.(string)
			if !ok {
				return nil, &ImportValidationError{Message: "Import collection is invalid"}
			}
			rawAlias = &s
		}

		rawIDsVal, ok := item["image_ids"].([]any)
		if !ok || len(rawIDsVal) > maxEntries {
			return nil, &ImportValidationError{Message: "Import collection is invalid"}
		}
		seenIDs := make(map[string]bool, len(rawIDsVal))
		ids := make([]string, 0, len(rawIDsVal))
		for _, v := range rawIDsVal {
			s, ok := v.(string)
			if !ok || s == "" || seenIDs[s] {
				return nil, &ImportValidationError{Message: "Import collection is invalid"}
			}
			seenIDs[s] = true
			ids = append(ids, s)
		}

		normName, err := galleryschema.NormalizeCollectionName(rawName)
		if err != nil {
			return nil, &ImportValidationError{Message: "Import collection is invalid"}
		}
		normAlias, err := galleryschema.NormalizeAssetAlias(rawAlias)
		if err != nil {
			return nil, &ImportValidationError{Message: "Import collection is invalid"}
		}
		cols = append(cols, gallerystore.ExportedCollection{
			Name:       normName,
			AssetAlias: normAlias,
			IsDefault:  isDef,
			ImageIDs:   ids,
		})
	}
	return cols, nil
}

// ParseImportRecords validates and materializes import records from zipPath, invoking progress updates as validation advances.
func ParseImportRecords(
	zipPath string,
	cfg *config.Config,
	progress ProgressCallback,
) ([]gallerystore.ImportRecord, int64, int64, error) {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return nil, 0, 0, &ImportValidationError{Message: "Import file must be a valid ZIP"}
	}
	defer func() { _ = zr.Close() }()

	manifest, err := ValidateImportZip(&zr.Reader, cfg)
	if err != nil {
		return nil, 0, 0, err
	}
	rawImages, err := extractRawImagesFromZip(manifest, cfg)
	if err != nil {
		return nil, 0, 0, err
	}

	maxUpload := uint64(max(0, cfg.MaxFileSizeMB)) * 1024 * 1024
	maxOutput := uint64(max(0, cfg.ImportMaxOutputMB)) * 1024 * 1024
	maxEntries := max(0, cfg.ImportMaxEntries)
	maxPixels := int64(cfg.MaxImagePixels)
	if maxPixels <= 0 {
		maxPixels = 100_000_000
	}

	var records []gallerystore.ImportRecord
	usedNames := make(map[string]bool)
	usedIDs := make(map[string]bool)
	seenMembers := make(map[string]bool)
	nextSuffix := make(map[string]int)

	var processedCount, importableCount, skippedCount int64
	var outputBytes uint64

	emit := func() {
		if progress != nil {
			progress(map[string]any{
				"status":          "running",
				"stage":           "validating",
				"message":         "Validating import archive entries",
				"processed_count": processedCount,
				"exported_count":  importableCount,
				"missing_count":   skippedCount,
			})
		}
	}

	for _, rawEntry := range rawImages {
		processedCount++
		if int(processedCount) > maxEntries {
			return nil, 0, 0, &ImportValidationError{Message: "Import metadata contains too many entries"}
		}
		exportedFilename, _ := rawEntry["filename"].(string)
		zipName := metadataEntryZipName(rawEntry, manifest.FilesByName)
		zf, ok := manifest.FilesByName[zipName]
		if !ok {
			skippedCount++
			emit()
			continue
		}
		ext := strings.ToLower(path.Ext(zipName))
		if !media.ImageFileExtensions[ext] {
			skippedCount++
			emit()
			continue
		}
		if seenMembers[zipName] {
			return nil, 0, 0, &ImportValidationError{Message: "Import metadata references an image more than once"}
		}
		seenMembers[zipName] = true

		imgBytes, rerr := readMemberBounded(zf, maxUpload, "Imported image is too large")
		if rerr != nil {
			return nil, 0, 0, rerr
		}
		if len(imgBytes) == 0 {
			skippedCount++
			emit()
			continue
		}
		outputBytes += uint64(len(imgBytes))
		if outputBytes > maxOutput {
			return nil, 0, 0, &ImportValidationError{Message: "Imported image output size exceeds limit"}
		}

		checkName := exportedFilename
		if checkName == "" {
			checkName = zipName
		}
		ct := media.ImageContentTypeForFilename(zipName)
		if _, _, _, verr := imaging.ValidateGeneratedImageBytes(imgBytes, path.Base(checkName), ct, int(maxUpload), maxPixels); verr != nil {
			skippedCount++
			emit()
			continue
		}

		origBase := path.Base(strings.ReplaceAll(checkName, `\`, "/"))
		fn := SanitizeImportFilename(origBase, ".png")
		fnExt := filepath.Ext(fn)
		fnBase := strings.TrimSuffix(fn, fnExt)
		for usedNames[fn] {
			key := fnBase + "\x00" + fnExt
			counter := max(1, nextSuffix[key])
			fn = fmt.Sprintf("%s_%d%s", fnBase, counter, fnExt)
			nextSuffix[key] = counter + 1
		}
		usedNames[fn] = true

		rawID, _ := rawEntry["id"].(string)
		imageID := rawID
		if imageID == "" {
			imageID = newImportUUIDv4()
		}
		for usedIDs[imageID] {
			imageID = newImportUUIDv4()
		}
		usedIDs[imageID] = true

		entryCopy := make(map[string]any, len(rawEntry)+3)
		for k, v := range rawEntry {
			entryCopy[k] = v
		}
		entryCopy["id"] = imageID
		entryCopy["filename"] = fn
		importableCount++
		emit()

		records = append(records, gallerystore.ImportRecord{
			SourceID:   rawID,
			Entry:      entryCopy,
			ImageBytes: imgBytes,
		})
	}
	return records, processedCount, skippedCount, nil
}

// StreamUploadToTempfile writes multipart archive bytes into dir bounded by maxBytes.
func StreamUploadToTempfile(src io.Reader, maxBytes int64, dir string) (string, int64, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", 0, err
	}
	f, err := os.CreateTemp(dir, "gallery-import-*.zip")
	if err != nil {
		return "", 0, err
	}
	tmpPath := f.Name()
	cleanup := func() {
		_ = f.Close()
		_ = os.Remove(tmpPath)
	}

	n, err := io.Copy(f, io.LimitReader(src, maxBytes+1))
	if err != nil {
		cleanup()
		return "", 0, err
	}
	if n > maxBytes {
		cleanup()
		return "", 0, &ImportValidationError{Message: "Uploaded archive is too large"}
	}
	if n == 0 {
		cleanup()
		return "", 0, &ImportValidationError{Message: "Uploaded archive is empty"}
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return "", 0, err
	}
	return tmpPath, n, nil
}
