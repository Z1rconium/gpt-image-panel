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
	// Zero-pixel-decode header probe: W/H/Orientation plus the pixel-cap check.
	header, err := ProbeHeader(raw, maxPixels)
	if err != nil {
		return "", 0, 0, 0, err
	}
	w, h, orient := header.W, header.H, header.Orientation
	needsRewrite := orient > 1 && OrientationRewriteFormats[detectedFmt]
	if needsRewrite {
		upW, upH := orientationUprightSize(w, h, orient)
		if maskSize != nil && (*maskSize == [2]int{w, h}) && (upW != w || upH != h) {
			needsRewrite = false
		}
	}
	if !needsRewrite {
		// Streaming full-decode integrity check without materializing pixels.
		if _, _, err := InspectRaster(raw, maxPixels); err != nil {
			return "", 0, 0, 0, err
		}
		return detectedFmt, w, h, int64(len(raw)), nil
	}

	upright, err := AutorotateDecodeRGBA(raw, maxPixels)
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
	if err := os.WriteFile(path, reencoded, 0o644); err != nil {
		return "", 0, 0, 0, err
	}
	return detectedFmt, upright.W, upright.H, int64(len(reencoded)), nil
}
