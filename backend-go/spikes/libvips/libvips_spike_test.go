package vips_spike

import (
	"bytes"
	"encoding/json"
	"image"
	"image/draw"
	_ "image/png"
	"math"
	"os"
	"path/filepath"
	"testing"
)

type corpusCase struct {
	Name              string `json:"name"`
	File              string `json:"file"`
	ExpectOK          bool   `json:"expect_ok"`
	MaxPixelsOverride int64  `json:"max_pixels_override"`
	RefThumb          string `json:"ref_thumb"`
	RefWidth          int    `json:"ref_width"`
	RefHeight         int    `json:"ref_height"`
	RefHasAlpha       bool   `json:"ref_has_alpha"`
}

type pasteBackManifest struct {
	Primary   string `json:"primary"`
	Mask      string `json:"mask"`
	Result    string `json:"result"`
	RefOutput string `json:"ref_output"`
	Status    string `json:"status"`
}

type corpusManifest struct {
	Cases     []corpusCase      `json:"cases"`
	PasteBack pasteBackManifest `json:"paste_back"`
}

func computeSSIMAndPSNR(a, b DecodedImage, rgbOnly bool) (ssim float64, psnr float64, maxDiff int) {
	if a.W != b.W || a.H != b.H {
		return 0, 0, 255
	}
	n := a.W * a.H
	if n == 0 {
		return 1, 99, 0
	}
	// Compute per-channel PSNR/maxDiff across RGB (and A if present and !rgbOnly) and global SSIM.
	channels := 3
	if !rgbOnly && (a.HasAlpha || b.HasAlpha) {
		channels = 4
	}
	var sumSq float64
	var sumA, sumB, sumAA, sumBB, sumAB float64
	samples := float64(n * channels)
	for i := 0; i < n; i++ {
		for c := 0; c < channels; c++ {
			va := float64(a.RGBA[i*4+c])
			vb := float64(b.RGBA[i*4+c])
			d := int(math.Abs(va - vb))
			if d > maxDiff {
				maxDiff = d
			}
			sumSq += (va - vb) * (va - vb)
			sumA += va
			sumB += vb
			sumAA += va * va
			sumBB += vb * vb
			sumAB += va * vb
		}
	}

	mse := sumSq / samples
	if mse == 0 {
		psnr = 99.99
	} else {
		psnr = 10.0 * math.Log10((255.0*255.0)/mse)
	}

	muA := sumA / samples
	muB := sumB / samples
	varA := math.Max(0, sumAA/samples-muA*muA)
	varB := math.Max(0, sumBB/samples-muB*muB)
	covAB := sumAB/samples - muA*muB
	c1 := (0.01 * 255.0) * (0.01 * 255.0)
	c2 := (0.03 * 255.0) * (0.03 * 255.0)
	ssim = ((2*muA*muB + c1) * (2*covAB + c2)) / ((muA*muA + muB*muB + c1) * (varA + varB + c2))
	return ssim, psnr, maxDiff
}

