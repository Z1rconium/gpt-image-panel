package imaging

import (
	"errors"
	"fmt"
	"io"
	"os"
)

const maskSniffBytes = 512

// EditMaskInfo mirrors backend/app/services/edit_masks.py:EditMaskInfo.
type EditMaskInfo struct {
	Width            int
	Height           int
	TransparentRatio float64
	OptimizedPNG     []byte
}

// ValidateEditMaskFile validates a PNG mask file against expectedW x expectedH and returns LA optimized PNG bytes.
func ValidateEditMaskFile(path string, expectedW, expectedH int, maxPixels int64) (EditMaskInfo, error) {
	f, err := os.Open(path)
	if err != nil {
		return EditMaskInfo{}, errors.New("Mask data could not be read")
	}
	header := make([]byte, maskSniffBytes)
	n, rerr := io.ReadFull(f, header)
	_ = f.Close()
	if rerr != nil && !errors.Is(rerr, io.EOF) && !errors.Is(rerr, io.ErrUnexpectedEOF) {
		return EditMaskInfo{}, errors.New("Mask data could not be read")
	}
	header = header[:n]
	if _, err := ValidateImageHeaderBytes(header, "mask.png", "image/png"); err != nil {
		return EditMaskInfo{}, err
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		return EditMaskInfo{}, errors.New("Mask data could not be read")
	}
	// Only the alpha band is consumed: decode it directly instead of
	// materializing a full RGBA plane (4x smaller at 2048^2).
	alpha, mw, mh, err := DecodeAlpha(raw, maxPixels)
	if err != nil {
		if errors.Is(err, ErrNoAlpha) {
			return EditMaskInfo{}, errors.New("Mask must be a PNG file with an alpha channel")
		}
		return EditMaskInfo{}, errors.New("Image data must be a fully decodable supported raster image")
	}
	if mw != expectedW || mh != expectedH {
		return EditMaskInfo{}, fmt.Errorf(
			"Mask dimensions must match the primary image: mask is %dx%d, image is %dx%d",
			mw, mh, expectedW, expectedH,
		)
	}

	total := mw * mh
	la := make([]byte, total*2)
	zeros := stripParallel(total, func(start, end int) int {
		localZeros := 0
		for i := start; i < end; i++ {
			a := alpha[i]
			if a == 0 {
				localZeros++
			}
			la[i*2] = 0
			la[i*2+1] = a
		}
		return localZeros
	})
	ratio := 0.0
	if total > 0 {
		ratio = float64(zeros) / float64(total)
	}
	if ratio <= 0 {
		return EditMaskInfo{}, errors.New("Mask has no fully transparent region to edit")
	}
	optimized, err := EncodeRaster(la, mw, mh, 2, "png", 6, false, nil)
	if err != nil {
		return EditMaskInfo{}, err
	}
	return EditMaskInfo{
		Width:            mw,
		Height:           mh,
		TransparentRatio: ratio,
		OptimizedPNG:     optimized,
	}, nil
}

// ValidateEditMaskAgainstPrimaryPath decodes primaryPath to obtain dimensions and validates maskPath.
func ValidateEditMaskAgainstPrimaryPath(maskPath, primaryPath, primaryFilename, primaryCT string, maxPixels int64) (EditMaskInfo, error) {
	raw, err := os.ReadFile(primaryPath)
	if err != nil {
		return EditMaskInfo{}, errors.New("Image data could not be read")
	}
	_, w, h, err := ValidateRasterImageBytes(raw, primaryFilename, primaryCT, maxPixels)
	if err != nil {
		return EditMaskInfo{}, err
	}
	return ValidateEditMaskFile(maskPath, w, h, maxPixels)
}
