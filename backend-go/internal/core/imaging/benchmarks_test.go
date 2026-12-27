package imaging

import (
	"context"
	"math"
	"os"
	"path/filepath"
	"testing"
)

// The benchmarks below pin the hot production paths from the optimization
// plan's section 5: chroma removal end-to-end, paste-back compositing,
// thumbnail rendering on both the thumb_fast and libvips fallback routes,
// and the P1 validate/normalize pipeline.

func benchRGBA(w, h int, paint func(x, y int) (byte, byte, byte, byte)) []byte {
	rgba := make([]byte, w*h*4)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			r, g, b, a := paint(x, y)
			i := (y*w + x) * 4
			rgba[i], rgba[i+1], rgba[i+2], rgba[i+3] = r, g, b, a
		}
	}
	return rgba
}

// benchGreenScreenPNG paints a chroma-green backdrop with a centered subject
// disk, the shape RemoveChromaBackground is built for.
func benchGreenScreenPNG(w, h int) []byte {
	cx, cy := float64(w)/2, float64(h)/2
	r := float64(min(w, h)) / 3
	rgba := benchRGBA(w, h, func(x, y int) (byte, byte, byte, byte) {
		dx, dy := float64(x)-cx, float64(y)-cy
		if dx*dx+dy*dy <= r*r {
			return 180, 60, 50, 255
		}
		return 20, 230, 40, 255
	})
	png, err := EncodeRaster(rgba, w, h, 4, "png", 5, false, nil)
	if err != nil {
		panic(err)
	}
	return png
}

func BenchmarkRemoveChromaBackground(b *testing.B) {
	src := benchGreenScreenPNG(2048, 2048)
	b.ReportAllocs()
	b.SetBytes(int64(len(src)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		out, status, err := RemoveChromaBackground(src, "chroma_green", 36_000_000)
		if err != nil {
			b.Fatalf("RemoveChromaBackground: %v", err)
		}
		if status != "applied" || len(out) == 0 {
			b.Fatalf("expected applied status, got %q", status)
		}
	}
}

func BenchmarkPasteBackBytes(b *testing.B) {
	const dim = 2048
	cx, cy := float64(dim)/2, float64(dim)/2
	r := float64(dim) / 3

	primaryRGBA := benchRGBA(dim, dim, func(x, y int) (byte, byte, byte, byte) {
		return byte(x % 251), byte(y % 241), 90, 255
	})
	primary, err := EncodeRaster(primaryRGBA, dim, dim, 4, "png", 5, false, nil)
	if err != nil {
		b.Fatalf("encode primary: %v", err)
	}

	// Result mirrors the primary outside the mask (the drift guard requires
	// preserved pixels to match) and carries new content inside the mask,
	// which is the production shape of a paste-back edit.
	inMask := func(x, y int) bool {
		dx, dy := float64(x)-cx, float64(y)-cy
		return dx*dx+dy*dy <= (r-8)*(r-8)
	}
	resultRGBA := make([]byte, len(primaryRGBA))
	copy(resultRGBA, primaryRGBA)
	for y := 0; y < dim; y++ {
		for x := 0; x < dim; x++ {
			if inMask(x, y) {
				i := (y*dim + x) * 4
				resultRGBA[i] = byte((x * 3) % 255)
				resultRGBA[i+1] = byte((y * 5) % 255)
				resultRGBA[i+2] = byte((x + y) % 255)
			}
		}
	}
	result, err := EncodeRaster(resultRGBA, dim, dim, 4, "png", 5, false, nil)
	if err != nil {
		b.Fatalf("encode result: %v", err)
	}

	// Mask: alpha 0 inside the edit circle, 255 outside (alpha marks the
	// keep region; the alpha band is the only one consumed).
	maskRGBA := benchRGBA(dim, dim, func(x, y int) (byte, byte, byte, byte) {
		dx, dy := float64(x)-cx, float64(y)-cy
		d := dx*dx + dy*dy
		switch {
		case d <= (r-16)*(r-16):
			return 0, 0, 0, 0
		case d <= r*r:
			t := (float64(r) - math.Sqrt(d)) / 16.0
			return 0, 0, 0, byte(t * 255)
		default:
			return 0, 0, 0, 255
		}
	})
	mask, err := EncodeRaster(maskRGBA, dim, dim, 4, "png", 5, false, nil)
	if err != nil {
		b.Fatalf("encode mask: %v", err)
	}

	b.ReportAllocs()
	b.SetBytes(int64(len(result)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		out, status, _, err := PasteBackBytes(result, primary, mask, PasteBackOptions{}, 50*1024*1024, 36_000_000)
		if err != nil {
			b.Fatalf("PasteBackBytes: %v", err)
		}
		if status != "applied" || len(out) == 0 {
			b.Fatalf("expected applied status, got %q", status)
		}
	}
}

func BenchmarkRenderThumbnailWebP(b *testing.B) {
	const w, h = 3840, 2160
	rgba := benchRGBA(w, h, func(x, y int) (byte, byte, byte, byte) {
		return byte(x % 251), byte(y % 253), byte((x + y) % 251), 255
	})
	plain, err := EncodeRaster(rgba, w, h, 4, "jpeg", 92, false, nil)
	if err != nil {
		b.Fatalf("encode jpeg: %v", err)
	}
	// Embedding an ICC profile makes thumb_fast bail (it refuses ICC-carrying
	// JPEGs) so the libvips fallback route is exercised. The profile comes
	// from the repo's ICC corpus image; libvips silently drops hand-rolled
	// invalid profiles on save.
	icc := benchCorpusICC(b)
	withICC, err := EncodeRaster(rgba, w, h, 4, "jpeg", 92, false, icc)
	if err != nil {
		b.Fatalf("encode jpeg with ICC: %v", err)
	}

	b.Run("thumb_fast", func(b *testing.B) {
		b.ReportAllocs()
		b.SetBytes(int64(len(plain)))
		for i := 0; i < b.N; i++ {
			out, tw, th, _, err := RenderThumbnailWebP(plain, 512, 36_000_000)
			if err != nil {
				b.Fatalf("RenderThumbnailWebP: %v", err)
			}
			if len(out) == 0 || tw != 512 {
				b.Fatalf("unexpected thumbnail %dx%d", tw, th)
			}
		}
	})
	if icc == nil {
		b.Skip("vips_fallback requires the ICC corpus image (testdata/spike_corpus/icc.jpg)")
	}
	b.Run("vips_fallback", func(b *testing.B) {
		b.ReportAllocs()
		b.SetBytes(int64(len(withICC)))
		for i := 0; i < b.N; i++ {
			out, tw, th, _, err := RenderThumbnailWebP(withICC, 512, 36_000_000)
			if err != nil {
				b.Fatalf("RenderThumbnailWebP: %v", err)
			}
			if len(out) == 0 || tw != 512 {
				b.Fatalf("unexpected thumbnail %dx%d", tw, th)
			}
		}
	})
}

// benchCorpusICC extracts a real ICC profile from the repository's ICC
// corpus image. libvips drops invalid profiles on save, so a hand-rolled
// header would not produce an ICC-carrying JPEG.
func benchCorpusICC(tb testing.TB) []byte {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "testdata", "spike_corpus", "icc.jpg"))
	if err != nil {
		return nil
	}
	img, err := DecodeRGBA(raw, 36_000_000)
	if err != nil || len(img.ICCProfile) == 0 {
		return nil
	}
	return img.ICCProfile
}

