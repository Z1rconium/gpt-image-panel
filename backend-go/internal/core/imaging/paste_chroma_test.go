package imaging

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestPasteBackGoldenCorpusParity(t *testing.T) {
	corpusDir := filepath.Join("..", "..", "..", "testdata", "spike_corpus", "paste_back")
	primaryBytes, err := os.ReadFile(filepath.Join(corpusDir, "primary.png"))
	if err != nil {
		t.Fatalf("read primary.png: %v", err)
	}
	maskBytes, err := os.ReadFile(filepath.Join(corpusDir, "mask.png"))
	if err != nil {
		t.Fatalf("read mask.png: %v", err)
	}
	resultBytes, err := os.ReadFile(filepath.Join(corpusDir, "result.png"))
	if err != nil {
		t.Fatalf("read result.png: %v", err)
	}
	refBytes, err := os.ReadFile(filepath.Join(corpusDir, "ref_output.png"))
	if err != nil {
		t.Fatalf("read ref_output.png: %v", err)
	}

	outBytes, status, meta, err := PasteBackBytes(resultBytes, primaryBytes, maskBytes, PasteBackOptions{}, 50*1024*1024, 36_000_000)
	if err != nil {
		t.Fatalf("PasteBackBytes failed: %v", err)
	}
	if status != "applied" || meta["paste_back"] != "applied" {
		t.Fatalf("expected status=applied, got %q %+v", status, meta)
	}
	got, err := DecodeRGBA(outBytes, 36_000_000)
	if err != nil {
		t.Fatalf("decode got: %v", err)
	}
	ref, err := DecodeRGBA(refBytes, 36_000_000)
	if err != nil {
		t.Fatalf("decode ref: %v", err)
	}
	if got.W != ref.W || got.H != ref.H {
		t.Fatalf("dimension mismatch: %dx%d vs %dx%d", got.W, got.H, ref.W, ref.H)
	}
	var maxDiff int
	for i := range got.RGBA {
		d := int(got.RGBA[i]) - int(ref.RGBA[i])
		if d < 0 {
			d = -d
		}
		if d > maxDiff {
			maxDiff = d
		}
	}
	if maxDiff > 5 {
		t.Fatalf("paste-back golden corpus max pixel diff %d exceeds L5 tolerance", maxDiff)
	}

	// Drift guard check: completely changed outside pixels -> skipped:keep_region_changed
	altered := make([]byte, len(ref.RGBA))
	for i := 0; i < len(altered); i += 4 {
		altered[i] = 250
		altered[i+1] = 250
		altered[i+2] = 250
		altered[i+3] = 255
	}
	alteredPNG, err := EncodeRaster(altered, ref.W, ref.H, 4, "png", 5, false, nil)
	if err != nil {
		t.Fatalf("encode altered: %v", err)
	}
	_, skipStatus, _, err := PasteBackBytes(alteredPNG, primaryBytes, maskBytes, PasteBackOptions{}, 50*1024*1024, 36_000_000)
	if err != nil || skipStatus != "skipped:keep_region_changed" {
		t.Fatalf("expected skipped:keep_region_changed, got %q err=%v", skipStatus, err)
	}
}

