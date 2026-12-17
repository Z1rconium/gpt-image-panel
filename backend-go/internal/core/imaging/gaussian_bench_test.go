package imaging

import (
	"testing"
)

func benchMask(w, h int) []byte {
	src := make([]byte, w*h)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			if (x/16+y/16)%2 == 0 {
				src[y*w+x] = 255
			}
		}
	}
	return src
}

// benchSolidMask produces a filled-circle mask whose adjacent rows repeat in
// long runs, so the blur's row dedup and group shortcut fire heavily. Note
// the 16px checkerboard (benchMask) already dedups too — 1920 of its 2048 rows
// equal their predecessor — but only in 16-row bands; the circle exercises
// much longer contiguous runs. benchRowInvertMask below is the opposite
// extreme where no two adjacent rows are ever equal.
func benchSolidMask(w, h int) []byte {
	src := make([]byte, w*h)
	cx, cy := float64(w)/2, float64(h)/2
	r := float64(min(w, h)) / 3
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			dx, dy := float64(x)-cx, float64(y)-cy
			if dx*dx+dy*dy <= r*r {
				src[y*w+x] = 255
			}
		}
	}
	return src
}

// benchRowInvertMask produces a checkerboard that inverts every row, so no
// two adjacent rows are equal and the blur's row dedup never fires: both
// passes fully convolve every row (plan §5 新增逐行反相棋盘格).
func benchRowInvertMask(w, h int) []byte {
	src := make([]byte, w*h)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			if (x/16+y)%2 == 0 {
				src[y*w+x] = 255
			}
		}
	}
	return src
}

// benchBandsMask produces long horizontal bands of constant rows (128 rows
// per band), giving the vertical pass long contiguous runs whose group
// shortcut copies whole output rows (plan §5 新增长水平色带).
func benchBandsMask(w, h int) []byte {
	src := make([]byte, w*h)
	for y := 0; y < h; y++ {
		v := byte((y/128)*37 + 11)
		for x := 0; x < w; x++ {
			src[y*w+x] = v
		}
	}
	return src
}

// All Gaussian benchmarks share the prefix BenchmarkGaussianBlurGray so the
// §5 measurement script selects exactly this matrix. Every benchmark calls
// b.ResetTimer() after input construction and statistics setup, so the timed
// loop covers the full wrapper path per iteration: kernel build, scratch
// borrow/return and the dst allocation or pool borrow/return. The C and
// pure-Go test binaries run this exact same file; only the wrapper entry
// behind gaussianBlurGray/gaussianBlurGrayInto differs between them.

func BenchmarkGaussianBlurGray(b *testing.B) {
	src := benchMask(2048, 2048)
	b.ReportAllocs()
	b.SetBytes(int64(len(src)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if out := gaussianBlurGray(src, 2048, 2048, 0.8); len(out) != len(src) {
			b.Fatal("bad length")
		}
	}
}

func BenchmarkGaussianBlurGraySolidMask(b *testing.B) {
	src := benchSolidMask(2048, 2048)
	b.ReportAllocs()
	b.SetBytes(int64(len(src)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if out := gaussianBlurGray(src, 2048, 2048, 0.8); len(out) != len(src) {
			b.Fatal("bad length")
		}
	}
}

// BenchmarkGaussianBlurGrayPooled mirrors the production pattern (chroma,
// paste-back): caller acquires the output buffer from the size-class pool and
// releases it after use, so the 4MB dst allocation disappears from the steady
// state.
func BenchmarkGaussianBlurGrayPooled(b *testing.B) {
	src := benchSolidMask(2048, 2048)
	b.ReportAllocs()
	b.SetBytes(int64(len(src)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		dst, pooled := acquirePooledBytes(len(src))
		gaussianBlurGrayInto(src, dst, 2048, 2048, 0.8)
		if len(dst) != len(src) {
			b.Fatal("bad length")
		}
		releasePooledBytes(dst, pooled)
	}
}

// The benchmarks below use acquirePooledBytesNoZero, matching the production
// hot paths: the blur writes every output byte, so the pool's zeroing pass is
// skipped. New scenarios from plan §5: row-invert (no duplicate rows, both
// passes fully convolve) at radii 0.8 and 8, and paste-back-style large
// kernels (radius 8) on the circle and on long horizontal bands.

func BenchmarkGaussianBlurGrayRowInvertPooled08(b *testing.B) {
	src := benchRowInvertMask(2048, 2048)
	b.ReportAllocs()
	b.SetBytes(int64(len(src)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		dst, pooled := acquirePooledBytesNoZero(len(src))
		gaussianBlurGrayInto(src, dst, 2048, 2048, 0.8)
		if len(dst) != len(src) {
			b.Fatal("bad length")
		}
		releasePooledBytes(dst, pooled)
	}
}

func BenchmarkGaussianBlurGrayRowInvertPooled8(b *testing.B) {
	src := benchRowInvertMask(2048, 2048)
	b.ReportAllocs()
	b.SetBytes(int64(len(src)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		dst, pooled := acquirePooledBytesNoZero(len(src))
		gaussianBlurGrayInto(src, dst, 2048, 2048, 8)
		if len(dst) != len(src) {
			b.Fatal("bad length")
		}
		releasePooledBytes(dst, pooled)
	}
}

func BenchmarkGaussianBlurGrayCirclePooled8(b *testing.B) {
	src := benchSolidMask(2048, 2048)
	b.ReportAllocs()
	b.SetBytes(int64(len(src)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		dst, pooled := acquirePooledBytesNoZero(len(src))
		gaussianBlurGrayInto(src, dst, 2048, 2048, 8)
		if len(dst) != len(src) {
			b.Fatal("bad length")
		}
		releasePooledBytes(dst, pooled)
	}
}

func BenchmarkGaussianBlurGrayBandsPooled8(b *testing.B) {
	src := benchBandsMask(2048, 2048)
	b.ReportAllocs()
	b.SetBytes(int64(len(src)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		dst, pooled := acquirePooledBytesNoZero(len(src))
		gaussianBlurGrayInto(src, dst, 2048, 2048, 8)
		if len(dst) != len(src) {
			b.Fatal("bad length")
		}
		releasePooledBytes(dst, pooled)
	}
}
