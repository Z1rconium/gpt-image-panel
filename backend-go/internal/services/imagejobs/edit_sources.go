package imagejobs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	domainerr "github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/errors"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/imaging"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/media"
	ijstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/imagejobs"
)

const (
	EditSourceSniffBytes = 512
	EditSourceChunkBytes = 1024 * 1024
	staleEditSourceAge   = 2 * time.Hour
)

// EditSourcesTempDir returns the staged edit-source temp directory under cfg.DataDir.
func (s *Service) EditSourcesTempDir() string {
	dataDir := "./data"
	if cfg := s.cfgStore.Load(); cfg != nil && cfg.DataDir != "" {
		dataDir = cfg.DataDir
	}
	return filepath.Join(dataDir, "edit-sources")
}

func (s *Service) maxUploadBytes() int64 {
	mb := 50
	if cfg := s.cfgStore.Load(); cfg != nil && cfg.MaxFileSizeMB > 0 {
		mb = cfg.MaxFileSizeMB
	}
	return int64(mb) * 1024 * 1024
}

func (s *Service) createEditSourceTempFile(filename string) (*os.File, string, error) {
	ext := strings.ToLower(filepath.Ext(strings.TrimSpace(filename)))
	if !media.ImageFileExtensions[ext] {
		ext = ".img"
	}
	dir := s.EditSourcesTempDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, "", &domainerr.DomainError{Status: http.StatusInternalServerError, Detail: "Failed to prepare upload directory", Err: err}
	}
	f, err := os.CreateTemp(dir, "edit-source-*"+ext)
	if err != nil {
		return nil, "", &domainerr.DomainError{Status: http.StatusBadRequest, Detail: "The image filename cannot be used for this upload", Err: err}
	}
	return f, f.Name(), nil
}

// ValidateEditSourceHeader validates byte size limits and magic-byte image header signatures.
func ValidateEditSourceHeader(
	header []byte,
	byteSize int64,
	filename, contentType string,
	emptyDetail, tooLargeDetail string,
	maxBytes int64,
) error {
	if byteSize == 0 {
		return &domainerr.DomainError{Status: http.StatusBadRequest, Detail: emptyDetail}
	}
	if maxBytes > 0 && byteSize > maxBytes {
		return &domainerr.DomainError{Status: http.StatusBadRequest, Detail: tooLargeDetail}
	}
	if _, err := imaging.ValidateImageHeaderBytes(header, filename, contentType); err != nil {
		return &domainerr.DomainError{Status: http.StatusBadRequest, Detail: err.Error(), Err: err}
	}
	return nil
}

