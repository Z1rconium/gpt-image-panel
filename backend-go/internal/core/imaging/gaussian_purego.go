package imaging

import (
	"bytes"
	"math"
)

// Temporary coexistence file (plan go-gaussian-purego-2026-12-17 §4): the
// production entry in gaussian.go still calls the C kernel; the pure-Go
// candidate below is exercised through the private wrappers
// gaussianBlurGrayPureGo / gaussianBlurGrayIntoPureGo until the performance
// gate in §5 passes, at which point this file's core moves into gaussian.go
// and the C entry plus these wrappers are removed.

// gaussianKernel builds the normalized float32 Gaussian kernel exactly like
// the production wrapper: math.Exp is evaluated in float64 and accumulated
// into a float64 sum, each weight is stored as float32 first, then normalized
// via float32(float64(kernel[i])/sum). The reference implementation in tests
// computes its own copy independently.
func gaussianKernel(radius float64) []float32 {
	kRadius := max(1, int(math.Ceil(radius*3)))
	kernel := make([]float32, 2*kRadius+1)
	var sum float64
	inv2s2 := 1 / (2 * radius * radius)
	for i := -kRadius; i <= kRadius; i++ {
		weight := math.Exp(-float64(i*i) * inv2s2)
		kernel[i+kRadius] = float32(weight)
		sum += weight
	}
	for i := range kernel {
		kernel[i] = float32(float64(kernel[i]) / sum)
	}
	return kernel
}

// blurGrayRing is the pure-Go candidate core. ringRows = len(kernel) = 2r+1
// with r = ringRows/2; ring must hold ringRows*w floats and row w floats.
// Accumulation order, edge clamping and rounding match the C kernel so the
// output is byte-identical; the explicit float32 conversions around every
// product force per-operation rounding and block FMA fusion (Go spec:
// "Floating-point operators"), which the C build may or may not perform.
func blurGrayRing(src, dst []byte, w, h int, kernel, ring, row []float32) {
	ringRows := len(kernel)
	r := ringRows / 2
	runStart := 0
	previousGroup := -1
	for y := 0; y < h+r; y++ {
		if y < h {
			input := src[y*w : (y+1)*w]
			slot := (y % ringRows) * w
			out := ring[slot : slot+w]
			if y > 0 && bytes.Equal(input, src[(y-1)*w:y*w]) {
				// Duplicate input row: copy the previous slot so this row's
				// own slot stays valid for the vertical pass. runStart is
				// unchanged: the contiguous run continues.
				prev := ((y - 1) % ringRows) * w
				copy(out, ring[prev:prev+w])
			} else {
				runStart = y
				clear(out)
				for k := -r; k <= r; k++ {
					weight := kernel[k+r]
					first := min(w, max(0, -k))
					end := max(0, min(w, w-k))
					for x := 0; x < first; x++ {
						out[x] += float32(float32(input[0]) * weight)
					}
					for x := first; x < end; x++ {
						out[x] += float32(float32(input[x+k]) * weight)
					}
					for x := end; x < w; x++ {
						out[x] += float32(float32(input[w-1]) * weight)
					}
				}
			}
		}
		vy := y - r
		if vy < 0 {
			continue
		}
		// The window's right end min(vy+r, h-1) == min(y, h-1) is the most
		// recently processed input row, which belongs to the run that started
		// at runStart; the left end lo = max(0, vy-r) belongs to the same run
		// iff runStart <= lo. Only row numbers are compared, so a run whose
		// first slot was already overwritten still groups correctly.
		group := -1
		if runStart <= max(0, vy-r) {
			group = runStart
		}
		if group >= 0 && group == previousGroup {
			copy(dst[vy*w:(vy+1)*w], dst[(vy-1)*w:vy*w])
			continue
		}
		previousGroup = group // mixed windows must reset the shortcut to -1
		clear(row)
		for k := -r; k <= r; k++ {
			sy := min(h-1, max(0, vy+k))
			slot := (sy % ringRows) * w
			inRow := ring[slot : slot+w]
			weight := kernel[k+r]
			for x := 0; x < w; x++ {
				row[x] += float32(inRow[x] * weight)
			}
		}
		outRow := dst[vy*w : (vy+1)*w]
		for x := 0; x < w; x++ {
			v := row[x] + float32(0.5)
			if v >= 255 {
				outRow[x] = 255
			} else {
				outRow[x] = byte(v)
			}
		}
	}
}

// gaussianBlurGrayIntoPureGo mirrors gaussianBlurGrayInto's wrapper contract
// (bypass, kernel build, scratch borrow/return, ring/row split) but calls the
// pure-Go core. The ring+row request length is identical to the C path.
func gaussianBlurGrayIntoPureGo(src, dst []byte, w, h int, radius float64) {
	if radius <= 0 || len(src) == 0 {
		copy(dst, src)
		return
	}
	kernel := gaussianKernel(radius)
	ringRows := len(kernel)
	scratch, shouldPool := acquireGaussianScratch(ringRows*w + w)
	if shouldPool {
		defer func(buf []float32) {
			gaussianScratchPool.Put(&buf)
		}(scratch)
	}
	ring := scratch[:ringRows*w]
	row := scratch[ringRows*w:]
	blurGrayRing(src, dst, w, h, kernel, ring, row)
}

func gaussianBlurGrayPureGo(src []byte, w, h int, radius float64) []byte {
	dst := make([]byte, len(src))
	gaussianBlurGrayIntoPureGo(src, dst, w, h, radius)
	return dst
}