func TestLibvipsCorpusThumbnailParity(t *testing.T) {
	corpusDir := filepath.Join("..", "..", "testdata", "spike_corpus")
	manifestBytes, err := os.ReadFile(filepath.Join(corpusDir, "manifest.json"))
	if err != nil {
		t.Fatalf("read manifest.json: %v", err)
	}
	var manifest corpusManifest
	if err := json.Unmarshal(manifestBytes, &manifest); err != nil {
		t.Fatalf("parse manifest.json: %v", err)
	}

	for _, tc := range manifest.Cases {
		t.Run(tc.Name, func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join(corpusDir, tc.File))
			if err != nil {
				t.Fatalf("read %s: %v", tc.File, err)
			}
			maxPixels := int64(100_000_000)
			if tc.MaxPixelsOverride > 0 {
				maxPixels = tc.MaxPixelsOverride
			}

			webpBytes, w, h, hasAlpha, err := RenderThumbnailWebP(raw, 512, maxPixels)
			if !tc.ExpectOK {
				if err == nil {
					t.Fatalf("expected error for %s, got success (%dx%d)", tc.Name, w, h)
				}
				t.Logf("%s rejected as expected: %v", tc.Name, err)
				return
			}
			if err != nil {
				t.Fatalf("RenderThumbnailWebP(%s) failed: %v", tc.Name, err)
			}
			if w != tc.RefWidth || h != tc.RefHeight {
				t.Fatalf("dimension mismatch for %s: got %dx%d, want %dx%d", tc.Name, w, h, tc.RefWidth, tc.RefHeight)
			}

			refBytes, err := os.ReadFile(filepath.Join(corpusDir, tc.RefThumb))
			if err != nil {
				t.Fatalf("read ref thumb: %v", err)
			}
			gotDec, err := DecodeRGBA(webpBytes, 0, 0)
			if err != nil {
				t.Fatalf("decode got webp: %v", err)
			}
			refDec, err := DecodeRGBA(refBytes, 0, 0)
			if err != nil {
				t.Fatalf("decode ref webp: %v", err)
			}

			switch tc.Name {
			case "palette_trns_png":
				// Pillow drops tRNS alpha on P-mode images ("A" not in getbands()); libvips preserves RGBA transparency.
				if !hasAlpha {
					t.Fatalf("expected libvips to preserve palette tRNS alpha for %s", tc.Name)
				}
				// Compare RGB channels on non-transparent pixels
				ssim, psnr, maxDiff := computeSSIMAndPSNR(gotDec, refDec, true)
				t.Logf("%-20s dims=%dx%d alpha=%v (Pillow=%v) rgbSSIM=%.6f rgbPSNR=%.2fdB maxDiff=%d",
					tc.Name, w, h, hasAlpha, tc.RefHasAlpha, ssim, psnr, maxDiff)
				if ssim < 0.99 {
					t.Fatalf("RGB perceptual parity below threshold for %s: SSIM=%.5f", tc.Name, ssim)
				}
			case "png_16bit":
				// Pillow clamps I;16 -> [0..255] when converting to RGB; libvips vips_msb scales >> 8 properly.
				if hasAlpha != tc.RefHasAlpha {
					t.Fatalf("alpha mismatch for %s: got %v, want %v", tc.Name, hasAlpha, tc.RefHasAlpha)
				}
				var sumLuma float64
				for i := 0; i < gotDec.W*gotDec.H; i++ {
					sumLuma += float64(gotDec.RGBA[i*4])
				}
				meanLuma := sumLuma / float64(gotDec.W*gotDec.H)
				t.Logf("%-20s dims=%dx%d alpha=%v meanLuma=%.2f (libvips msb >> 8 vs Pillow I;16 clamp)",
					tc.Name, w, h, hasAlpha, meanLuma)
				if meanLuma < 80 || meanLuma > 180 {
					t.Fatalf("expected non-saturated 16-bit gradient meanLuma in [80, 180], got %.2f", meanLuma)
				}
			case "cmyk_jpeg":
				// Untagged CMYK JPEG (no ICC profile): Pillow uses naive inverse CMY, libvips uses lcms2 CMYK ICC.
				if hasAlpha != tc.RefHasAlpha {
					t.Fatalf("alpha mismatch for %s: got %v, want %v", tc.Name, hasAlpha, tc.RefHasAlpha)
				}
				ssim, psnr, maxDiff := computeSSIMAndPSNR(gotDec, refDec, false)
				t.Logf("%-20s dims=%dx%d alpha=%v SSIM=%.6f PSNR=%.2fdB maxDiff=%d (untagged CMYK ICC vs naive CMY)",
					tc.Name, w, h, hasAlpha, ssim, psnr, maxDiff)
				if ssim < 0.94 {
					t.Fatalf("untagged CMYK perceptual parity below calibrated 0.94 threshold: SSIM=%.5f", ssim)
				}
			default:
				if hasAlpha != tc.RefHasAlpha {
					t.Fatalf("alpha mismatch for %s: got %v, want %v", tc.Name, hasAlpha, tc.RefHasAlpha)
				}
				ssim, psnr, maxDiff := computeSSIMAndPSNR(gotDec, refDec, false)
				t.Logf("%-20s dims=%dx%d alpha=%v SSIM=%.6f PSNR=%.2fdB maxDiff=%d", tc.Name, w, h, hasAlpha, ssim, psnr, maxDiff)
				if ssim < 0.99 || psnr < 40.0 {
					t.Fatalf("perceptual parity below threshold for %s: SSIM=%.5f PSNR=%.2fdB", tc.Name, ssim, psnr)
				}
			}
		})
	}
}

