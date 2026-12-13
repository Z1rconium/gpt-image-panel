package imaging

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
)

var (
	// ErrAnimatedImageRejected indicates animated GIF/WebP/APNG is rejected for AI analysis.
	ErrAnimatedImageRejected = errors.New("Animated images are not supported for AI analysis")
	// ErrInvalidVisionImage indicates header or pixel decoding failed.
	ErrInvalidVisionImage = errors.New("Image data must be a fully decodable supported raster image")
)

// VisionProbeResult holds dimension/draft metadata for memory-budget admission.
type VisionProbeResult struct {
	Format       string
	SourceWidth  int
	SourceHeight int
	DraftWidth   int
	DraftHeight  int
	HasAlpha     bool
	IsAnimated   bool
	// Orientation is the EXIF orientation (1..8); SourceWidth/SourceHeight are pre-rotation.
	Orientation int
}

// VisionPreviewResult mirrors assistant_client._prepare_vision_preview output.
type VisionPreviewResult struct {
	B64            string `json:"b64"`
	MimeType       string `json:"mime_type"`
	Bytes          int    `json:"bytes"`
	Width          int    `json:"width"`
	Height         int    `json:"height"`
	SourceWidth    int    `json:"source_width"`
	SourceHeight   int    `json:"source_height"`
	SourceHasAlpha bool   `json:"source_has_alpha"`
}

// UprightSize returns the source dimensions after EXIF autorotation.
func (p VisionProbeResult) UprightSize() (int, int) {
	if p.Orientation >= 5 && p.Orientation <= 8 {
		return p.SourceHeight, p.SourceWidth
	}
	return p.SourceWidth, p.SourceHeight
}

// IsAnimatedPNG returns true if PNG bytes contain an acTL chunk before the first IDAT chunk.
func IsAnimatedPNG(data []byte) bool {
	if !bytes.HasPrefix(data, []byte("\x89PNG\r\n\x1a\n")) {
		return false
	}
	pos := 8
	for pos+12 <= len(data) {
		chunkLen := int(binary.BigEndian.Uint32(data[pos : pos+4]))
		// Compare chunk types as bytes; no need to allocate a string per chunk.
		if bytes.Equal(data[pos+4:pos+8], []byte("acTL")) {
			return true
		}
		if bytes.Equal(data[pos+4:pos+8], []byte("IDAT")) || bytes.Equal(data[pos+4:pos+8], []byte("IEND")) {
			return false
		}
		if chunkLen < 0 || pos+12+chunkLen > len(data) {
			return false
		}
		pos += 12 + chunkLen
	}
	return false
}

func jpegDraftDimensions(w, h, maxSide int) (int, int) {
	if maxSide <= 0 {
		return w, h
	}
	for _, shrink := range []int{8, 4, 2} {
		dw := (w + shrink - 1) / shrink
		dh := (h + shrink - 1) / shrink
		if dw >= maxSide || dh >= maxSide {
			return max(1, dw), max(1, dh)
		}
	}
	return w, h
}

// ProbeVisionImage validates header magic, pixel limit, and estimates Pillow-equivalent draft dimensions.
func ProbeVisionImage(raw []byte, filename, contentType string, maxSide int, maxPixels int64) (VisionProbeResult, error) {
	detected, err := ValidateImageHeaderBytes(raw, filename, contentType)
	if err != nil {
		return VisionProbeResult{}, err
	}
	header, err := ProbeHeader(raw, maxPixels)
	if err != nil {
		return VisionProbeResult{}, ErrInvalidVisionImage
	}
	w, h := header.W, header.H
	isAnimated := header.Pages > 1 || (detected == "png" && IsAnimatedPNG(raw))
	dw, dh := w, h
	if detected == "jpeg" {
		dw, dh = jpegDraftDimensions(w, h, maxSide)
	}
	return VisionProbeResult{
		Format:       detected,
		SourceWidth:  w,
		SourceHeight: h,
		DraftWidth:   dw,
		DraftHeight:  dh,
		HasAlpha:     header.HasAlpha,
		IsAnimated:   isAnimated,
		Orientation:  header.Orientation,
	}, nil
}

// EncodeVisionPreview probes, decodes, EXIF-autorotates, downscales, and encodes a bounded PNG/JPEG preview.
func EncodeVisionPreview(
	raw []byte,
	filename, contentType string,
	maxSide, maxBytes int,
	maxPixels int64,
	byteLimitErrMsg string,
) (VisionPreviewResult, error) {
	probe, err := ProbeVisionImage(raw, filename, contentType, maxSide, maxPixels)
	if err != nil {
		return VisionPreviewResult{}, err
	}
	return EncodeVisionPreviewProbed(raw, probe, maxSide, maxBytes, maxPixels, byteLimitErrMsg)
}

