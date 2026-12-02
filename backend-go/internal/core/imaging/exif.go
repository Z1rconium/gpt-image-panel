package imaging

import "os"

var OrientationRewriteFormats = map[string]bool{
	"jpeg": true,
	"png":  true,
	"tiff": true,
	"webp": true,
}

func orientationUprightSize(w, h, orient int) (int, int) {
	if orient >= 5 && orient <= 8 {
		return h, w
	}
	return w, h
}

// ValidateAndNormalizeImageFile validates raster bytes and re-encodes upright when EXIF orientation != 1
// (unless maskSize matches the untouched raw dimensions).
func ValidateAndNormalizeImageFile(
	path string,
	filename, contentType string,
	maxPixels int64,
	maskSize *[2]int,
) (format string, width, height int, byteSize int64, err error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", 0, 0, 0, err
	}
	detectedFmt, err := ValidateImageHeaderBytes(raw, filename, contentType)
	if err != nil {
		return "", 0, 0, 0, err
	}
	decoded, err := DecodeRGBA(raw, maxPixels)
	if err != nil {
		return "", 0, 0, 0, err
	}
	w, h, orient := decoded.W, decoded.H, decoded.Orientation
	if orient <= 1 || !OrientationRewriteFormats[detectedFmt] {
		return detectedFmt, w, h, int64(len(raw)), nil
	}
	upW, upH := orientationUprightSize(w, h, orient)
	if maskSize != nil && (*maskSize == [2]int{w, h}) && (upW != w || upH != h) {
		return detectedFmt, w, h, int64(len(raw)), nil
	}

	upright, err := AutorotateDecodeRGBA(raw, maxPixels)
	if err != nil {
		return "", 0, 0, 0, err
	}
	bands := 4
	if !upright.HasAlpha {
		rgb := make([]byte, upright.W*upright.H*3)
		for i := 0; i < upright.W*upright.H; i++ {
			rgb[i*3] = upright.RGBA[i*4]
			rgb[i*3+1] = upright.RGBA[i*4+1]
			rgb[i*3+2] = upright.RGBA[i*4+2]
		}
		upright.RGBA = rgb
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
	reencoded, err := EncodeRaster(upright.RGBA, upright.W, upright.H, bands, detectedFmt, quality, lossless, decoded.ICCProfile)
	if err != nil {
		return "", 0, 0, 0, err
	}
	if err := os.WriteFile(path, reencoded, 0o644); err != nil {
		return "", 0, 0, 0, err
	}
	return detectedFmt, upright.W, upright.H, int64(len(reencoded)), nil
}
