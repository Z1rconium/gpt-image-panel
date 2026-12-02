package imaging

import (
	"fmt"
	"math"
	"os"
)

const (
	featherBandFraction  = 0.008
	featherBandMinPx     = 4
	featherGain          = 2
	driftSampleMaxPx     = 512
	driftExcludeBands    = 2
	driftMinKeptFraction = 0.02
	driftThreshold       = 12.0
)

// PasteBackOptions mirrors backend/app/integrations/upstream/edit_paste_back.py kwargs.
type PasteBackOptions struct {
	OutputFormat      string
	OutputCompression *int
	Background        string
}

func pasteBackSkipped(resultBytes []byte, reason string) ([]byte, string, map[string]any, error) {
	status := "skipped:" + reason
	return resultBytes, status, map[string]any{"paste_back": status}, nil
}

// PasteBackFile composites resultBytes onto primaryPath using maskPath, returning updated bytes and metadata.
func PasteBackFile(resultBytes []byte, primaryPath, maskPath string, opts PasteBackOptions, maxFileBytes, maxPixels int64) ([]byte, string, map[string]any, error) {
	primaryBytes, err := os.ReadFile(primaryPath)
	if err != nil {
		return pasteBackSkipped(resultBytes, "decode")
	}
	maskBytes, err := os.ReadFile(maskPath)
	if err != nil {
		return pasteBackSkipped(resultBytes, "decode")
	}
	return PasteBackBytes(resultBytes, primaryBytes, maskBytes, opts, maxFileBytes, maxPixels)
}

// PasteBackBytes composites resultBytes onto primaryBytes using maskBytes with Pillow-parity feathering and drift guard.
func PasteBackBytes(resultBytes, primaryBytes, maskBytes []byte, opts PasteBackOptions, maxFileBytes, maxPixels int64) ([]byte, string, map[string]any, error) {
	primary, err := DecodeRGBA(primaryBytes, maxPixels)
	if err != nil {
		return pasteBackSkipped(resultBytes, "decode")
	}
	maskImg, err := DecodeRGBA(maskBytes, maxPixels)
	if err != nil || maskImg.W != primary.W || maskImg.H != primary.H {
		return pasteBackSkipped(resultBytes, "decode")
	}
	resultRaw, err := DecodeRGBA(resultBytes, maxPixels)
	if err != nil {
		return pasteBackSkipped(resultBytes, "decode")
	}

	origFmt := DetectImageFormat(resultBytes)
	if origFmt == "" {
		origFmt = opts.OutputFormat
	}
	if origFmt == "" {
		origFmt = "png"
	}

	sourceRatio := float64(primary.W) / float64(primary.H)
	resultRatio := float64(resultRaw.W) / float64(resultRaw.H)
	if math.Abs(resultRatio/sourceRatio-1.0) > 0.01 {
		return pasteBackSkipped(resultBytes, "aspect_mismatch")
	}

	scale := float64(primary.W) / float64(resultRaw.W)
	result := resultRaw
	if resultRaw.W != primary.W || resultRaw.H != primary.H {
		result, err = DecodeRGBAScaled(resultBytes, maxPixels, primary.W, primary.H, false)
		if err != nil {
			return pasteBackSkipped(resultBytes, "decode")
		}
	}

	w, h := primary.W, primary.H
	edited := make([]byte, w*h)
	for i := 0; i < w*h; i++ {
		if maskImg.RGBA[i*4+3] == 0 {
			edited[i] = 255
		}
	}

	minSide := min(w, h)
	band := int(math.RoundToEven(featherBandFraction * float64(minSide)))
	if band < featherBandMinPx {
		band = featherBandMinPx
	}

	blurred := gaussianBlurGray(edited, w, h, float64(band)/2.0)
	compositeMask := make([]byte, w*h)
	for i := 0; i < w*h; i++ {
		v := min(255, int(blurred[i])*featherGain)
		if edited[i] > byte(v) {
			compositeMask[i] = edited[i]
		} else {
			compositeMask[i] = byte(v)
		}
	}

	// Drift guard on preserved pixels outside edited seam.
	maxSide := max(w, h)
	sampleScale := math.Min(1.0, float64(driftSampleMaxPx)/float64(maxSide))
	smallW := max(1, int(math.RoundToEven(float64(w)*sampleScale)))
	smallH := max(1, int(math.RoundToEven(float64(h)*sampleScale)))
	smallEdited := resizeNearestGray(edited, w, h, smallW, smallH)
	radius := max(1, int(math.RoundToEven(float64(driftExcludeBands*band*smallW)/float64(w))))
	excluded := maxFilterGray(smallEdited, smallW, smallH, radius)

	var keptCount int
	for _, ev := range excluded {
		if ev == 0 {
			keptCount++
		}
	}
	keptFraction := float64(keptCount) / float64(smallW*smallH)
	if keptFraction >= driftMinKeptFraction && keptCount > 0 {
		smallPrimary := resizeBilinearRGBFromRGBA(primary.RGBA, w, h, smallW, smallH)
		smallResult := resizeBilinearRGBFromRGBA(result.RGBA, w, h, smallW, smallH)
		var sumDiff [3]float64
		for i := 0; i < smallW*smallH; i++ {
			if excluded[i] != 0 {
				continue
			}
			for c := 0; c < 3; c++ {
				d := int(smallPrimary[i*3+c]) - int(smallResult[i*3+c])
				if d < 0 {
					d = -d
				}
				sumDiff[c] += float64(d)
			}
		}
		var maxMean float64
		for c := 0; c < 3; c++ {
			if mean := sumDiff[c] / float64(keptCount); mean > maxMean {
				maxMean = mean
			}
		}
		if maxMean > driftThreshold {
			return pasteBackSkipped(resultBytes, "keep_region_changed")
		}
	}

	hasAlpha := primary.HasAlpha || result.HasAlpha || opts.Background == "transparent"
	bands := 3
	if hasAlpha {
		bands = 4
	}
	outPixels := make([]byte, w*h*bands)
	for i := 0; i < w*h; i++ {
		m := uint32(compositeMask[i])
		inv := 255 - m
		for c := 0; c < bands; c++ {
			r := uint32(result.RGBA[i*4+c])
			p := uint32(primary.RGBA[i*4+c])
			outPixels[i*bands+c] = byte((r*m + p*inv + 127) / 255)
		}
	}

	imgFmt := origFmt
	if imgFmt != "png" && imgFmt != "jpeg" && imgFmt != "webp" {
		imgFmt = "png"
	}
	if imgFmt == "jpeg" && hasAlpha {
		imgFmt = "png"
	}
	quality := 5
	if imgFmt != "png" {
		quality = 95
		if opts.OutputCompression != nil && *opts.OutputCompression > 0 && *opts.OutputCompression < 95 {
			quality = *opts.OutputCompression
		}
	}
	encoded, err := EncodeRaster(outPixels, w, h, bands, imgFmt, quality, false, primary.ICCProfile)
	if err != nil {
		return nil, "", nil, fmt.Errorf("encode composed %s: %w", imgFmt, err)
	}
	if maxFileBytes > 0 && int64(len(encoded)) > maxFileBytes {
		return pasteBackSkipped(resultBytes, "too_large")
	}
	scaleRounded := math.Round(scale*1000.0) / 1000.0
	return encoded, "applied", map[string]any{
		"paste_back":       "applied",
		"paste_back_scale": scaleRounded,
	}, nil
}

