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

	edgeSeen := make(map[int]bool, 2*(w+h))
	var edgePts [][2]int
	addEdge := func(x, y int) {
		idx := y*w + x
		if !edgeSeen[idx] {
			edgeSeen[idx] = true
			edgePts = append(edgePts, [2]int{x, y})
		}
	}
	for x := 0; x < w; x++ {
		addEdge(x, 0)
		addEdge(x, h-1)
	}
	for y := 0; y < h; y++ {
		addEdge(0, y)
		addEdge(w-1, y)
	}

	var seeds [][2]int
	for _, pt := range edgePts {
		if matches(pt[0], pt[1], true) {
			seeds = append(seeds, pt)
		}
	}
	if len(seeds) < max(1, int(float64(len(edgePts))*0.05)) {
		return imageBytes, "not_detected", nil
	}

	visited := make([]byte, w*h)
	queue := make([][2]int, 0, len(seeds)*4)
	for _, pt := range seeds {
		visited[pt[1]*w+pt[0]] = 1
		queue = append(queue, pt)
	}

	removed := 0
	for head := 0; head < len(queue); head++ {
		pt := queue[head]
		removed++
		x, y := pt[0], pt[1]
		for _, nb := range [4][2]int{{x - 1, y}, {x + 1, y}, {x, y - 1}, {x, y + 1}} {
			nx, ny := nb[0], nb[1]
			if nx < 0 || nx >= w || ny < 0 || ny >= h {
				continue
			}
			idx := ny*w + nx
			if visited[idx] == 0 && matches(nx, ny, false) {
				visited[idx] = 1
				queue = append(queue, nb)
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
	outRGBA := make([]byte, len(rgba))
	copy(outRGBA, rgba)
	for i := 0; i < w*h; i++ {
		origA := uint32(outRGBA[i*4+3])
		maskA := uint32(blurredAlpha[i])
		// Pillow ImageChops.multiply scaling: (a * b) / 255 rounded
		outRGBA[i*4+3] = byte((origA*maskA + 127) / 255)
	}

	outPNG, err := EncodeRaster(outRGBA, w, h, 4, "png", 6, false, nil)
	if err != nil {
		return nil, "", err
	}
	return outPNG, "applied", nil
}