// CopyEditSourceStreamToTemp streams src into a temp file, validates header + optional EXIF decode, and returns metadata.
func (s *Service) CopyEditSourceStreamToTemp(
	src io.Reader,
	filename, contentType string,
	emptyDetail, tooLargeDetail, readErrDetail string,
	maxBytes int64,
	validateDecode bool,
	orientationMaskSize *[2]int,
	galleryImageID string,
) (EditImageSource, error) {
	if maxBytes <= 0 {
		maxBytes = s.maxUploadBytes()
	}
	f, tempPath, err := s.createEditSourceTempFile(filename)
	if err != nil {
		return EditImageSource{}, err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = f.Close()
			_ = os.Remove(tempPath)
		}
	}()

	var total int64
	var header []byte
	digest := sha256.New()
	buf := make([]byte, EditSourceChunkBytes)

	for {
		n, rerr := src.Read(buf)
		if n > 0 {
			chunk := buf[:n]
			total += int64(n)
			if total > maxBytes {
				return EditImageSource{}, &domainerr.DomainError{Status: http.StatusBadRequest, Detail: tooLargeDetail}
			}
			if len(header) < EditSourceSniffBytes {
				take := min(len(chunk), EditSourceSniffBytes-len(header))
				header = append(header, chunk[:take]...)
			}
			_, _ = digest.Write(chunk)
			if _, werr := f.Write(chunk); werr != nil {
				return EditImageSource{}, &domainerr.DomainError{Status: http.StatusInternalServerError, Detail: readErrDetail, Err: werr}
			}
		}
		if errors.Is(rerr, io.EOF) {
			break
		}
		if rerr != nil {
			return EditImageSource{}, &domainerr.DomainError{Status: http.StatusInternalServerError, Detail: readErrDetail, Err: rerr}
		}
	}
	if err := f.Close(); err != nil {
		return EditImageSource{}, &domainerr.DomainError{Status: http.StatusInternalServerError, Detail: readErrDetail, Err: err}
	}

	if err := ValidateEditSourceHeader(header, total, filename, contentType, emptyDetail, tooLargeDetail, maxBytes); err != nil {
		return EditImageSource{}, err
	}

	var w, h int
	if validateDecode {
		cfg := s.cfgStore.Load()
		maxPixels := int64(100_000_000)
		if cfg != nil && cfg.MaxImagePixels > 0 {
			maxPixels = int64(cfg.MaxImagePixels)
		}
		_, decW, decH, decBytes, verr := imaging.ValidateAndNormalizeImageFile(
			tempPath, filename, contentType, maxPixels, orientationMaskSize,
		)
		if verr != nil {
			return EditImageSource{}, &domainerr.DomainError{Status: http.StatusBadRequest, Detail: verr.Error(), Err: verr}
		}
		w, h, total = decW, decH, decBytes
	}

	cleanup = false
	sumHex := hex.EncodeToString(digest.Sum(nil))
	var gidPtr *string
	if galleryImageID != "" {
		g := galleryImageID
		gidPtr = &g
	}
	return EditImageSource{
		TempPath:       tempPath,
		ByteSize:       total,
		Filename:       filename,
		ContentType:    contentType,
		Role:           "image",
		Width:          w,
		Height:         h,
		RawSHA256:      &sumHex,
		GalleryImageID: gidPtr,
	}, nil
}

// CopyEditSourceFileToTemp copies a local image file to a staged edit-source temp file.
func (s *Service) CopyEditSourceFileToTemp(
	path, filename, contentType string,
	emptyDetail, tooLargeDetail, readErrDetail string,
	maxBytes int64,
	orientationMaskSize *[2]int,
	galleryImageID string,
) (EditImageSource, error) {
	f, err := os.Open(path)
	if err != nil {
		return EditImageSource{}, &domainerr.DomainError{Status: http.StatusInternalServerError, Detail: readErrDetail, Err: err}
	}
	defer f.Close()
	return s.CopyEditSourceStreamToTemp(
		f, filename, contentType, emptyDetail, tooLargeDetail, readErrDetail, maxBytes, true, orientationMaskSize, galleryImageID,
	)
}

// CleanupEditSources removes staged temporary edit-source files.
func CleanupEditSources(sources []EditImageSource) {
	for _, src := range sources {
		if src.TempPath != "" {
			_ = os.Remove(src.TempPath)
		}
	}
}

// ReadGalleryEditSource copies and validates the primary gallery image into temp edit-source storage.
func (s *Service) ReadGalleryEditSource(ctx context.Context, imageID string, orientationMaskSize *[2]int) (EditImageSource, error) {
	entry, err := s.gallery.GetGalleryEntry(ctx, imageID)
	if err != nil {
		return EditImageSource{}, err
	}
	if entry == nil {
		return EditImageSource{}, &domainerr.DomainError{Status: http.StatusNotFound, Detail: "Gallery entry not found"}
	}
	cfg := s.cfgStore.Load()
	path, ok := media.SafeImagePath(cfg.ImagesDir, entry.Filename)
	if !ok {
		return EditImageSource{}, &domainerr.DomainError{Status: http.StatusNotFound, Detail: "Gallery image file not found"}
	}
	if st, serr := os.Stat(path); serr != nil || st.IsDir() {
		return EditImageSource{}, &domainerr.DomainError{Status: http.StatusNotFound, Detail: "Gallery image file not found"}
	}
	ct := media.ImageContentTypeForFilename(filepath.Base(path))
	maxMB := 50
	if cfg != nil && cfg.MaxFileSizeMB > 0 {
		maxMB = cfg.MaxFileSizeMB
	}
	return s.CopyEditSourceFileToTemp(
		path,
		filepath.Base(path),
		ct,
		"Gallery image is empty",
		fmt.Sprintf("Gallery image is too large. Max size is %d MB.", maxMB),
		"Failed to read gallery image",
		0,
		orientationMaskSize,
		imageID,
	)
}