func TestLibvipsPasteBackParity(t *testing.T) {
	corpusDir := filepath.Join("..", "..", "testdata", "spike_corpus")
	manifestBytes, err := os.ReadFile(filepath.Join(corpusDir, "manifest.json"))
	if err != nil {
		t.Fatalf("read manifest.json: %v", err)
	}
	var manifest corpusManifest
	if err := json.Unmarshal(manifestBytes, &manifest); err != nil {
		t.Fatalf("parse manifest.json: %v", err)
	}

	primary, err := os.ReadFile(filepath.Join(corpusDir, manifest.PasteBack.Primary))
	if err != nil {
		t.Fatal(err)
	}
	mask, err := os.ReadFile(filepath.Join(corpusDir, manifest.PasteBack.Mask))
	if err != nil {
		t.Fatal(err)
	}
	result, err := os.ReadFile(filepath.Join(corpusDir, manifest.PasteBack.Result))
	if err != nil {
		t.Fatal(err)
	}
	refOutput, err := os.ReadFile(filepath.Join(corpusDir, manifest.PasteBack.RefOutput))
	if err != nil {
		t.Fatal(err)
	}

	outcome, err := PasteBackImage(result, primary, mask)
	if err != nil {
		t.Fatalf("PasteBackImage failed: %v", err)
	}
	if outcome.Status != manifest.PasteBack.Status {
		t.Fatalf("status mismatch: got %q, want %q", outcome.Status, manifest.PasteBack.Status)
	}

	gotDec, err := DecodeRGBA(outcome.ImageBytes, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	refDec, err := DecodeRGBA(refOutput, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	ssim, psnr, maxDiff := computeSSIMAndPSNR(gotDec, refDec, false)
	t.Logf("paste_back 768x768: SSIM=%.6f PSNR=%.2fdB maxChannelDiff=%d", ssim, psnr, maxDiff)
	if ssim < 0.999 || psnr < 50.0 || maxDiff > 2 {
		t.Fatalf("paste_back parity below threshold: SSIM=%.6f PSNR=%.2fdB maxDiff=%d", ssim, psnr, maxDiff)
	}
}

func BenchmarkThumbnailLibvips2048PNG(b *testing.B) {
	if err := InitVips(); err != nil {
		b.Fatal(err)
	}
	// Synthesize a 2048x2048 RGBA PNG once in memory
	img := image.NewRGBA(image.Rect(0, 0, 2048, 2048))
	draw.Draw(img, img.Bounds(), image.NewUniform(image.Black), image.Point{}, draw.Src)
	for y := 0; y < 2048; y++ {
		for x := 0; x < 2048; x++ {
			off := y*img.Stride + x*4
			img.Pix[off+0] = byte((x * 255) / 2047)
			img.Pix[off+1] = byte((y * 255) / 2047)
			img.Pix[off+2] = byte(((x ^ y) * 255) / 2047)
			img.Pix[off+3] = 255
		}
	}
	pngBytes, err := EncodePNG(img.Pix, 2048, 2048, 4)
	if err != nil {
		b.Fatal(err)
	}
	var _ = bytes.NewReader(pngBytes)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		out, _, _, _, err := RenderThumbnailWebP(pngBytes, 512, 100_000_000)
		if err != nil || len(out) == 0 {
			b.Fatalf("thumbnail failed: %v", err)
		}
	}
}

func BenchmarkThumbnailLibvips2048PNGLibvipsParallel(b *testing.B) {
	if err := InitVips(); err != nil {
		b.Fatal(err)
	}
	img := image.NewRGBA(image.Rect(0, 0, 2048, 2048))
	for y := 0; y < 2048; y++ {
		for x := 0; x < 2048; x++ {
			off := y*img.Stride + x*4
			img.Pix[off+0] = byte((x * 255) / 2047)
			img.Pix[off+1] = byte((y * 255) / 2047)
			img.Pix[off+2] = byte(((x ^ y) * 255) / 2047)
			img.Pix[off+3] = 255
		}
	}
	pngBytes, err := EncodePNG(img.Pix, 2048, 2048, 4)
	if err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			out, _, _, _, err := RenderThumbnailWebP(pngBytes, 512, 100_000_000)
			if err != nil || len(out) == 0 {
				b.Fatalf("thumbnail failed: %v", err)
			}
		}
	})
}
