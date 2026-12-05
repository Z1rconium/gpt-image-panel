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
	var seeds [][2]int
	checkBorder := func(x, y int) {
		totalEdge++
		if matches(x, y, true) {
			seeds = append(seeds, [2]int{x, y})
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
	if len(seeds) < max(1, int(float64(totalEdge)*0.05)) {
		return imageBytes, "not_detected", nil
	}

	visited := make([]byte, w*h)
	// A full-screen backdrop enqueues a large share of the frame: pre-size the
	// BFS frontier and store int32 linear indices (4B) instead of [2]int pairs
	// (16B), which halves the worst-case copy volume from append growth.
	pixels := w * h
	queue := make([]int32, 0, min(pixels/4+len(seeds)*4, pixels))
	for _, pt := range seeds {
		idx := pt[1]*w + pt[0]
		visited[idx] = 1
		queue = append(queue, int32(idx))
	}

	removed := 0
	for head := 0; head < len(queue); head++ {
		idx := int(queue[head])
		removed++
		x, y := idx%w, idx/w
		if x > 0 {
			if n := idx - 1; visited[n] == 0 && matches(x-1, y, false) {
				visited[n] = 1
				queue = append(queue, int32(n))
			}
		}
		if x+1 < w {
			if n := idx + 1; visited[n] == 0 && matches(x+1, y, false) {
				visited[n] = 1
				queue = append(queue, int32(n))
			}
		}
		if y > 0 {
			if n := idx - w; visited[n] == 0 && matches(x, y-1, false) {
				visited[n] = 1
				queue = append(queue, int32(n))
			}
		}
		if y+1 < h {
			if n := idx + w; visited[n] == 0 && matches(x, y+1, false) {
				visited[n] = 1
				queue = append(queue, int32(n))
			}
		}
	}
	if removed < max(1, int(float64(w*h)*0.02)) {
		return imageBytes, "not_detected", nil
	}

	rawMask := make([]byte, w*h)
	for i, v := range visited {
		if v == 0 {
			rawMask[i] = 255
		}
	}
	blurredAlpha := gaussianBlurGray(rawMask, w, h, 0.8)
	// DecodeRGBA returns an unshared pixel slice, so modulate alpha in place.
	for i := 0; i < w*h; i++ {
		origA := uint32(rgba[i*4+3])
		maskA := uint32(blurredAlpha[i])
		// Pillow ImageChops.multiply scaling: (a * b) / 255 rounded
		rgba[i*4+3] = byte((origA*maskA + 127) / 255)
	}

	outPNG, err := EncodeRaster(rgba, w, h, 4, "png", 6, false, nil)
	if err != nil {
		return nil, "", err
	}
	return outPNG, "applied", nil
}
