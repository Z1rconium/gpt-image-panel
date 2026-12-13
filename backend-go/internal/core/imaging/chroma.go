package imaging

import "fmt"

// RemoveChromaBackground removes a solid green/magenta backdrop connected to frame borders.
func RemoveChromaBackground(imageBytes []byte, mode string, maxPixels int64) ([]byte, string, error) {
	if DetectImageFormat(imageBytes) == "" {
		return nil, "", fmt.Errorf("Generated image format is not supported")
	}
	img, err := DecodeRGBA(imageBytes, maxPixels)
	if err != nil {
		return nil, "", fmt.Errorf("Could not decode generated image pixels: %w", err)
	}
	w, h := img.W, img.H
	rgba := img.RGBA

	matches := func(x, y int, strict bool) bool {
		i := (y*w + x) * 4
		r, g, b := int(rgba[i]), int(rgba[i+1]), int(rgba[i+2])
		minDom := 135
		maxOther := 140
		minDelta := 60
		if strict {
			minDom = 190
			maxOther = 85
			minDelta = 100
		}
		if mode == "chroma_green" {
			return g >= minDom && r <= maxOther && b <= maxOther && g-max(r, b) >= minDelta
		}
		return min(r, b) >= minDom && g <= maxOther && min(r, b)-g >= minDelta
	}

	totalEdge := 0
	var curr []int32
	checkBorder := func(x, y int) {
		totalEdge++
		if matches(x, y, true) {
			curr = append(curr, int32(y*w+x))
		}
	}
	for x := 0; x < w; x++ {
		checkBorder(x, 0)
	}
	if h > 1 {
		for x := 0; x < w; x++ {
			checkBorder(x, h-1)
		}
	}
	if h > 2 && w > 0 {
		for y := 1; y < h-1; y++ {
			checkBorder(0, y)
			if w > 1 {
				checkBorder(w-1, y)
			}
		}
	}
	if len(curr) < max(1, int(float64(totalEdge)*0.05)) {
		return imageBytes, "not_detected", nil
	}

	visited, visitedPooled := acquirePooledBytes(w * h)
	for _, idx := range curr {
		visited[idx] = 1
	}
	next := make([]int32, 0, len(curr))

	// Traverse layer by layer so dequeued indices are immediately reusable without retaining processed pixels.
	removed := 0
	for len(curr) > 0 {
		next = next[:0]
		for _, rawIdx := range curr {
			idx := int(rawIdx)
			removed++
			x, y := idx%w, idx/w
			if x > 0 {
				if n := idx - 1; visited[n] == 0 && matches(x-1, y, false) {
					visited[n] = 1
					next = append(next, int32(n))
				}
			}
			if x+1 < w {
				if n := idx + 1; visited[n] == 0 && matches(x+1, y, false) {
					visited[n] = 1
					next = append(next, int32(n))
				}
			}
			if y > 0 {
				if n := idx - w; visited[n] == 0 && matches(x, y-1, false) {
					visited[n] = 1
					next = append(next, int32(n))
				}
			}
			if y+1 < h {
				if n := idx + w; visited[n] == 0 && matches(x, y+1, false) {
					visited[n] = 1
					next = append(next, int32(n))
				}
			}
		}
		curr, next = next, curr
	}
	if removed < max(1, int(float64(w*h)*0.02)) {
		releasePooledBytes(visited, visitedPooled)
		return imageBytes, "not_detected", nil
	}

	// Reuse visited in place as the 0/255 alpha mask for gaussianBlurGray.
	_ = stripParallel(w*h, func(start, end int) int {
		for i := start; i < end; i++ {
			if visited[i] == 0 {
				visited[i] = 255
			} else {
				visited[i] = 0
			}
		}
		return 0
	})
	// The blur consumes its input, so the pooled visited buffer can go back
	// to its pool as soon as the blur returns. The blur writes every output
	// pixel, so the destination skips the pool's zeroing pass.
	blurredAlpha, blurredPooled := acquirePooledBytesNoZero(w * h)
	gaussianBlurGrayInto(visited, blurredAlpha, w, h, 0.8)
	releasePooledBytes(visited, visitedPooled)
	// DecodeRGBA returns an unshared pixel slice, so modulate alpha in place.
	// Constant-stride induction keeps bounds checks off the per-pixel path.
	totalPx := w * h
	_ = stripParallel(totalPx, func(start, end int) int {
		for off := start*4 + 3; off < end*4; off += 4 {
			origA := uint32(rgba[off])
			maskA := uint32(blurredAlpha[off>>2])
			// Pillow ImageChops.multiply scaling: (a * b) / 255 rounded
			rgba[off] = byte((origA*maskA + 127) / 255)
		}
		return 0
	})
	releasePooledBytes(blurredAlpha, blurredPooled)

	outPNG, err := EncodeRaster(rgba, w, h, 4, "png", 6, false, nil)
	if err != nil {
		return nil, "", err
	}
	return outPNG, "applied", nil
}