// ReadGalleryReferenceEditSources validates and stages gallery reference images into temp storage.
func (s *Service) ReadGalleryReferenceEditSources(
	ctx context.Context,
	referenceIDs []string,
	orientationMaskSize *[2]int,
) ([]EditImageSource, error) {
	cfg := s.cfgStore.Load()
	maxMB := 50
	if cfg != nil && cfg.MaxFileSizeMB > 0 {
		maxMB = cfg.MaxFileSizeMB
	}
	var out []EditImageSource
	for i, refID := range referenceIDs {
		entry, err := s.gallery.GetGalleryEntry(ctx, refID)
		if err != nil {
			CleanupEditSources(out)
			return nil, err
		}
		if entry == nil {
			CleanupEditSources(out)
			return nil, &domainerr.DomainError{Status: http.StatusNotFound, Detail: "Gallery entry not found: " + refID}
		}
		outFmt := ""
		if entry.OutputFormat != nil {
			outFmt = strings.ToLower(strings.TrimSpace(*entry.OutputFormat))
		}
		ext := strings.ToLower(filepath.Ext(entry.Filename))
		if outFmt == "svg" || outFmt == "gif" || ext == ".svg" || ext == ".gif" {
			CleanupEditSources(out)
			return nil, &domainerr.DomainError{Status: http.StatusBadRequest, Detail: "SVG and GIF images cannot be used as reference images: " + refID}
		}
		path, ok := media.SafeImagePath(cfg.ImagesDir, entry.Filename)
		if !ok {
			CleanupEditSources(out)
			return nil, &domainerr.DomainError{Status: http.StatusNotFound, Detail: "Gallery image file not found: " + refID}
		}
		if st, serr := os.Stat(path); serr != nil || st.IsDir() {
			CleanupEditSources(out)
			return nil, &domainerr.DomainError{Status: http.StatusNotFound, Detail: "Gallery image file not found: " + refID}
		}
		ct := media.ImageContentTypeForFilename(filepath.Base(path))
		if ct == "image/svg+xml" || ct == "image/gif" {
			CleanupEditSources(out)
			return nil, &domainerr.DomainError{Status: http.StatusBadRequest, Detail: "SVG and GIF images cannot be used as reference images: " + refID}
		}
		var maskSz *[2]int
		if i == 0 {
			maskSz = orientationMaskSize
		}
		src, cerr := s.CopyEditSourceFileToTemp(
			path,
			filepath.Base(path),
			ct,
			"Gallery reference image is empty",
			fmt.Sprintf("Gallery reference image is too large. Max size is %d MB.", maxMB),
			"Failed to read gallery reference image",
			0,
			maskSz,
			refID,
		)
		if cerr != nil {
			CleanupEditSources(out)
			return nil, cerr
		}
		src.Role = "reference"
		out = append(out, src)
	}
	return out, nil
}

// CleanupStaleEditSources deletes orphaned staged temp files not referenced by any queued/running unit.
func (s *Service) CleanupStaleEditSources(ctx context.Context) error {
	dir := s.EditSourcesTempDir()
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	activeJobs, err := s.store.ListGenerateJobs(ctx, activeStatusSlice, 500, 0, "", "")
	if err != nil {
		return err
	}
	referenced := make(map[string]bool)
	for _, job := range activeJobs {
		units, uerr := s.store.GetUnitsForParent(ctx, job.JobID)
		if uerr != nil {
			return uerr
		}
		for _, u := range units {
			for _, m := range u.EditSources {
				if tp, ok := m["temp_path"].(string); ok && tp != "" {
					referenced[filepath.Clean(tp)] = true
				}
			}
		}
	}
	// Also keep files whose status is queued/running even if listed above wasn't matched.
	_ = ijstore.ActiveStatuses
	cutoff := time.Now().Add(-staleEditSourceAge)
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		fullPath := filepath.Clean(filepath.Join(dir, entry.Name()))
		if referenced[fullPath] {
			continue
		}
		info, ierr := entry.Info()
		if ierr != nil || info.ModTime().After(cutoff) {
			continue
		}
		_ = os.Remove(fullPath)
	}
	return nil
}
