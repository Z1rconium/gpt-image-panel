package imaging

import (
	"errors"
	"path/filepath"
	"strings"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/svgvalidation"
)

// ValidateGeneratedImageHeaderBytes validates raster or safe static SVG header + extension/MIME.
func ValidateGeneratedImageHeaderBytes(data []byte, filename, contentType string, maxSVGFileBytes int, maxPixels int64) (string, error) {
	if DetectImageFormat(data) != "" {
		return ValidateImageHeaderBytes(data, filename, contentType)
	}
	if _, _, err := svgvalidation.ValidateSVGBytes(data, maxSVGFileBytes, maxPixels); err != nil {
		return "", err
	}
	if filename != "" && !strings.HasSuffix(strings.ToLower(filename), ".svg") {
		return "", errors.New("Image extension mismatch")
	}
	ct, _, _ := strings.Cut(contentType, ";")
	ct = strings.ToLower(strings.TrimSpace(ct))
	if ct != "" && ct != "image/svg+xml" {
		return "", errors.New("Image content type mismatch")
	}
	return "svg", nil
}

// ValidateGeneratedImageBytes performs complete raster or SVG validation matching backend/app/core/generated_media.py.
func ValidateGeneratedImageBytes(data []byte, filename, contentType string, maxSVGFileBytes int, maxPixels int64) (string, int, int, error) {
	if DetectImageFormat(data) != "" {
		detected, err := ValidateImageHeaderBytes(data, filename, contentType)
		if err != nil {
			return "", 0, 0, err
		}
		w, h, err := InspectRasterWithFallback(data, detected, maxPixels)
		if err != nil {
			return "", 0, 0, errors.New("Image data must be a fully decodable supported raster image")
		}
		return detected, w, h, nil
	}
	// SVG path: parse once and organize the extension/MIME checks around the
	// result instead of validating the header (one parse) and re-parsing for
	// dimensions (a second identical parse).
	w, h, err := svgvalidation.ValidateSVGBytes(data, maxSVGFileBytes, maxPixels)
	if err != nil {
		return "", 0, 0, err
	}
	if filename != "" && !strings.HasSuffix(strings.ToLower(filename), ".svg") {
		return "", 0, 0, errors.New("Image extension mismatch")
	}
	ct, _, _ := strings.Cut(contentType, ";")
	ct = strings.ToLower(strings.TrimSpace(ct))
	if ct != "" && ct != "image/svg+xml" {
		return "", 0, 0, errors.New("Image content type mismatch")
	}
	return "svg", w, h, nil
}

// ImageDimensionMetadata computes image_width, image_height, output_format from validated image bytes.
func ImageDimensionMetadata(data []byte, filename string, maxSVGFileBytes int, maxPixels int64) (outputFormat string, width, height int, err error) {
	ext := strings.ToLower(filepath.Ext(filename))
	if ext == ".svg" || DetectImageFormat(data) == "" {
		return ValidateGeneratedImageBytes(data, filename, "", maxSVGFileBytes, maxPixels)
	}
	return ValidateRasterImageBytes(data, filename, "", maxPixels)
}
