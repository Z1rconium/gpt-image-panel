package imaging

import (
	"errors"
	"os"
)

const MaxMarkupPixels = 16777216

// ValidateEditMarkup validates a transparent PNG markup file matching expectedW x expectedH.
func ValidateEditMarkup(path string, expectedW, expectedH int) error {
	if expectedW <= 0 || expectedH <= 0 || int64(expectedW)*int64(expectedH) > MaxMarkupPixels {
		return errors.New("Markup primary must contain at most 16777216 pixels")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if DetectImageFormat(raw) != "png" {
		return errors.New("Markup must be PNG")
	}
	decoded, err := DecodeRGBA(raw, MaxMarkupPixels)
	if err != nil {
		return err
	}
	if decoded.W != expectedW || decoded.H != expectedH {
		return errors.New("Markup dimensions must match the oriented primary image")
	}
	if !decoded.HasAlpha {
		return errors.New("Markup must contain transparent pixels")
	}
	hasTransparent := false
	for i := 3; i < len(decoded.RGBA); i += 4 {
		if decoded.RGBA[i] < 255 {
			hasTransparent = true
			break
		}
	}
	if !hasTransparent {
		return errors.New("Markup must contain transparent pixels")
	}
	return nil
}