func gaussianBlurGray(src []byte, w, h int, radius float64) []byte {
	if radius <= 0 {
		out := make([]byte, len(src))
		copy(out, src)
		return out
	}
	kRadius := max(1, int(math.Ceil(radius*3.0)))
	kernel := make([]float64, 2*kRadius+1)
	var sum float64
	inv2s2 := 1.0 / (2.0 * radius * radius)
	for i := -kRadius; i <= kRadius; i++ {
		wt := math.Exp(-float64(i*i) * inv2s2)
		kernel[i+kRadius] = wt
		sum += wt
	}
	for i := range kernel {
		kernel[i] /= sum
	}
	tmp := make([]float64, w*h)
	for y := 0; y < h; y++ {
		row := y * w
		for x := 0; x < w; x++ {
			var acc float64
			for k := -kRadius; k <= kRadius; k++ {
				sx := min(w-1, max(0, x+k))
				acc += float64(src[row+sx]) * kernel[k+kRadius]
			}
			tmp[row+x] = acc
		}
	}
	dst := make([]byte, w*h)
	for y := 0; y < h; y++ {
		row := y * w
		for x := 0; x < w; x++ {
			var acc float64
			for k := -kRadius; k <= kRadius; k++ {
				sy := min(h-1, max(0, y+k))
				acc += tmp[sy*w+x] * kernel[k+kRadius]
			}
			v := int(math.Round(acc))
			dst[row+x] = byte(min(255, max(0, v)))
		}
	}
	return dst
}

func resizeNearestGray(src []byte, sw, sh, dw, dh int) []byte {
	dst := make([]byte, dw*dh)
	for y := 0; y < dh; y++ {
		sy := (y * sh) / dh
		for x := 0; x < dw; x++ {
			sx := (x * sw) / dw
			dst[y*dw+x] = src[sy*sw+sx]
		}
	}
	return dst
}

func maxFilterGray(src []byte, w, h, radius int) []byte {
	tmp := make([]byte, w*h)
	for y := 0; y < h; y++ {
		row := y * w
		for x := 0; x < w; x++ {
			var m byte
			x0, x1 := max(0, x-radius), min(w-1, x+radius)
			for sx := x0; sx <= x1; sx++ {
				if v := src[row+sx]; v > m {
					m = v
				}
			}
			tmp[row+x] = m
		}
	}
	dst := make([]byte, w*h)
	for y := 0; y < h; y++ {
		y0, y1 := max(0, y-radius), min(h-1, y+radius)
		row := y * w
		for x := 0; x < w; x++ {
			var m byte
			for sy := y0; sy <= y1; sy++ {
				if v := tmp[sy*w+x]; v > m {
					m = v
				}
			}
			dst[row+x] = m
		}
	}
	return dst
}

func resizeBilinearRGBFromRGBA(rgba []byte, sw, sh, dw, dh int) []byte {
	dst := make([]byte, dw*dh*3)
	for y := 0; y < dh; y++ {
		fy := math.Max(0, (float64(y)+0.5)*float64(sh)/float64(dh)-0.5)
		y0 := int(math.Floor(fy))
		y1 := min(sh-1, y0+1)
		wy := fy - float64(y0)
		for x := 0; x < dw; x++ {
			fx := math.Max(0, (float64(x)+0.5)*float64(sw)/float64(dw)-0.5)
			x0 := int(math.Floor(fx))
			x1 := min(sw-1, x0+1)
			wx := fx - float64(x0)
			i00, i10, i01, i11 := (y0*sw+x0)*4, (y0*sw+x1)*4, (y1*sw+x0)*4, (y1*sw+x1)*4
			outIdx := (y*dw + x) * 3
			for c := 0; c < 3; c++ {
				v0 := float64(rgba[i00+c])*(1-wx) + float64(rgba[i10+c])*wx
				v1 := float64(rgba[i01+c])*(1-wx) + float64(rgba[i11+c])*wx
				dst[outIdx+c] = byte(math.Round(v0*(1-wy) + v1*wy))
			}
		}
	}
	return dst
}