func TestChromaMaskAndMarkupValidation(t *testing.T) {
	// 32x32 green background with 8x8 red center box -> chroma_green applied
	w, h := 32, 32
	rgba := make([]byte, w*h*4)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			i := (y*w + x) * 4
			if x >= 12 && x < 20 && y >= 12 && y < 20 {
				rgba[i], rgba[i+1], rgba[i+2], rgba[i+3] = 255, 0, 0, 255
			} else {
				rgba[i], rgba[i+1], rgba[i+2], rgba[i+3] = 0, 255, 0, 255
			}
		}
	}
	greenPNG, err := EncodeRaster(rgba, w, h, 4, "png", 5, false, nil)
	if err != nil {
		t.Fatalf("encode chroma sample: %v", err)
	}
	outBytes, cStatus, err := RemoveChromaBackground(greenPNG, "chroma_green", 36_000_000)
	if err != nil || cStatus != "applied" {
		t.Fatalf("expected chroma applied, got %q err=%v", cStatus, err)
	}
	outDec, err := DecodeRGBA(outBytes, 36_000_000)
	if err != nil || outDec.RGBA[3] != 0 || outDec.RGBA[(16*w+16)*4+3] != 255 {
		t.Fatalf("unexpected alpha after chroma removal: corner=%d center=%d err=%v", outDec.RGBA[3], outDec.RGBA[(16*w+16)*4+3], err)
	}

	// Mask validation + LA optimization
	dir := t.TempDir()
	maskPath := filepath.Join(dir, "mask.png")
	maskPixels := make([]byte, w*h*4)
	for i := 0; i < w*h; i++ {
		maskPixels[i*4+3] = 255
	}
	maskPixels[3] = 0 // 1 transparent pixel
	maskPNG, _ := EncodeRaster(maskPixels, w, h, 4, "png", 5, false, nil)
	_ = os.WriteFile(maskPath, maskPNG, 0o600)

	info, err := ValidateEditMaskFile(maskPath, w, h, 36_000_000)
	if err != nil {
		t.Fatalf("ValidateEditMaskFile failed: %v", err)
	}
	if len(info.OptimizedPNG) == 0 || info.TransparentRatio <= 0 {
		t.Fatalf("unexpected mask info: %+v", info)
	}
	if err := ValidateEditMarkup(maskPath, w, h); err != nil {
		t.Fatalf("ValidateEditMarkup failed: %v", err)
	}
}

func TestPasteBackRescalesMismatchedResult(t *testing.T) {
	corpusDir := filepath.Join("..", "..", "..", "testdata", "spike_corpus", "paste_back")
	primaryBytes, err := os.ReadFile(filepath.Join(corpusDir, "primary.png"))
	if err != nil {
		t.Fatalf("read primary.png: %v", err)
	}
	maskBytes, err := os.ReadFile(filepath.Join(corpusDir, "mask.png"))
	if err != nil {
		t.Fatalf("read mask.png: %v", err)
	}
	resultBytes, err := os.ReadFile(filepath.Join(corpusDir, "result.png"))
	if err != nil {
		t.Fatalf("read result.png: %v", err)
	}
	result, err := DecodeRGBA(resultBytes, 36_000_000)
	if err != nil {
		t.Fatalf("decode result: %v", err)
	}
	halfW, halfH := result.W/2, result.H/2
	half, err := ResizeRGBA(result.RGBA, result.W, result.H, halfW, halfH)
	if err != nil {
		t.Fatalf("resize result: %v", err)
	}
	halfPNG, err := EncodeRaster(half, halfW, halfH, 4, "png", 5, false, nil)
	if err != nil {
		t.Fatalf("encode half result: %v", err)
	}

	// Header probe must report the stored result size without a full decode.
	header, err := ProbeHeader(halfPNG, 36_000_000)
	if err != nil || header.W != halfW || header.H != halfH {
		t.Fatalf("probe header = %+v err=%v, want %dx%d", header, err, halfW, halfH)
	}

	outBytes, status, meta, err := PasteBackBytes(halfPNG, primaryBytes, maskBytes, PasteBackOptions{}, 50*1024*1024, 36_000_000)
	if err != nil {
		t.Fatalf("PasteBackBytes failed: %v", err)
	}
	if status != "applied" || meta["paste_back_scale"] != 2.0 {
		t.Fatalf("expected applied with scale 2, got %q %+v", status, meta)
	}
	got, err := DecodeRGBA(outBytes, 36_000_000)
	if err != nil {
		t.Fatalf("decode got: %v", err)
	}
	if got.W != result.W || got.H != result.H {
		t.Fatalf("expected output %dx%d, got %dx%d", result.W, result.H, got.W, got.H)
	}
}

