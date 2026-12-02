package imaging

import (
	"bytes"
	"encoding/binary"
	"errors"
	"path/filepath"
	"strings"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/media"
)

var imageContentTypeFormats = map[string]string{
	"image/avif":               "avif",
	"image/bmp":                "bmp",
	"image/gif":                "gif",
	"image/heic":               "heif",
	"image/heif":               "heif",
	"image/ico":                "ico",
	"image/icon":               "ico",
	"image/jpeg":               "jpeg",
	"image/pjpeg":              "jpeg",
	"image/png":                "png",
	"image/tiff":               "tiff",
	"image/vnd.microsoft.icon": "ico",
	"image/webp":               "webp",
	"image/x-icon":             "ico",
}

// DetectImageFormat mirrors backend/app/core/media.py detect_image_format.
func DetectImageFormat(data []byte) string {
	headLen := min(512, len(data))
	stripped := bytes.ToLower(bytes.TrimLeft(data[:headLen], " \t\r\n\v\f"))
	if bytes.HasPrefix(stripped, []byte("<svg")) ||
		bytes.HasPrefix(stripped, []byte("<?xml")) ||
		bytes.HasPrefix(stripped, []byte("<!doctype html")) ||
		bytes.HasPrefix(stripped, []byte("<html")) {
		return ""
	}
	if bytes.HasPrefix(data, []byte("\x89PNG\r\n\x1a\n")) {
		return "png"
	}
	if bytes.HasPrefix(data, []byte("\xff\xd8")) {
		return "jpeg"
	}
	if bytes.HasPrefix(data, []byte("GIF87a")) || bytes.HasPrefix(data, []byte("GIF89a")) {
		return "gif"
	}
	if len(data) >= 12 && bytes.HasPrefix(data, []byte("RIFF")) && bytes.Equal(data[8:12], []byte("WEBP")) {
		return "webp"
	}
	if bytes.HasPrefix(data, []byte("BM")) {
		return "bmp"
	}
	if bytes.HasPrefix(data, []byte("II*\x00")) || bytes.HasPrefix(data, []byte("MM\x00*")) {
		return "tiff"
	}
	if len(data) >= 12 && bytes.Equal(data[4:8], []byte("ftyp")) {
		brand := string(data[8:12])
		compatEnd := min(32, len(data))
		compatible := data[8:compatEnd]
		if brand == "avif" || brand == "avis" || bytes.Contains(compatible, []byte("avif")) || bytes.Contains(compatible, []byte("avis")) {
			return "avif"
		}
		switch brand {
		case "heic", "heix", "hevc", "hevx", "mif1", "msf1":
			return "heif"
		}
	}
	if bytes.HasPrefix(data, []byte("\x00\x00\x01\x00")) {
		return "ico"
	}
	return ""
}

// ValidateImageHeaderBytes validates raster magic bytes, optional filename suffix, and optional content type.
func ValidateImageHeaderBytes(data []byte, filename, contentType string) (string, error) {
	detected := DetectImageFormat(data)
	if detected == "" {
		return "", errors.New("Image data must be a supported raster image format")
	}

	if ext := strings.ToLower(filepath.Ext(filename)); ext != "" {
		if media.ImageExtensionFormats[ext] != detected {
			return "", errors.New("Image file extension does not match image data")
		}
	}

	normCT, _, _ := strings.Cut(contentType, ";")
	normCT = strings.ToLower(strings.TrimSpace(normCT))
	if normCT != "" {
		if imageContentTypeFormats[normCT] != detected {
			return "", errors.New("Image content type does not match image data")
		}
	}
	return detected, nil
}

// ValidateRasterImageBytes checks header match and performs full pixel-stream decoding + pixel-limit verification.
func ValidateRasterImageBytes(data []byte, filename, contentType string, maxPixels int64) (string, int, int, error) {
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

// InspectRasterWithFallback decodes via libvips and falls back to strict header/payload validation for BMP/ICO
// when libvips was built without ImageMagick loaders.
func InspectRasterWithFallback(data []byte, format string, maxPixels int64) (int, int, error) {
	w, h, err := InspectRaster(data, maxPixels)
	if err == nil {
		return w, h, nil
	}
	switch format {
	case "bmp":
		return inspectBMP(data, maxPixels)
	case "ico":
		return inspectICO(data, maxPixels)
	default:
		return 0, 0, err
	}
}

func inspectBMP(data []byte, maxPixels int64) (int, int, error) {
	if len(data) < 26 || data[0] != 'B' || data[1] != 'M' {
		return 0, 0, errors.New("invalid BMP")
	}
	pixelOffset := binary.LittleEndian.Uint32(data[10:14])
	dibSize := binary.LittleEndian.Uint32(data[14:18])
	var w, h int
	var bpp uint16
	if dibSize == 12 {
		w = int(binary.LittleEndian.Uint16(data[18:20]))
		h = int(binary.LittleEndian.Uint16(data[20:22]))
		bpp = binary.LittleEndian.Uint16(data[24:26])
	} else if dibSize >= 40 && len(data) >= 30 {
		wi := int32(binary.LittleEndian.Uint32(data[18:22]))
		hi := int32(binary.LittleEndian.Uint32(data[22:26]))
		if hi < 0 {
			hi = -hi
		}
		w, h = int(wi), int(hi)
		bpp = binary.LittleEndian.Uint16(data[28:30])
	} else {
		return 0, 0, errors.New("unsupported BMP header")
	}
	if w <= 0 || h <= 0 || bpp == 0 || (maxPixels > 0 && int64(w)*int64(h) > maxPixels) {
		return 0, 0, errors.New("invalid BMP dimensions")
	}
	if int(pixelOffset) > len(data) {
		return 0, 0, errors.New("truncated BMP")
	}
	return w, h, nil
}

func inspectICO(data []byte, maxPixels int64) (int, int, error) {
	if len(data) < 22 || binary.LittleEndian.Uint16(data[0:2]) != 0 || binary.LittleEndian.Uint16(data[2:4]) != 1 {
		return 0, 0, errors.New("invalid ICO")
	}
	count := int(binary.LittleEndian.Uint16(data[4:6]))
	if count <= 0 || len(data) < 6+count*16 {
		return 0, 0, errors.New("truncated ICO")
	}
	w := int(data[6])
	if w == 0 {
		w = 256
	}
	h := int(data[7])
	if h == 0 {
		h = 256
	}
	sizeInRes := binary.LittleEndian.Uint32(data[14:18])
	offset := binary.LittleEndian.Uint32(data[18:22])
	if uint64(offset)+uint64(sizeInRes) > uint64(len(data)) {
		return 0, 0, errors.New("truncated ICO frame")
	}
	if maxPixels > 0 && int64(w)*int64(h) > maxPixels {
		return 0, 0, errors.New("ICO exceeds pixel limit")
	}
	return w, h, nil
}
