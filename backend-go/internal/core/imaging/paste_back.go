package imaging

import (
	"fmt"
	"math"
	"os"
	"runtime"
	"sync"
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
	// P2-1: the aspect guard used to run only after the primary RGBA plane,
	// the mask alpha plane and the result plane were all decoded. Header
	// probes skip every full decode when the result clearly cannot be
	// composited, and skip the primary/mask decodes when the mask size
	// cannot match the primary. Probe failures fall back to the original
	// decode path so skip reasons for decodable inputs stay identical.
	primaryHeader, primaryProbeErr := ProbeHeader(primaryBytes, maxPixels)
	resultHeader, resultProbeErr := ProbeHeader(resultBytes, maxPixels)
	if primaryProbeErr == nil && resultProbeErr == nil && primaryHeader.W > 0 && primaryHeader.H > 0 && resultHeader.W > 0 && resultHeader.H > 0 {
		sourceRatio := float64(primaryHeader.W) / float64(primaryHeader.H)
		resultRatio := float64(resultHeader.W) / float64(resultHeader.H)
		if math.Abs(resultRatio/sourceRatio-1.0) > 0.01 {
			return pasteBackSkipped(resultBytes, "aspect_mismatch")
		}
		if maskHeader, maskProbeErr := ProbeHeader(maskBytes, maxPixels); maskProbeErr == nil &&
			(maskHeader.W != primaryHeader.W || maskHeader.H != primaryHeader.H) {
			return pasteBackSkipped(resultBytes, "decode")
		}
	}

	primary, err := DecodeRGBA(primaryBytes, maxPixels)
	if err != nil {
		return pasteBackSkipped(resultBytes, "decode")
	}
	// Only the mask's alpha band is consumed: decode it directly instead of
	// materializing a full RGBA plane (4x smaller at 2048^2).
	maskAlpha, mw, mh, err := DecodeAlpha(maskBytes, maxPixels)
	if err != nil || mw != primary.W || mh != primary.H {
		return pasteBackSkipped(resultBytes, "decode")
	}
	// Read the result dimensions from the header: the aspect guard only needs the size,
	// and decoding a 2048² result costs ~16MB of pixels plus tens of ms.
	var result DecodedImage
	resultW, resultH := 0, 0
	if header, herr := ProbeHeader(resultBytes, maxPixels); herr == nil {
		resultW, resultH = header.W, header.H
	} else {
		full, derr := DecodeRGBA(resultBytes, maxPixels)
		if derr != nil {
			return pasteBackSkipped(resultBytes, "decode")
		}
		result, resultW, resultH = full, full.W, full.H
	}

	origFmt := DetectImageFormat(resultBytes)
	if origFmt == "" {
		origFmt = opts.OutputFormat
	}
	if origFmt == "" {
		origFmt = "png"
	}

	sourceRatio := float64(primary.W) / float64(primary.H)
	resultRatio := float64(resultW) / float64(resultH)
	if math.Abs(resultRatio/sourceRatio-1.0) > 0.01 {
		return pasteBackSkipped(resultBytes, "aspect_mismatch")
	}

	scale := float64(primary.W) / float64(resultW)
	if result.RGBA == nil || result.W != primary.W || result.H != primary.H {
		scaled, serr := DecodeRGBAScaled(resultBytes, maxPixels, primary.W, primary.H, false)
		if serr != nil || scaled.W != primary.W || scaled.H != primary.H {
			return pasteBackSkipped(resultBytes, "decode")
		}
		result = scaled
	}

	w, h := primary.W, primary.H
	edited, editedPooled := acquirePooledBytes(w * h)
	_ = stripParallel(w*h, func(start, end int) int {
		for i := start; i < end; i++ {
			if maskAlpha[i] == 0 {
				edited[i] = 255
			}
		}
		return 0
	})

	minSide := min(w, h)
	band := int(math.RoundToEven(featherBandFraction * float64(minSide)))
	if band < featherBandMinPx {
		band = featherBandMinPx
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
			releasePooledBytes(edited, editedPooled)
			return pasteBackSkipped(resultBytes, "keep_region_changed")
		}
	}

	// compositeMask is fully overwritten by gaussianBlurGrayInto and
	// outPixels by compositeRange, so neither needs the pool's zeroing pass.
	compositeMask, maskPooled := acquirePooledBytesNoZero(w * h)
	gaussianBlurGrayInto(edited, compositeMask, w, h, float64(band)/2.0)
	// edited is still read below to preserve the fully edited region, so it
	// may only go back to its pool after that last access (P0-2: returning it
	// right after the blur raced with the next borrower zeroing the memory).
	for i, alpha := range compositeMask {
		v := min(255, int(alpha)*featherGain)
		if edited[i] > byte(v) {
			compositeMask[i] = edited[i]
		} else {
			compositeMask[i] = byte(v)
		}
	}
	releasePooledBytes(edited, editedPooled)

	hasAlpha := primary.HasAlpha || result.HasAlpha || opts.Background == "transparent"
	bands := 3
	if hasAlpha {
		bands = 4
	}
	pixels := w * h
	outPixels, outPooled := acquirePooledBytesNoZero(pixels * bands)
	compositeRange := func(startPx, endPx int) {
		for i := startPx; i < endPx; i++ {
			srcIdx := i * 4
			dstIdx := i * bands
			m := compositeMask[i]
			if m == 0 {
				copy(outPixels[dstIdx:dstIdx+bands], primary.RGBA[srcIdx:srcIdx+bands])
				continue
			}
			if m == 255 {
				copy(outPixels[dstIdx:dstIdx+bands], result.RGBA[srcIdx:srcIdx+bands])
				continue
			}
			mu := uint32(m)
			inv := 255 - mu
			for c := 0; c < bands; c++ {
				r := uint32(result.RGBA[srcIdx+c])
				p := uint32(primary.RGBA[srcIdx+c])
				outPixels[dstIdx+c] = byte((r*mu + p*inv + 127) / 255)
			}
		}
	}
	if pixels >= 262144 {
		workers := min(runtime.GOMAXPROCS(0), 8)
		if workers > 1 {
			var wg sync.WaitGroup
			chunk := (pixels + workers - 1) / workers
			for start := 0; start < pixels; start += chunk {
				end := min(pixels, start+chunk)
				wg.Add(1)
				go func(s, e int) {
					defer wg.Done()
					compositeRange(s, e)
				}(start, end)
			}
			wg.Wait()
		} else {
			compositeRange(0, pixels)
		}
	} else {
		compositeRange(0, pixels)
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
	releasePooledBytes(outPixels, outPooled)
	releasePooledBytes(compositeMask, maskPooled)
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
	x0s := make([]int, dw)
	x1s := make([]int, dw)
	wxs := make([]float64, dw)
	for x := 0; x < dw; x++ {
		fx := math.Max(0, (float64(x)+0.5)*float64(sw)/float64(dw)-0.5)
		x0 := int(math.Floor(fx))
		x0s[x] = x0
		x1s[x] = min(sw-1, x0+1)
		wxs[x] = fx - float64(x0)
	}
	for y := 0; y < dh; y++ {
		fy := math.Max(0, (float64(y)+0.5)*float64(sh)/float64(dh)-0.5)
		y0 := int(math.Floor(fy))
		y1 := min(sh-1, y0+1)
		wy := fy - float64(y0)
		for x := 0; x < dw; x++ {
			x0, x1, wx := x0s[x], x1s[x], wxs[x]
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
