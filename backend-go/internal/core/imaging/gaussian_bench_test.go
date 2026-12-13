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

// benchSolidMask produces a filled-circle mask where adjacent rows repeat, so
// the blur's memcmp row dedup actually fires (the 16px checkerboard above
// never hits it and understates the optimization).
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

func BenchmarkGaussianBlurGray(b *testing.B) {
	src := benchMask(2048, 2048)
	b.ReportAllocs()
	b.SetBytes(int64(len(src)))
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
	for i := 0; i < b.N; i++ {
		dst, pooled := acquirePooledBytes(len(src))
		gaussianBlurGrayInto(src, dst, 2048, 2048, 0.8)
		if len(dst) != len(src) {
			b.Fatal("bad length")
		}
		releasePooledBytes(dst, pooled)
	}
}