func BenchmarkValidateAndNormalizeImageFile(b *testing.B) {
	const dim = 2048
	dir := b.TempDir()

	rgba := benchRGBA(dim, dim, func(x, y int) (byte, byte, byte, byte) {
		return byte(x % 251), byte(y % 253), byte((x + y) % 251), 255
	})
	pngBytes, err := EncodeRaster(rgba, dim, dim, 4, "png", 5, false, nil)
	if err != nil {
		b.Fatalf("encode png: %v", err)
	}
	pngPath := filepath.Join(dir, "bench.png")
	if err := os.WriteFile(pngPath, pngBytes, 0o644); err != nil {
		b.Fatalf("write png: %v", err)
	}
	jpegBytes, err := EncodeRaster(rgba, dim, dim, 4, "jpeg", 92, false, nil)
	if err != nil {
		b.Fatalf("encode jpeg: %v", err)
	}
	jpegPath := filepath.Join(dir, "bench.jpg")
	if err := os.WriteFile(jpegPath, jpegBytes, 0o644); err != nil {
		b.Fatalf("write jpeg: %v", err)
	}

	b.Run("png", func(b *testing.B) {
		b.ReportAllocs()
		b.SetBytes(int64(len(pngBytes)))
		for i := 0; i < b.N; i++ {
			format, w, h, size, err := ValidateAndNormalizeImageFile(context.Background(), pngPath, "bench.png", "image/png", NormalizeImageFileOptions{MaxPixels: 36_000_000})
			if err != nil {
				b.Fatalf("validate png: %v", err)
			}
			if format != "png" || w != dim || h != dim || size != int64(len(pngBytes)) {
				b.Fatalf("unexpected result %s %dx%d %d", format, w, h, size)
			}
		}
	})
	b.Run("jpeg", func(b *testing.B) {
		b.ReportAllocs()
		b.SetBytes(int64(len(jpegBytes)))
		for i := 0; i < b.N; i++ {
			format, w, h, size, err := ValidateAndNormalizeImageFile(context.Background(), jpegPath, "bench.jpg", "image/jpeg", NormalizeImageFileOptions{MaxPixels: 36_000_000})
			if err != nil {
				b.Fatalf("validate jpeg: %v", err)
			}
			if format != "jpeg" || w != dim || h != dim || size != int64(len(jpegBytes)) {
				b.Fatalf("unexpected result %s %dx%d %d", format, w, h, size)
			}
		}
	})
}
