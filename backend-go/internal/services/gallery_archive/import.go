package galleryarchive

import (
	"archive/zip"
	"bufio"
	"bytes"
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
			trimmed := bytes.TrimSpace(line)
			if len(trimmed) > 0 {
				var rec map[string]any
				if jerr := json.Unmarshal(trimmed, &rec); jerr != nil {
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

// ImportArchive is one opened and validated import ZIP. The validated manifest is reused for
// every metadata pass so a single import never re-opens or re-validates the archive.
type ImportArchive struct {
	readCloser *zip.ReadCloser
	manifest   ImportZipManifest
}

// OpenImportArchive opens zipPath once and validates ZIP bomb, path, and metadata limits.
func OpenImportArchive(zipPath string, cfg *config.Config) (*ImportArchive, error) {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return nil, &ImportValidationError{Message: "Import file must be a valid ZIP"}
	}
	manifest, err := ValidateImportZip(&zr.Reader, cfg)
	if err != nil {
		_ = zr.Close()
		return nil, err
	}
	return &ImportArchive{readCloser: zr, manifest: manifest}, nil
}

// Close releases the underlying ZIP reader.
func (a *ImportArchive) Close() error {
	return a.readCloser.Close()
}

// iterMetadataEntries visits metadata entries in archive order for both metadata formats.
// metadata.json is flattened into the same {"type": "collection"|"image"} record stream as
// metadata.ndjson, with collections visited before images. When requireImages is true,
// metadata.json must contain an "images" list.
func (a *ImportArchive) iterMetadataEntries(cfg *config.Config, requireImages bool, fn func(rec map[string]any) error) error {
	if a.manifest.UseNDJSON {
		return iterNDJSONRecords(a.manifest, cfg, fn)
	}
	meta, err := readMetadataJSON(a.manifest, cfg)
	if err != nil {
		return err
	}
	if cVal, exists := meta["collections"]; exists && cVal != nil {
		arr, ok := cVal.([]any)
		if !ok {
			return &ImportValidationError{Message: "Import collections must be a list"}
		}
		for _, item := range arr {
			if err := fn(map[string]any{"type": "collection", "collection": item}); err != nil {
				return err
			}
		}
	}
	imgs, hasImagesList := meta["images"].([]any)
	if !hasImagesList {
		if requireImages {
			return &ImportValidationError{Message: "metadata.json images must be a list"}
		}
		return nil
	}
	for _, item := range imgs {
		if m, ok := item.(map[string]any); ok && m != nil {
			if err := fn(map[string]any{"type": "image", "image": m}); err != nil {
				return err
			}
		}
	}
	return nil
}

// importCollectionSet accumulates collection metadata and image source IDs during one pass.
type importCollectionSet struct {
	maxCols    int
	maxEntries int
	raw        []any
	sourceIDs  []string
}

func newImportCollectionSet(cfg *config.Config) *importCollectionSet {
	return &importCollectionSet{
		maxCols:    max(0, cfg.ImportMaxCollections),
		maxEntries: max(0, cfg.ImportMaxEntries),
	}
}

func (c *importCollectionSet) addCollection(raw any) error {
	if len(c.raw) >= c.maxCols {
		return &ImportValidationError{Message: "Import metadata contains too many collections"}
	}
	c.raw = append(c.raw, raw)
	return nil
}

func (c *importCollectionSet) addImageRecord(img map[string]any) error {
	if len(c.sourceIDs) >= c.maxEntries {
		return &ImportValidationError{Message: "Import metadata contains too many entries"}
	}
	id, _ := img["id"].(string)
	c.sourceIDs = append(c.sourceIDs, id)
	return nil
}

// finish validates the accumulated collections and normalizes them for restoration.
func (c *importCollectionSet) finish() ([]gallerystore.ExportedCollection, error) {
	if len(c.raw) > 0 {
		seenSrc := make(map[string]bool)
		for _, id := range c.sourceIDs {
			if id == "" {
				continue
			}
			if seenSrc[id] {
				return nil, &ImportValidationError{Message: "Import metadata has ambiguous image IDs"}
			}
			seenSrc[id] = true
		}
	}

	maxEntries := c.maxEntries
	cols := make([]gallerystore.ExportedCollection, 0, len(c.raw))
	hasDefault := false
	for _, rawItem := range c.raw {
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

func (a *ImportArchive) collectCollections(cfg *config.Config) (*importCollectionSet, error) {
	set := newImportCollectionSet(cfg)
	err := a.iterMetadataEntries(cfg, false, func(rec map[string]any) error {
		switch rec["type"] {
		case "collection":
			return set.addCollection(rec["collection"])
		case "image":
			if img, ok := rec["image"].(map[string]any); ok && img != nil {
				return set.addImageRecord(img)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return set, nil
}

// CountEntries counts importable images matching count_import_gallery_entries.
func (a *ImportArchive) CountEntries(cfg *config.Config) (int, error) {
	maxUpload := uint64(max(0, cfg.MaxFileSizeMB)) * 1024 * 1024
	maxEntries := max(0, cfg.ImportMaxEntries)
	maxPixels := int64(cfg.MaxImagePixels)
	if maxPixels <= 0 {
		maxPixels = 100_000_000
	}

	count := 0
	seen := make(map[string]bool)
	err := a.iterMetadataEntries(cfg, true, func(rec map[string]any) error {
		if rec["type"] != "image" {
			return nil
		}
		img, ok := rec["image"].(map[string]any)
		if !ok || img == nil {
			return nil
		}
		zipName := metadataEntryZipName(img, a.manifest.FilesByName)
		zf, exists := a.manifest.FilesByName[zipName]
		if !exists {
			return nil
		}
		ext := strings.ToLower(path.Ext(zipName))
		if !media.ImageFileExtensions[ext] {
			return nil
		}
		if seen[zipName] {
			return &ImportValidationError{Message: "Import metadata references an image more than once"}
		}
		seen[zipName] = true
		if ext == ".svg" {
			data, err := readMemberBounded(zf, maxUpload, "Imported image is too large")
			if err != nil {
				return err
			}
			if _, _, _, err := imaging.ValidateGeneratedImageBytes(data, path.Base(zipName), "image/svg+xml", int(maxUpload), maxPixels); err != nil {
				return nil
			}
		}
		count++
		if count > maxEntries {
			return &ImportValidationError{Message: "Import metadata contains too many entries"}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return count, nil
}

// Collections reads and validates collection metadata in one metadata pass.
func (a *ImportArchive) Collections(cfg *config.Config) ([]gallerystore.ExportedCollection, error) {
	set, err := a.collectCollections(cfg)
	if err != nil {
		return nil, err
	}
	return set.finish()
}

// ParsedImport holds everything one validated archive pass produced.
type ParsedImport struct {
	Records     []gallerystore.ImportRecord
	Collections []gallerystore.ExportedCollection
	Processed   int64
	Skipped     int64
}

// Parse validates and stages every importable archive image to disk while collecting
// collection metadata, in one metadata pass and with one image resident in memory at a time.
// On error every staged temp file is removed again.
func (a *ImportArchive) Parse(cfg *config.Config, progress ProgressCallback) (*ParsedImport, error) {
	maxUpload := uint64(max(0, cfg.MaxFileSizeMB)) * 1024 * 1024
	maxOutput := uint64(max(0, cfg.ImportMaxOutputMB)) * 1024 * 1024
	maxEntries := max(0, cfg.ImportMaxEntries)
	maxPixels := int64(cfg.MaxImagePixels)
	if maxPixels <= 0 {
		maxPixels = 100_000_000
	}

	out := &ParsedImport{}
	collections := newImportCollectionSet(cfg)
	usedNames := make(map[string]bool)
	usedIDs := make(map[string]bool)
	seenMembers := make(map[string]bool)
	nextSuffix := make(map[string]int)

	var outputBytes uint64

	emit := func() {
		if progress != nil {
			progress(map[string]any{
				"status":          "running",
				"stage":           "validating",
				"message":         "Validating import archive entries",
				"processed_count": out.Processed,
				"exported_count":  int64(len(out.Records)),
				"missing_count":   out.Skipped,
			})
		}
	}

	skip := func() error {
		out.Skipped++
		emit()
		return nil
	}

	err := a.iterMetadataEntries(cfg, true, func(rec map[string]any) error {
		switch rec["type"] {
		case "collection":
			return collections.addCollection(rec["collection"])
		case "image":
		default:
			return nil
		}
		rawEntry, ok := rec["image"].(map[string]any)
		if !ok || rawEntry == nil {
			return nil
		}
		if err := collections.addImageRecord(rawEntry); err != nil {
			return err
		}

		out.Processed++
		if int(out.Processed) > maxEntries {
			return &ImportValidationError{Message: "Import metadata contains too many entries"}
		}
		exportedFilename, _ := rawEntry["filename"].(string)
		zipName := metadataEntryZipName(rawEntry, a.manifest.FilesByName)
		zf, exists := a.manifest.FilesByName[zipName]
		if !exists {
			return skip()
		}
		ext := strings.ToLower(path.Ext(zipName))
		if !media.ImageFileExtensions[ext] {
			return skip()
		}
		if seenMembers[zipName] {
			return &ImportValidationError{Message: "Import metadata references an image more than once"}
		}
		seenMembers[zipName] = true

		imgBytes, rerr := readMemberBounded(zf, maxUpload, "Imported image is too large")
		if rerr != nil {
			return rerr
		}
		if len(imgBytes) == 0 {
			return skip()
		}
		outputBytes += uint64(len(imgBytes))
		if outputBytes > maxOutput {
			return &ImportValidationError{Message: "Imported image output size exceeds limit"}
		}

		checkName := exportedFilename
		if checkName == "" {
			checkName = zipName
		}
		ct := media.ImageContentTypeForFilename(zipName)
		_, width, height, verr := imaging.ValidateGeneratedImageBytes(imgBytes, path.Base(checkName), ct, int(maxUpload), maxPixels)
		if verr != nil {
			return skip()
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

		record, serr := gallerystore.StageImportRecord(cfg, rawID, entryCopy, fn, imgBytes, width, height)
		if serr != nil {
			return serr
		}
		out.Records = append(out.Records, record)
		emit()
		return nil
	})
	if err != nil {
		gallerystore.CleanupImportRecords(out.Records)
		return nil, err
	}

	cols, cerr := collections.finish()
	if cerr != nil {
		gallerystore.CleanupImportRecords(out.Records)
		return nil, cerr
	}
	out.Collections = cols
	return out, nil
}

// CountImportGalleryEntries validates zipPath and counts importable images matching count_import_gallery_entries.
func CountImportGalleryEntries(zipPath string, cfg *config.Config) (int, error) {
	archive, err := OpenImportArchive(zipPath, cfg)
	if err != nil {
		return 0, err
	}
	defer func() { _ = archive.Close() }()
	return archive.CountEntries(cfg)
}

// ReadArchiveCollections reads and validates collection metadata inside zipPath.
func ReadArchiveCollections(zipPath string, cfg *config.Config) ([]gallerystore.ExportedCollection, error) {
	archive, err := OpenImportArchive(zipPath, cfg)
	if err != nil {
		return nil, err
	}
	defer func() { _ = archive.Close() }()
	return archive.Collections(cfg)
}

// ParseImportArchive validates and stages one import archive in a single pass, returning both
// the staged image records and the collection metadata the archive restores.
func ParseImportArchive(zipPath string, cfg *config.Config, progress ProgressCallback) (*ParsedImport, error) {
	archive, err := OpenImportArchive(zipPath, cfg)
	if err != nil {
		return nil, err
	}
	defer func() { _ = archive.Close() }()
	return archive.Parse(cfg, progress)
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
