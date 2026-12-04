package imaging

import (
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
