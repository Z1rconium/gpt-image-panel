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

// IsAnimatedPNG returns true if PNG bytes contain an acTL chunk before the first IDAT chunk.
func IsAnimatedPNG(data []byte) bool {
	if !bytes.HasPrefix(data, []byte("\x89PNG\r\n\x1a\n")) {
		return false
	}
	pos := 8
	for pos+12 <= len(data) {
		chunkLen := int(binary.BigEndian.Uint32(data[pos : pos+4]))
		chunkType := string(data[pos+4 : pos+8])
		if chunkType == "acTL" {
			return true
		}
		if chunkType == "IDAT" || chunkType == "IEND" {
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
	w, h, nPages, hasAlpha, err := ProbeHeader(raw, maxPixels)
	if err != nil {
		return VisionProbeResult{}, ErrInvalidVisionImage
	}
	isAnimated := nPages > 1 || (detected == "png" && IsAnimatedPNG(raw))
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
		HasAlpha:     hasAlpha,
		IsAnimated:   isAnimated,
	}, nil
}

// EncodeVisionPreview decodes, EXIF-autorotates, downscales, and encodes a bounded PNG/JPEG preview.
func EncodeVisionPreview(
	raw []byte,
	filename, contentType string,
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

	probe, err := ProbeVisionImage(raw, filename, contentType, maxSide, maxPixels)
	if err != nil {
		return VisionPreviewResult{}, err
	}
	if probe.IsAnimated {
		return VisionPreviewResult{}, ErrAnimatedImageRejected
	}

	decoded, err := AutorotateDecodeRGBA(raw, maxPixels)
	if err != nil {
		return VisionPreviewResult{}, ErrInvalidVisionImage
	}
	srcW, srcH := decoded.W, decoded.H
	hasAlpha := decoded.HasAlpha

	fitW, fitH := srcW, srcH
	pixels := decoded.RGBA
	if srcW > maxSide || srcH > maxSide {
		ratio := min(float64(maxSide)/float64(srcW), float64(maxSide)/float64(srcH))
		fitW = max(1, int(math.Round(float64(srcW)*ratio)))
		fitH = max(1, int(math.Round(float64(srcH)*ratio)))
		resized, rerr := DecodeRGBAScaled(raw, maxPixels, fitW, fitH, true)
		if rerr != nil {
			resizedPixels, rerr2 := ResizeRGBA(pixels, srcW, srcH, fitW, fitH)
			if rerr2 != nil {
				return VisionPreviewResult{}, ErrInvalidVisionImage
			}
			pixels = resizedPixels
		} else {
			pixels = resized.RGBA
			fitW, fitH = resized.W, resized.H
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
