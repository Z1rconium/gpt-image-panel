package vips_spike

import (
	"fmt"
	"math"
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

type PasteBackOutcome struct {
	ImageBytes []byte
	Status     string
	Scale      float64
}

func roundHalfEven(x float64) int {
	return int(math.RoundToEven(x))
}

// gaussianBlur1D mirrors Pillow's ImagingGaussianBlur separable kernel (radius = sigma).
func gaussianBlurGray(src []byte, w, h int, radius float64) []byte {
	if radius <= 0 {
		out := make([]byte, len(src))
		copy(out, src)
		return out
	}
	// Pillow's GaussianBlur uses a 1D kernel of half-width ceil(sigma * 3) or max(1, int(ceil(radius*2.5)))
	// with weights exp(-0.5 * (x / sigma)^2), normalized to sum = 1, edge pixels clamped.
	kRadius := int(math.Ceil(radius * 3.0))
	if kRadius < 1 {
		kRadius = 1
	}
	kernel := make([]float64, 2*kRadius+1)
	var sum float64
	inv2s2 := 1.0 / (2.0 * radius * radius)
	for i := -kRadius; i <= kRadius; i++ {
		w := math.Exp(-float64(i*i) * inv2s2)
		kernel[i+kRadius] = w
		sum += w
	}
	for i := range kernel {
		kernel[i] /= sum
	}

	tmp := make([]float64, w*h)
	// Horizontal pass
	for y := 0; y < h; y++ {
		row := y * w
		for x := 0; x < w; x++ {
			var acc float64
			for k := -kRadius; k <= kRadius; k++ {
				sx := x + k
				if sx < 0 {
					sx = 0
				} else if sx >= w {
					sx = w - 1
				}
				acc += float64(src[row+sx]) * kernel[k+kRadius]
			}
			tmp[row+x] = acc
		}
	}

	// Vertical pass
	dst := make([]byte, w*h)
	for y := 0; y < h; y++ {
		row := y * w
		for x := 0; x < w; x++ {
			var acc float64
			for k := -kRadius; k <= kRadius; k++ {
				sy := y + k
				if sy < 0 {
					sy = 0
				} else if sy >= h {
					sy = h - 1
				}
				acc += tmp[sy*w+x] * kernel[k+kRadius]
			}
			v := int(math.Round(acc))
			if v < 0 {
				v = 0
			} else if v > 255 {
				v = 255
			}
			dst[row+x] = byte(v)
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
	// Separable 1D max filter matches square (2*radius+1) MaxFilter.
	tmp := make([]byte, w*h)
	for y := 0; y < h; y++ {
		row := y * w
		for x := 0; x < w; x++ {
			var m byte
			x0 := x - radius
			if x0 < 0 {
				x0 = 0
			}
			x1 := x + radius
			if x1 >= w {
				x1 = w - 1
			}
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
		y0 := y - radius
		if y0 < 0 {
			y0 = 0
		}
		y1 := y + radius
		if y1 >= h {
			y1 = h - 1
		}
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
		fy := (float64(y)+0.5)*float64(sh)/float64(dh) - 0.5
		if fy < 0 {
			fy = 0
		}
		y0 := int(math.Floor(fy))
		y1 := y0 + 1
		if y1 >= sh {
			y1 = sh - 1
		}
		wy := fy - float64(y0)
		for x := 0; x < dw; x++ {
			fx := (float64(x)+0.5)*float64(sw)/float64(dw) - 0.5
			if fx < 0 {
				fx = 0
			}
			x0 := int(math.Floor(fx))
			x1 := x0 + 1
			if x1 >= sw {
				x1 = sw - 1
			}
			wx := fx - float64(x0)

			i00 := (y0*sw + x0) * 4
			i10 := (y0*sw + x1) * 4
			i01 := (y1*sw + x0) * 4
			i11 := (y1*sw + x1) * 4
			outIdx := (y*dw + x) * 3
			for c := 0; c < 3; c++ {
				v0 := float64(rgba[i00+c])*(1-wx) + float64(rgba[i10+c])*wx
				v1 := float64(rgba[i01+c])*(1-wx) + float64(rgba[i11+c])*wx
				v := v0*(1-wy) + v1*wy
				dst[outIdx+c] = byte(math.Round(v))
			}
		}
	}
	return dst
}

func PasteBackImage(resultBytes, primaryBytes, maskBytes []byte) (PasteBackOutcome, error) {
	primary, err := DecodeRGBA(primaryBytes, 0, 0)
	if err != nil {
		return PasteBackOutcome{ImageBytes: resultBytes, Status: "skipped:decode"}, nil
	}
	maskImg, err := DecodeRGBA(maskBytes, 0, 0)
	if err != nil || maskImg.W != primary.W || maskImg.H != primary.H {
		return PasteBackOutcome{ImageBytes: resultBytes, Status: "skipped:decode"}, nil
	}
	resultRaw, err := DecodeRGBA(resultBytes, 0, 0)
	if err != nil {
		return PasteBackOutcome{ImageBytes: resultBytes, Status: "skipped:decode"}, nil
	}

	sourceRatio := float64(primary.W) / float64(primary.H)
	resultRatio := float64(resultRaw.W) / float64(resultRaw.H)
	if math.Abs(resultRatio/sourceRatio-1.0) > 0.01 {
		return PasteBackOutcome{ImageBytes: resultBytes, Status: "skipped:aspect_mismatch"}, nil
	}

	scale := float64(primary.W) / float64(resultRaw.W)
	result := resultRaw
	if resultRaw.W != primary.W || resultRaw.H != primary.H {
		result, err = DecodeRGBA(resultBytes, primary.W, primary.H)
		if err != nil {
			return PasteBackOutcome{ImageBytes: resultBytes, Status: "skipped:decode"}, nil
		}
	}

	w, h := primary.W, primary.H
	edited := make([]byte, w*h)
	for i := 0; i < w*h; i++ {
		if maskImg.RGBA[i*4+3] == 0 {
			edited[i] = 255
		}
	}

	minSide := w
	if h < minSide {
		minSide = h
	}
	band := roundHalfEven(featherBandFraction * float64(minSide))
	if band < featherBandMinPx {
		band = featherBandMinPx
	}

	blurred := gaussianBlurGray(edited, w, h, float64(band)/2.0)
	compositeMask := make([]byte, w*h)
	for i := 0; i < w*h; i++ {
		v := int(blurred[i]) * featherGain
		if v > 255 {
			v = 255
		}
		if edited[i] > byte(v) {
			compositeMask[i] = edited[i]
		} else {
			compositeMask[i] = byte(v)
		}
	}

	// Drift guard
	maxSide := w
	if h > maxSide {
		maxSide = h
	}
	sampleScale := math.Min(1.0, float64(driftSampleMaxPx)/float64(maxSide))
	smallW := max(1, roundHalfEven(float64(w)*sampleScale))
	smallH := max(1, roundHalfEven(float64(h)*sampleScale))
	smallEdited := resizeNearestGray(edited, w, h, smallW, smallH)
	radius := max(1, roundHalfEven(float64(driftExcludeBands*band*smallW)/float64(w)))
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
		maxMean := 0.0
		for c := 0; c < 3; c++ {
			mean := sumDiff[c] / float64(keptCount)
			if mean > maxMean {
				maxMean = mean
			}
		}
		if maxMean > driftThreshold {
			return PasteBackOutcome{ImageBytes: resultBytes, Status: "skipped:keep_region_changed"}, nil
		}
	}

	hasAlpha := primary.HasAlpha || result.HasAlpha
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
			// Pillow composite rounding: (r*m + p*(255-m) + 127) / 255
			outPixels[i*bands+c] = byte((r*m + p*inv + 127) / 255)
		}
	}

	outPNG, err := EncodePNG(outPixels, w, h, bands)
	if err != nil {
		return PasteBackOutcome{}, fmt.Errorf("encode composed png: %w", err)
	}
	return PasteBackOutcome{
		ImageBytes: outPNG,
		Status:     "applied",
		Scale:      math.Round(scale*1000.0) / 1000.0,
	}, nil
}