// EncodeVisionPreviewProbed renders the preview for an already probed image, so the container
// header is parsed once per image even when the caller needed the probe for admission first.
func EncodeVisionPreviewProbed(
	raw []byte,
	probe VisionProbeResult,
	maxSide, maxBytes int,
	maxPixels int64,
	byteLimitErrMsg string,
) (VisionPreviewResult, error) {
	if maxSide <= 0 {
		maxSide = 1024
	}
	if maxBytes <= 0 {
		maxBytes = 1048576
	}
	if byteLimitErrMsg == "" {
		byteLimitErrMsg = "Image preview could not fit within the size limit"
	}
	if probe.IsAnimated {
		return VisionPreviewResult{}, ErrAnimatedImageRejected
	}

	// The probe already knows the upright size, so an oversized source can be decoded
	// straight to the fitted size instead of decoding full resolution and throwing it away.
	srcW, srcH := probe.UprightSize()
	hasAlpha := probe.HasAlpha

	fitW, fitH := srcW, srcH
	if srcW > maxSide || srcH > maxSide {
		ratio := min(float64(maxSide)/float64(srcW), float64(maxSide)/float64(srcH))
		fitW = max(1, int(math.Round(float64(srcW)*ratio)))
		fitH = max(1, int(math.Round(float64(srcH)*ratio)))
	}

	var pixels []byte
	if fitW != srcW || fitH != srcH {
		scaled, serr := DecodeRGBAScaled(raw, maxPixels, fitW, fitH, true)
		if serr == nil {
			pixels = scaled.RGBA
			fitW, fitH = scaled.W, scaled.H
		}
	}
	if pixels == nil {
		// Not oversized, or the scaled decode failed: fall back to a full decode.
		decoded, derr := AutorotateDecodeRGBA(raw, maxPixels)
		if derr != nil {
			return VisionPreviewResult{}, ErrInvalidVisionImage
		}
		pixels = decoded.RGBA
		hasAlpha = decoded.HasAlpha
		if srcW != decoded.W || srcH != decoded.H {
			// Header dimensions disagreed with the decoded image: recompute the fit box.
			srcW, srcH = decoded.W, decoded.H
			fitW, fitH = srcW, srcH
			if srcW > maxSide || srcH > maxSide {
				ratio := min(float64(maxSide)/float64(srcW), float64(maxSide)/float64(srcH))
				fitW = max(1, int(math.Round(float64(srcW)*ratio)))
				fitH = max(1, int(math.Round(float64(srcH)*ratio)))
			}
		}
		if fitW != srcW || fitH != srcH {
			resizedPixels, rerr := ResizeRGBA(pixels, srcW, srcH, fitW, fitH)
			if rerr != nil {
				return VisionPreviewResult{}, ErrInvalidVisionImage
			}
			pixels = resizedPixels
		}
	}

	scale := 1.0
	for {
		curW := max(1, int(math.Round(float64(fitW)*scale)))
		curH := max(1, int(math.Round(float64(fitH)*scale)))
		curPixels := pixels
		if curW != fitW || curH != fitH {
			var rerr error
			curPixels, rerr = ResizeRGBA(pixels, fitW, fitH, curW, curH)
			if rerr != nil {
				return VisionPreviewResult{}, fmt.Errorf("vision preview resize failed: %w", rerr)
			}
		}

		if hasAlpha {
			encoded, eerr := EncodeRaster(curPixels, curW, curH, 4, "png", 9, false, nil)
			if eerr == nil && len(encoded) <= maxBytes {
				return VisionPreviewResult{
					B64:            base64.StdEncoding.EncodeToString(encoded),
					MimeType:       "image/png",
					Bytes:          len(encoded),
					Width:          curW,
					Height:         curH,
					SourceWidth:    srcW,
					SourceHeight:   srcH,
					SourceHasAlpha: true,
				}, nil
			}
		} else {
			for _, q := range []int{85, 75, 65, 55, 45} {
				encoded, eerr := EncodeRaster(curPixels, curW, curH, 4, "jpeg", q, false, nil)
				if eerr == nil && len(encoded) <= maxBytes {
					return VisionPreviewResult{
						B64:            base64.StdEncoding.EncodeToString(encoded),
						MimeType:       "image/jpeg",
						Bytes:          len(encoded),
						Width:          curW,
						Height:         curH,
						SourceWidth:    srcW,
						SourceHeight:   srcH,
						SourceHasAlpha: false,
					}, nil
				}
			}
		}

		if curW <= 1 || curH <= 1 {
			return VisionPreviewResult{}, errors.New(byteLimitErrMsg)
		}
		scale *= 0.75
	}
}