func referenceRemoveChromaBackground(imageBytes []byte, mode string, maxPixels int64) ([]byte, string, error) {
	img, err := DecodeRGBA(imageBytes, maxPixels)
	if err != nil {
		return nil, "", err
	}
	w, h, rgba := img.W, img.H, img.RGBA
	matches := func(x, y int, strict bool) bool {
		i := (y*w + x) * 4
		r, g, b := int(rgba[i]), int(rgba[i+1]), int(rgba[i+2])
		minDom, maxOther, minDelta := 135, 140, 60
		if strict {
			minDom, maxOther, minDelta = 190, 85, 100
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
	var queue []int32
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
		for _, nb := range [][2]int{{x - 1, y}, {x + 1, y}, {x, y - 1}, {x, y + 1}} {
			nx, ny := nb[0], nb[1]
			if nx >= 0 && nx < w && ny >= 0 && ny < h {
				n := ny*w + nx
				if visited[n] == 0 && matches(nx, ny, false) {
					visited[n] = 1
					queue = append(queue, int32(n))
				}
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
	for i := 0; i < w*h; i++ {
		rgba[i*4+3] = byte((uint32(rgba[i*4+3])*uint32(blurredAlpha[i]) + 127) / 255)
	}
	outPNG, err := EncodeRaster(rgba, w, h, 4, "png", 6, false, nil)
	if err != nil {
		return nil, "", err
	}
	return outPNG, "applied", nil
}

func TestChromaLayeredBFSParityAndEdgeCases(t *testing.T) {
	makeCanvas := func(w, h int, paint func(x, y int) (byte, byte, byte, byte)) []byte {
		rgba := make([]byte, w*h*4)
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				r, g, b, a := paint(x, y)
				i := (y*w + x) * 4
				rgba[i], rgba[i+1], rgba[i+2], rgba[i+3] = r, g, b, a
			}
		}
		pngBytes, err := EncodeRaster(rgba, w, h, 4, "png", 5, false, nil)
		if err != nil {
			t.Fatalf("EncodeRaster(%dx%d): %v", w, h, err)
		}
		return pngBytes
	}

	cases := []struct {
		name       string
		mode       string
		wantStatus string
		img        []byte
	}{
		{
			name: "full_green", mode: "chroma_green", wantStatus: "applied",
			img: makeCanvas(32, 32, func(_, _ int) (byte, byte, byte, byte) { return 0, 255, 0, 255 }),
		},
		{
			name: "full_magenta", mode: "chroma_magenta", wantStatus: "applied",
			img: makeCanvas(32, 32, func(_, _ int) (byte, byte, byte, byte) { return 255, 0, 255, 255 }),
		},
		{
			name: "isolated_interior_block_stays_opaque", mode: "chroma_green", wantStatus: "applied",
			img: makeCanvas(32, 32, func(x, y int) (byte, byte, byte, byte) {
				if x >= 8 && x < 24 && y >= 8 && y < 24 {
					if x >= 12 && x < 20 && y >= 12 && y < 20 {
						return 0, 255, 0, 255 // isolated interior green
					}
					return 200, 40, 40, 255
				}
				return 0, 255, 0, 255
			}),
		},
		{
			name: "narrow_1px_corridor_into_cavity", mode: "chroma_green", wantStatus: "applied",
			img: makeCanvas(24, 24, func(x, y int) (byte, byte, byte, byte) {
				if (x >= 10 && x <= 14 && y >= 10 && y <= 14) || (x == 12 && y < 10) || x == 0 || x == 23 || y == 0 || y == 23 {
					return 0, 255, 0, 255
				}
				return 60, 60, 200, 255
			}),
		},
		{
			name: "single_column_1x24", mode: "chroma_green", wantStatus: "applied",
			img: makeCanvas(1, 24, func(_, y int) (byte, byte, byte, byte) {
				if y >= 10 && y < 16 {
					return 220, 50, 50, 255
				}
				return 0, 255, 0, 255
			}),
		},
		{
			name: "single_row_24x1", mode: "chroma_magenta", wantStatus: "applied",
			img: makeCanvas(24, 1, func(x, _ int) (byte, byte, byte, byte) {
				if x >= 10 && x < 16 {
					return 50, 220, 50, 255
				}
				return 255, 0, 255, 255
			}),
		},
		{
			name: "semi_transparent_foreground", mode: "chroma_green", wantStatus: "applied",
			img: makeCanvas(24, 24, func(x, y int) (byte, byte, byte, byte) {
				if x >= 8 && x < 16 && y >= 8 && y < 16 {
					if x == 12 {
						return 250, 250, 250, 0
					}
					return 240, 120, 80, 128
				}
				return 0, 255, 0, 255
			}),
		},
		{
			// 40x40 has totalEdge=156, 5% threshold = int(156*0.05) = 7. 6 border pixels -> not_detected.
			name: "border_threshold_minus_one", mode: "chroma_green", wantStatus: "not_detected",
			img: makeCanvas(40, 40, func(x, y int) (byte, byte, byte, byte) {
				if y == 0 && x < 6 {
					return 0, 255, 0, 255
				}
				return 80, 80, 80, 255
			}),
		},
		{
			// 7 border pixels on 40x40 meets 5% (7 >= 7); fill 40 total px >= 2% (32).
			name: "border_threshold_exact", mode: "chroma_green", wantStatus: "applied",
			img: makeCanvas(40, 40, func(x, y int) (byte, byte, byte, byte) {
				if x < 7 && y < 6 {
					return 0, 255, 0, 255
				}
				return 80, 80, 80, 255
			}),
		},
		{
			// 20x20=400 px, 2% threshold = 8 px, 5% border (76) = 3 px. 7 green px -> not_detected.
			name: "area_threshold_minus_one", mode: "chroma_green", wantStatus: "not_detected",
			img: makeCanvas(20, 20, func(x, y int) (byte, byte, byte, byte) {
				if (y == 0 && x < 4) || (y == 1 && x < 3) {
					return 0, 255, 0, 255
				}
				return 80, 80, 80, 255
			}),
		},
		{
			// 8 green px on 20x20 meets 2% (8 >= 8) and 5% border (4 >= 3).
			name: "area_threshold_exact", mode: "chroma_green", wantStatus: "applied",
			img: makeCanvas(20, 20, func(x, y int) (byte, byte, byte, byte) {
				if y < 2 && x < 4 {
					return 0, 255, 0, 255
				}
				return 80, 80, 80, 255
			}),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotBytes, gotStatus, err := RemoveChromaBackground(tc.img, tc.mode, 36_000_000)
			if err != nil {
				t.Fatalf("RemoveChromaBackground: %v", err)
			}
			refBytes, refStatus, err := referenceRemoveChromaBackground(tc.img, tc.mode, 36_000_000)
			if err != nil {
				t.Fatalf("referenceRemoveChromaBackground: %v", err)
			}
			if gotStatus != tc.wantStatus || gotStatus != refStatus {
				t.Fatalf("status=%q ref=%q want=%q", gotStatus, refStatus, tc.wantStatus)
			}
			if gotStatus == "not_detected" {
				if !bytes.Equal(gotBytes, tc.img) {
					t.Fatalf("not_detected modified input bytes")
				}
				return
			}
			gotDec, err := DecodeRGBA(gotBytes, 36_000_000)
			if err != nil {
				t.Fatalf("decode got: %v", err)
			}
			refDec, err := DecodeRGBA(refBytes, 36_000_000)
			if err != nil {
				t.Fatalf("decode ref: %v", err)
			}
			if gotDec.W != refDec.W || gotDec.H != refDec.H || !bytes.Equal(gotDec.RGBA, refDec.RGBA) {
				t.Fatalf("pixel mismatch vs reference implementation")
			}
		})
	}
}

func TestPasteBackDriftBoundaryAndTinyKeepRegion(t *testing.T) {
	const w, h = 64, 64
	encodeSolid := func(paint func(x, y int) (byte, byte, byte, byte)) []byte {
		rgba := make([]byte, w*h*4)
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				r, g, b, a := paint(x, y)
				i := (y*w + x) * 4
				rgba[i], rgba[i+1], rgba[i+2], rgba[i+3] = r, g, b, a
			}
		}
		b, err := EncodeRaster(rgba, w, h, 4, "png", 5, false, nil)
		if err != nil {
			t.Fatalf("EncodeRaster: %v", err)
		}
		return b
	}

	primary := encodeSolid(func(_, _ int) (byte, byte, byte, byte) { return 100, 100, 100, 255 })
	mask := encodeSolid(func(x, y int) (byte, byte, byte, byte) {
		if x >= 28 && x < 36 && y >= 28 && y < 36 {
			return 0, 0, 0, 0
		}
		return 0, 0, 0, 255
	})

	// 1. Drift mean exactly 12.0 -> applied.
	exactResult := encodeSolid(func(x, y int) (byte, byte, byte, byte) {
		if x >= 28 && x < 36 && y >= 28 && y < 36 {
			return 200, 50, 20, 255
		}
		return 112, 100, 100, 255
	})
	out, status, meta, err := PasteBackBytes(exactResult, primary, mask, PasteBackOptions{}, 10<<20, 10_000_000)
	if err != nil || status != "applied" || meta["paste_back"] != "applied" {
		t.Fatalf("exact drift 12.0: status=%q meta=%+v err=%v", status, meta, err)
	}
	dec, err := DecodeRGBA(out, 10_000_000)
	if err != nil {
		t.Fatalf("decode exact output: %v", err)
	}
	center := (32*w + 32) * 4
	if dec.RGBA[center] != 200 || dec.RGBA[center+1] != 50 || dec.RGBA[center+2] != 20 {
		t.Fatalf("center pixel = (%d,%d,%d), want (200,50,20)", dec.RGBA[center], dec.RGBA[center+1], dec.RGBA[center+2])
	}
	if dec.RGBA[0] != 100 || dec.RGBA[1] != 100 || dec.RGBA[2] != 100 {
		t.Fatalf("corner pixel = (%d,%d,%d), want (100,100,100)", dec.RGBA[0], dec.RGBA[1], dec.RGBA[2])
	}

	// 2. Drift mean just above 12.0 (one kept pixel +13 instead of +12) -> skipped:keep_region_changed.
	overResult := encodeSolid(func(x, y int) (byte, byte, byte, byte) {
		if x >= 28 && x < 36 && y >= 28 && y < 36 {
			return 200, 50, 20, 255
		}
		if x == 0 && y == 0 {
			return 113, 100, 100, 255
		}
		return 112, 100, 100, 255
	})
	out, status, meta, err = PasteBackBytes(overResult, primary, mask, PasteBackOptions{}, 10<<20, 10_000_000)
	if err != nil || status != "skipped:keep_region_changed" || meta["paste_back"] != "skipped:keep_region_changed" {
		t.Fatalf("over drift: status=%q meta=%+v err=%v", status, meta, err)
	}
	if !bytes.Equal(out, overResult) {
		t.Fatalf("skipped paste-back must return original result bytes unchanged")
	}

	// 3. Tiny kept region (<2% after dilation): opaque only on [0,13)x[0,13) -> 5x5=25 kept px (0.61%).
	tinyMask := encodeSolid(func(x, y int) (byte, byte, byte, byte) {
		if x < 13 && y < 13 {
			return 0, 0, 0, 255
		}
		return 0, 0, 0, 0
	})
	tinyPrimary := encodeSolid(func(_, _ int) (byte, byte, byte, byte) { return 10, 10, 10, 255 })
	tinyResult := encodeSolid(func(_, _ int) (byte, byte, byte, byte) { return 250, 250, 250, 255 })
	out, status, meta, err = PasteBackBytes(tinyResult, tinyPrimary, tinyMask, PasteBackOptions{}, 10<<20, 10_000_000)
	if err != nil || status != "applied" || meta["paste_back"] != "applied" || len(out) == 0 {
		t.Fatalf("tiny keep region: status=%q meta=%+v err=%v", status, meta, err)
	}
}
