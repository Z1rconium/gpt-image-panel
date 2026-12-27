package imaging

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

var OrientationRewriteFormats = map[string]bool{
	"jpeg": true,
	"png":  true,
	"tiff": true,
	"webp": true,
}

// ErrImageExceedsByteLimit reports that an input or normalized output exceeds
// the configured compressed-image byte limit.
var ErrImageExceedsByteLimit = errors.New("image file exceeds byte limit")

// NormalizeImageFileOptions bounds validation and connects EXIF rewriting to
// the caller's shared memory and temp-disk reservations.
type NormalizeImageFileOptions struct {
	MaxPixels int64
	MaxBytes  int64
	MaskSize  *[2]int

	// ReserveInputBytes acquires compressed-input memory before os.ReadFile.
	// The reservation is held while raw is referenced and also covers growth
	// between stat and read.
	ReserveInputBytes func(ctx context.Context, bytes int64) (func(), error)
	// ReserveDecodedPixels receives the source pixel count before an EXIF
	// decode. The returned release is called when decoding/encoding finishes.
	ReserveDecodedPixels func(ctx context.Context, pixels int64) (func(), error)
	// ReserveOutputBytes runs after encoding and before the temporary output
	// file is written. additional is needed because the original and replacement
	// both exist until the atomic rename.
	ReserveOutputBytes func(ctx context.Context, additional int64) error
	// CommitOutputBytes runs after a successful rename to replace the original
	// size with the normalized size in the caller's disk reservation.
	CommitOutputBytes func(ctx context.Context, previous, normalized int64) error
}

func orientationUprightSize(w, h, orient int) (int, int) {
	if orient >= 5 && orient <= 8 {
		return h, w
	}
	return w, h
}

// ValidateAndNormalizeImageFile validates raster bytes and re-encodes upright when EXIF orientation != 1
// (unless maskSize matches the untouched raw dimensions). Replacement uses a
// same-directory temporary file and rename so failed validation or writes do
// not truncate the original.
func ValidateAndNormalizeImageFile(
	ctx context.Context,
	path string,
	filename, contentType string,
	opts NormalizeImageFileOptions,
) (format string, width, height int, byteSize int64, err error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", 0, 0, 0, err
	}
	if !info.Mode().IsRegular() {
		return "", 0, 0, 0, fmt.Errorf("image path is not a regular file")
	}
	if opts.MaxBytes > 0 && info.Size() > opts.MaxBytes {
		return "", 0, 0, 0, fmt.Errorf("%w: %d > %d", ErrImageExceedsByteLimit, info.Size(), opts.MaxBytes)
	}
	reservedInput := info.Size()
	if opts.ReserveInputBytes != nil && reservedInput > 0 {
		release, rerr := opts.ReserveInputBytes(ctx, reservedInput)
		if rerr != nil {
			return "", 0, 0, 0, rerr
		}
		defer release()
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", 0, 0, 0, err
	}
	if actualInput := int64(len(raw)); actualInput > reservedInput && opts.ReserveInputBytes != nil {
		// A local file can grow after stat. Account for the additional raw
		// buffer before validating or decoding it; shrinking is safely over-
		// reserved until this function returns.
		release, rerr := opts.ReserveInputBytes(ctx, actualInput-reservedInput)
		if rerr != nil {
			return "", 0, 0, 0, rerr
		}
		defer release()
	}
	if opts.MaxBytes > 0 && int64(len(raw)) > opts.MaxBytes {
		return "", 0, 0, 0, fmt.Errorf("%w: %d > %d", ErrImageExceedsByteLimit, len(raw), opts.MaxBytes)
	}
	detectedFmt, err := ValidateImageHeaderBytes(raw, filename, contentType)
	if err != nil {
		return "", 0, 0, 0, err
	}
	// Zero-pixel-decode header probe: W/H/Orientation plus the pixel-cap check.
	header, err := ProbeHeader(raw, opts.MaxPixels)
	if err != nil {
		return "", 0, 0, 0, err
	}
	w, h, orient := header.W, header.H, header.Orientation
	needsRewrite := orient > 1 && OrientationRewriteFormats[detectedFmt]
	if needsRewrite {
		upW, upH := orientationUprightSize(w, h, orient)
		if opts.MaskSize != nil && (*opts.MaskSize == [2]int{w, h}) && (upW != w || upH != h) {
			needsRewrite = false
		}
	}
	if !needsRewrite {
		// Streaming full-decode integrity check without materializing pixels.
		if _, _, err := InspectRaster(raw, opts.MaxPixels); err != nil {
			return "", 0, 0, 0, err
		}
		return detectedFmt, w, h, int64(len(raw)), nil
	}

	if opts.ReserveDecodedPixels != nil {
		release, rerr := opts.ReserveDecodedPixels(ctx, int64(w)*int64(h))
		if rerr != nil {
			return "", 0, 0, 0, rerr
		}
		defer release()
	}
	upright, err := AutorotateDecodeRGBA(raw, opts.MaxPixels)
	if err != nil {
		return "", 0, 0, 0, err
	}
	bands := 4
	if !upright.HasAlpha {
		bands = 3
	}
	quality := -1
	lossless := false
	switch detectedFmt {
	case "jpeg":
		quality = 95
	case "png":
		quality = 6
	case "webp":
		lossless = true
	}
	reencoded, err := EncodeRasterBandSelect(upright.RGBA, upright.W, upright.H, 4, bands, detectedFmt, quality, lossless, upright.ICCProfile)
	if err != nil {
		return "", 0, 0, 0, err
	}
	if opts.MaxBytes > 0 && int64(len(reencoded)) > opts.MaxBytes {
		return "", 0, 0, 0, fmt.Errorf("%w: normalized size %d > %d", ErrImageExceedsByteLimit, len(reencoded), opts.MaxBytes)
	}
	if opts.ReserveOutputBytes != nil {
		if rerr := opts.ReserveOutputBytes(ctx, int64(len(reencoded))); rerr != nil {
			return "", 0, 0, 0, rerr
		}
	}
	if err := writeFileAtomic(path, reencoded, info.Mode().Perm()); err != nil {
		return "", 0, 0, 0, err
	}
	if opts.CommitOutputBytes != nil {
		if cerr := opts.CommitOutputBytes(ctx, int64(len(raw)), int64(len(reencoded))); cerr != nil {
			// The rename has already happened. Restore the original staged bytes
			// before reporting the accounting failure; the caller will remove the
			// staged file and release its reservation on this error path.
			if rerr := writeFileAtomic(path, raw, info.Mode().Perm()); rerr != nil {
				return "", 0, 0, 0, fmt.Errorf("output accounting failed: %v; restoring original failed: %w", cerr, rerr)
			}
			return "", 0, 0, 0, cerr
		}
	}
	return detectedFmt, upright.W, upright.H, int64(len(reencoded)), nil
}

// writeFileAtomic replaces path only after the complete new contents have
// been written and closed successfully. The temporary file is on the same
// filesystem, so rename is atomic and every earlier failure preserves path.
func writeFileAtomic(path string, data []byte, mode os.FileMode) (err error) {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".image-normalize-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer func() {
		_ = tmp.Close()
		if err != nil {
			_ = os.Remove(tmpPath)
		}
	}()
	if err = tmp.Chmod(mode); err != nil {
		return err
	}
	if _, err = tmp.Write(data); err != nil {
		return err
	}
	if err = tmp.Sync(); err != nil {
		return err
	}
	if err = tmp.Close(); err != nil {
		return err
	}
	if err = os.Rename(tmpPath, path); err != nil {
		return err
	}
	return nil
}
