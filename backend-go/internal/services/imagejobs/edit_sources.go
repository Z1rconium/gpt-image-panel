package imagejobs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	_ "image/png"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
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

	MaxEditSourceImages = 16
	MaxEditMaskBytes    = 4 * 1024 * 1024
	EditInputLimitBytes = 50 * 1024 * 1024
	MaskTooLargeDetail  = "Mask is too large. Max size is 4 MB."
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
	ctx context.Context,
	src io.Reader,
	filename, contentType string,
	emptyDetail, tooLargeDetail, readErrDetail string,
	maxBytes int64,
	validateDecode bool,
	orientationMaskSize *[2]int,
	galleryImageID string,
	reservations ...*EditUploadReservation,
) (EditImageSource, error) {
	if maxBytes <= 0 {
		maxBytes = s.maxUploadBytes()
	}
	var reservation *EditUploadReservation
	if len(reservations) > 0 {
		reservation = reservations[0]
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
			if reservation != nil {
				// Gallery/legacy copies do not use reservationReader: acquire
				// each actual chunk before it reaches the temp file. Streamed
				// multipart calls pass no reservation here and retain their
				// existing reader as the sole input-byte counter.
				if rerr := reservation.reserveAdditional(ctx, int64(n)); rerr != nil {
					return EditImageSource{}, rerr
				}
			}
			if _, werr := f.Write(chunk); werr != nil {
				return EditImageSource{}, &domainerr.DomainError{Status: http.StatusInternalServerError, Detail: readErrDetail, Err: werr}
			}
		}
		if errors.Is(rerr, io.EOF) {
			break
		}
		if rerr != nil {
			// Streaming readers may inject their own admission errors (e.g. the
			// P1-10 upload reservation); those carry their response status and
			// must not be downgraded to a generic read failure.
			var domErr *domainerr.DomainError
			if errors.As(rerr, &domErr) {
				return EditImageSource{}, domErr
			}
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
		normW, normH, normBytes, verr := s.NormalizeStagedEditSource(ctx, tempPath, filename, contentType, orientationMaskSize, reservations...)
		if verr != nil {
			return EditImageSource{}, verr
		}
		w, h, total = normW, normH, normBytes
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
	ctx context.Context,
	path, filename, contentType string,
	emptyDetail, tooLargeDetail, readErrDetail string,
	maxBytes int64,
	orientationMaskSize *[2]int,
	galleryImageID string,
	reservations ...*EditUploadReservation,
) (EditImageSource, error) {
	f, err := os.Open(path)
	if err != nil {
		return EditImageSource{}, &domainerr.DomainError{Status: http.StatusInternalServerError, Detail: readErrDetail, Err: err}
	}
	defer f.Close()
	return s.CopyEditSourceStreamToTemp(
		ctx, f, filename, contentType, emptyDetail, tooLargeDetail, readErrDetail, maxBytes, true, orientationMaskSize, galleryImageID, reservations...,
	)
}

// NormalizeStagedEditSource runs the decode validation for an already spooled
// edit-source temp file (P1-10): full-decode integrity check plus EXIF
// autorotation (unless maskSize suppresses the rewrite), writing W/H and the
// possibly re-encoded size back into src. Streaming staging defers this call
// until every part is staged, so out-of-order mask parts still bound the first
// image's EXIF/mask relationship.
func (s *Service) NormalizeStagedEditSource(ctx context.Context, tempPath, filename, contentType string, maskSize *[2]int, reservations ...*EditUploadReservation) (int, int, int64, error) {
	maxPixels := int64(100_000_000)
	if cfg := s.cfgStore.Load(); cfg != nil && cfg.MaxImagePixels > 0 {
		maxPixels = int64(cfg.MaxImagePixels)
	}
	var reservation *EditUploadReservation
	if len(reservations) > 0 {
		reservation = reservations[0]
	}
	opts := imaging.NormalizeImageFileOptions{
		MaxPixels: maxPixels,
		MaxBytes:  s.maxUploadBytes(),
		MaskSize:  maskSize,
		ReserveInputBytes: func(ctx context.Context, bytes int64) (func(), error) {
			release, err := s.upstream.ReserveMemoryBytes(ctx, bytes)
			if err != nil {
				return nil, &domainerr.DomainError{Status: http.StatusTooManyRequests, Detail: "Image processing capacity is busy. Please retry later.", Err: err}
			}
			return release, nil
		},
		ReserveDecodedPixels: func(_ context.Context, pixels int64) (func(), error) {
			release, err := s.upstream.TryReservePostProcessing(pixels)
			if err != nil {
				return nil, &domainerr.DomainError{Status: http.StatusTooManyRequests, Detail: "Image processing capacity is busy. Please retry later.", Err: err}
			}
			return release, nil
		},
	}
	if reservation != nil {
		opts.ReserveOutputBytes = reservation.reserveAdditional
		opts.CommitOutputBytes = func(ctx context.Context, previous, _ int64) error {
			return reservation.releaseReplacedInput(ctx, previous)
		}
	}
	_, w, h, byteSize, err := imaging.ValidateAndNormalizeImageFile(ctx, tempPath, filename, contentType, opts)
	if err != nil {
		var domErr *domainerr.DomainError
		if errors.As(err, &domErr) {
			return 0, 0, 0, domErr
		}
		if errors.Is(err, imaging.ErrImageExceedsByteLimit) {
			return 0, 0, 0, &domainerr.DomainError{Status: http.StatusRequestEntityTooLarge, Detail: "Image exceeds the configured byte limit", Err: err}
		}
		return 0, 0, 0, &domainerr.DomainError{Status: http.StatusBadRequest, Detail: err.Error(), Err: err}
	}
	return w, h, byteSize, nil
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
func (s *Service) ReadGalleryEditSource(ctx context.Context, imageID string, orientationMaskSize *[2]int, reservations ...*EditUploadReservation) (EditImageSource, error) {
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
	st, serr := os.Stat(path)
	if serr != nil || !st.Mode().IsRegular() {
		return EditImageSource{}, &domainerr.DomainError{Status: http.StatusNotFound, Detail: "Gallery image file not found"}
	}
	ct := media.ImageContentTypeForFilename(filepath.Base(path))
	maxMB := 50
	if cfg != nil && cfg.MaxFileSizeMB > 0 {
		maxMB = cfg.MaxFileSizeMB
	}
	tooLargeDetail := fmt.Sprintf("Gallery image is too large. Max size is %d MB.", maxMB)
	maxBytes := int64(maxMB) * 1024 * 1024
	if st.Size() > maxBytes {
		return EditImageSource{}, &domainerr.DomainError{Status: http.StatusBadRequest, Detail: tooLargeDetail}
	}
	var reservation *EditUploadReservation
	if len(reservations) > 0 {
		reservation = reservations[0]
	}
	return s.CopyEditSourceFileToTemp(
		ctx,
		path,
		filepath.Base(path),
		ct,
		"Gallery image is empty",
		tooLargeDetail,
		"Failed to read gallery image",
		maxBytes,
		orientationMaskSize,
		imageID,
		reservation,
	)
}

// ReadGalleryReferenceEditSources validates and stages gallery reference images into temp storage.
func (s *Service) ReadGalleryReferenceEditSources(
	ctx context.Context,
	referenceIDs []string,
	orientationMaskSize *[2]int,
	reservations ...*EditUploadReservation,
) ([]EditImageSource, error) {
	cfg := s.cfgStore.Load()
	maxMB := 50
	if cfg != nil && cfg.MaxFileSizeMB > 0 {
		maxMB = cfg.MaxFileSizeMB
	}
	maxBytes := int64(maxMB) * 1024 * 1024
	var reservation *EditUploadReservation
	if len(reservations) > 0 {
		reservation = reservations[0]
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
		st, serr := os.Stat(path)
		if serr != nil || !st.Mode().IsRegular() {
			CleanupEditSources(out)
			return nil, &domainerr.DomainError{Status: http.StatusNotFound, Detail: "Gallery image file not found: " + refID}
		}
		if st.Size() > maxBytes {
			CleanupEditSources(out)
			return nil, &domainerr.DomainError{Status: http.StatusBadRequest, Detail: fmt.Sprintf("Gallery reference image is too large. Max size is %d MB.", maxMB)}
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
			ctx,
			path,
			filepath.Base(path),
			ct,
			"Gallery reference image is empty",
			fmt.Sprintf("Gallery reference image is too large. Max size is %d MB.", maxMB),
			"Failed to read gallery reference image",
			maxBytes,
			maskSz,
			refID,
			reservation,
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
// It also sweeps pre-enqueue upload reservation rows (P1-10) left behind by
// crashed requests; this is best-effort because the sweep self-heals on the
// next tick and the temp-file sweep below must still run.
func (s *Service) CleanupStaleEditSources(ctx context.Context) error {
	dir := s.EditSourcesTempDir()
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if s.store != nil {
		_, _ = s.store.CleanupStaleEditUploadReservations(ctx, ijstore.EditUploadReservationTTL, time.Now())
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

// ResolveUploadContentType resolves an uploaded multipart file's normalized image MIME type.
func ResolveUploadContentType(fh *multipart.FileHeader) string {
	return ResolveUploadContentTypeMeta(fh.Filename, fh.Header.Get("Content-Type"))
}

// ResolveUploadContentTypeMeta is ResolveUploadContentType for raw part metadata,
// so streaming multipart parsing classifies parts identically (P1-10).
func ResolveUploadContentTypeMeta(filename, contentType string) string {
	ct := strings.TrimSpace(contentType)
	if i := strings.IndexByte(ct, ';'); i >= 0 {
		ct = strings.TrimSpace(ct[:i])
	}
	if strings.HasPrefix(strings.ToLower(ct), "image/") {
		return strings.ToLower(ct)
	}
	return media.ImageContentTypeForFilename(filename)
}

// IsRasterImageUpload reports whether fh has an accepted raster image extension and non-SVG MIME type.
func IsRasterImageUpload(fh *multipart.FileHeader) bool {
	return IsRasterImageUploadMeta(fh.Filename, fh.Header.Get("Content-Type"))
}

// IsRasterImageUploadMeta is IsRasterImageUpload for raw part metadata (P1-10).
func IsRasterImageUploadMeta(filename, contentType string) bool {
	ext := strings.ToLower(filepath.Ext(filename))
	if !media.ImageFileExtensions[ext] {
		return false
	}
	ct := ResolveUploadContentTypeMeta(filename, contentType)
	return ct != "image/svg+xml" && strings.HasPrefix(ct, "image/") && ct != "application/octet-stream"
}

func collectMultipartFileHeaders(mf *multipart.Form, keys ...string) []*multipart.FileHeader {
	if mf == nil {
		return nil
	}
	var out []*multipart.FileHeader
	for _, k := range keys {
		out = append(out, mf.File[k]...)
	}
	return out
}

func extractMultipartReferenceIDs(mf *multipart.Form) []string {
	if mf == nil {
		return nil
	}
	seen := make(map[string]bool)
	var out []string
	for _, k := range []string{"reference_image_id", "reference_image_id[]"} {
		for _, raw := range mf.Value[k] {
			trimmed := strings.TrimSpace(raw)
			if trimmed != "" && !seen[trimmed] {
				seen[trimmed] = true
				out = append(out, trimmed)
			}
		}
	}
	return out
}

func sniffMaskDimensions(mask *EditImageSource) *[2]int {
	if mask == nil || mask.TempPath == "" {
		return nil
	}
	f, err := os.Open(mask.TempPath)
	if err != nil {
		return nil
	}
	defer f.Close()
	cfg, _, err := image.DecodeConfig(f)
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 {
		return nil
	}
	dims := [2]int{cfg.Width, cfg.Height}
	return &dims
}

func (s *Service) readEditUploadSources(ctx context.Context, uploads []*multipart.FileHeader, orientationMaskSize *[2]int, reservations ...*EditUploadReservation) ([]EditImageSource, error) {
	cfg := s.cfgStore.Load()
	maxMB := 50
	if cfg != nil && cfg.MaxFileSizeMB > 0 {
		maxMB = cfg.MaxFileSizeMB
	}
	var reservation *EditUploadReservation
	if len(reservations) > 0 {
		reservation = reservations[0]
	}
	var out []EditImageSource
	for i, fh := range uploads {
		if !IsRasterImageUpload(fh) {
			CleanupEditSources(out)
			return nil, &domainerr.DomainError{Status: http.StatusBadRequest, Detail: "Upload must be an image file."}
		}
		f, err := fh.Open()
		if err != nil {
			CleanupEditSources(out)
			return nil, &domainerr.DomainError{Status: http.StatusInternalServerError, Detail: "Failed to read uploaded image", Err: err}
		}
		var maskDim *[2]int
		if i == 0 {
			maskDim = orientationMaskSize
		}
		fname := fh.Filename
		if fname == "" {
			fname = "image.png"
		}
		src, serr := s.CopyEditSourceStreamToTemp(
			ctx,
			f,
			fname,
			ResolveUploadContentType(fh),
			"Uploaded image is empty.",
			"Uploaded image is too large. Max size is "+strconv.Itoa(maxMB)+" MB.",
			"Failed to read uploaded image",
			int64(maxMB)*1024*1024,
			true,
			maskDim,
			"",
			reservation,
		)
		_ = f.Close()
		if serr != nil {
			CleanupEditSources(out)
			return nil, serr
		}
		out = append(out, src)
	}
	return out, nil
}

func (s *Service) readEditUploadMask(ctx context.Context, mf *multipart.Form, reservations ...*EditUploadReservation) (*EditImageSource, error) {
	if mf == nil {
		return nil, nil
	}
	vals := mf.File["mask"]
	if len(vals) == 0 {
		return nil, nil
	}
	if len(vals) > 1 {
		return nil, &domainerr.DomainError{Status: http.StatusBadRequest, Detail: "Only one mask is supported."}
	}
	fh := vals[0]
	if !IsRasterImageUpload(fh) || ResolveUploadContentType(fh) != "image/png" {
		return nil, &domainerr.DomainError{Status: http.StatusBadRequest, Detail: "Mask must be a PNG file."}
	}
	f, err := fh.Open()
	if err != nil {
		return nil, &domainerr.DomainError{Status: http.StatusInternalServerError, Detail: "Failed to read mask upload", Err: err}
	}
	defer f.Close()
	fname := fh.Filename
	if fname == "" {
		fname = "mask.png"
	}
	src, err := s.CopyEditSourceStreamToTemp(
		ctx,
		f,
		fname,
		"image/png",
		"Mask file is empty.",
		MaskTooLargeDetail,
		"Failed to read mask upload",
		MaxEditMaskBytes,
		false,
		nil,
		"",
		reservations...,
	)
	if err != nil {
		return nil, err
	}
	src.Role = "mask"
	return &src, nil
}

func (s *Service) readEditUploadMarkup(ctx context.Context, mf *multipart.Form, reservations ...*EditUploadReservation) (*EditImageSource, error) {
	if mf == nil {
		return nil, nil
	}
	vals := mf.File["markup"]
	if len(vals) == 0 {
		return nil, nil
	}
	if len(mf.File["mask"]) > 0 {
		return nil, &domainerr.DomainError{Status: http.StatusUnprocessableEntity, Detail: "Mask and markup cannot be combined"}
	}
	if len(vals) != 1 {
		return nil, &domainerr.DomainError{Status: http.StatusUnprocessableEntity, Detail: "Upload one PNG markup layer"}
	}
	fh := vals[0]
	f, err := fh.Open()
	if err != nil {
		return nil, &domainerr.DomainError{Status: http.StatusInternalServerError, Detail: "Failed to read markup", Err: err}
	}
	defer f.Close()
	cfg := s.cfgStore.Load()
	maxBytes := int64(EditInputLimitBytes - 1)
	if cfg != nil && cfg.MaxFileSizeMB > 0 {
		cfgCap := int64(cfg.MaxFileSizeMB) * 1024 * 1024
		if cfgCap < maxBytes {
			maxBytes = cfgCap
		}
	}
	fname := fh.Filename
	if fname == "" {
		fname = "markup.png"
	}
	src, err := s.CopyEditSourceStreamToTemp(
		ctx,
		f,
		fname,
		"image/png",
		"Markup is empty",
		"Markup must be smaller than 50 MiB",
		"Failed to read markup",
		maxBytes,
		true,
		nil,
		"",
		reservations...,
	)
	if err != nil {
		return nil, err
	}
	src.Role = "markup"
	return &src, nil
}

// PrepareEditInputs validates and stages uploaded sources, gallery references, mask, and markup from an edit form.
// On error, all staged temp files are automatically removed.
func (s *Service) PrepareEditInputs(ctx context.Context, form *multipart.Form, galleryPrimaryID string, reservations ...*EditUploadReservation) (*EditInputs, error) {
	var reservation *EditUploadReservation
	if len(reservations) > 0 {
		reservation = reservations[0]
	}
	if reservation == nil {
		var err error
		reservation, err = s.AcquireEditUploadReservation(ctx, 0)
		if err != nil {
			return nil, err
		}
	}
	var staged []EditImageSource
	cleanupOnErr := true
	defer func() {
		if cleanupOnErr {
			if len(staged) > 0 {
				CleanupEditSources(staged)
			}
			// Release capacity only after the corresponding files are gone.
			reservation.Release()
		}
	}()

	markupSrc, err := s.readEditUploadMarkup(ctx, form, reservation)
	if err != nil {
		return nil, err
	}
	if markupSrc != nil {
		staged = append(staged, *markupSrc)
	}

	maskSrc, err := s.readEditUploadMask(ctx, form, reservation)
	if err != nil {
		return nil, err
	}
	if maskSrc != nil {
		staged = append(staged, *maskSrc)
	}

	refIDs := extractMultipartReferenceIDs(form)
	if galleryPrimaryID != "" {
		filtered := refIDs[:0]
		for _, id := range refIDs {
			if id != galleryPrimaryID {
				filtered = append(filtered, id)
			}
		}
		refIDs = filtered
	}

	uploads := collectMultipartFileHeaders(form, "image", "image[]")
	hasGalleryPrimary := galleryPrimaryID != ""
	totalPre := len(uploads) + len(refIDs)
	if hasGalleryPrimary {
		totalPre++
	}
	if totalPre > MaxEditSourceImages {
		return nil, &domainerr.DomainError{Status: http.StatusBadRequest, Detail: "At most 16 edit source images are supported."}
	}
	if totalPre == 0 {
		return nil, &domainerr.DomainError{Status: http.StatusUnprocessableEntity, Detail: "Upload image is required."}
	}

	maskDim := sniffMaskDimensions(maskSrc)
	var sources []EditImageSource

	if hasGalleryPrimary {
		prim, gerr := s.ReadGalleryEditSource(ctx, galleryPrimaryID, maskDim, reservation)
		if gerr != nil {
			return nil, gerr
		}
		sources = append(sources, prim)
		staged = append(staged, prim)
		if len(uploads) > 0 {
			upSrcs, uerr := s.readEditUploadSources(ctx, uploads, nil, reservation)
			if uerr != nil {
				return nil, uerr
			}
			sources = append(sources, upSrcs...)
			staged = append(staged, upSrcs...)
		}
		if len(refIDs) > 0 {
			refSrcs, rerr := s.ReadGalleryReferenceEditSources(ctx, refIDs, nil, reservation)
			if rerr != nil {
				return nil, rerr
			}
			sources = append(sources, refSrcs...)
			staged = append(staged, refSrcs...)
		}
	} else if len(uploads) > 0 {
		upSrcs, uerr := s.readEditUploadSources(ctx, uploads, maskDim, reservation)
		if uerr != nil {
			return nil, uerr
		}
		sources = append(sources, upSrcs...)
		staged = append(staged, upSrcs...)
		if len(refIDs) > 0 {
			refSrcs, rerr := s.ReadGalleryReferenceEditSources(ctx, refIDs, nil, reservation)
			if rerr != nil {
				return nil, rerr
			}
			sources = append(sources, refSrcs...)
			staged = append(staged, refSrcs...)
		}
	} else {
		refSrcs, rerr := s.ReadGalleryReferenceEditSources(ctx, refIDs, maskDim, reservation)
		if rerr != nil {
			return nil, rerr
		}
		sources = append(sources, refSrcs...)
		staged = append(staged, refSrcs...)
	}

	if len(sources) == 0 {
		return nil, &domainerr.DomainError{Status: http.StatusUnprocessableEntity, Detail: "Upload image is required."}
	}
	if len(sources) > MaxEditSourceImages {
		return nil, &domainerr.DomainError{Status: http.StatusBadRequest, Detail: "At most 16 edit source images are supported."}
	}

	cleanupOnErr = false
	return &EditInputs{
		Sources:           sources,
		Mask:              maskSrc,
		Markup:            markupSrc,
		UploadReservation: reservation,
	}, nil
}
