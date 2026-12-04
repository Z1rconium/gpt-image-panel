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
