package imaging

import (
	"math"
	"math/rand"
	"testing"
)

// referenceBlurGray re-implements the blur's documented math in pure Go with
// the same float32 accumulation order as the C kernel, so the ring-buffer
// rewrite can be compared bit-for-bit (P2-1: 逐像素对照边界与舍入).
func referenceBlurGray(src []byte, w, h int, radius float64) []byte {
	kRadius := max(1, int(math.Ceil(radius*3)))
	kernel := make([]float32, 2*kRadius+1)
	var sum float64
	inv2s2 := 1 / (2 * radius * radius)
	for i := -kRadius; i <= kRadius; i++ {
		weight := math.Exp(-float64(i*i) * inv2s2)
		kernel[i+kRadius] = float32(weight)
		sum += weight
	}
	for i := range kernel {
		kernel[i] = float32(float64(kernel[i]) / sum)
	}

	horizontal := make([]float32, w*h)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			var acc float32
			for k := -kRadius; k <= kRadius; k++ {
				sx := x + k
				if sx < 0 {
					sx = 0
				}
				if sx >= w {
					sx = w - 1
				}
				acc += float32(src[y*w+sx]) * kernel[k+kRadius]
			}
			horizontal[y*w+x] = acc
		}
	}
	dst := make([]byte, w*h)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			var acc float32
			for k := -kRadius; k <= kRadius; k++ {
				sy := y + k
				if sy < 0 {
					sy = 0
				}
				if sy >= h {
					sy = h - 1
				}
				acc += horizontal[sy*w+x] * kernel[k+kRadius]
			}
			value := acc + 0.5
			if value >= 255.0 {
				dst[y*w+x] = 255
			} else {
				dst[y*w+x] = byte(value)
			}
		}
	}
	return dst
}

func TestGaussianBlurRingMatchesReference(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		w, h   int
		radius float64
		fill   func(x, y int) byte
	}{
		{"tiny", 3, 2, 0.8, func(x, y int) byte { return byte((x*7 + y*13) % 256) }},
		{"single_row", 17, 1, 1.5, func(x, y int) byte { return byte(x * 15) }},
		{"single_col", 1, 17, 1.5, func(x, y int) byte { return byte(y * 15) }},
		{"radius_exceeds_height", 8, 3, 4.0, func(x, y int) byte { return byte(x*31 + y*3) }},
		{"flat_mask_runs", 64, 64, 1.2, func(x, y int) byte {
			if y < 10 {
				return 0
			}
			if y < 40 {
				return 255
			}
			return 0
		}},
		{"solid", 32, 32, 2.5, func(x, y int) byte { return 255 }},
		{"checker", 32, 32, 0.8, func(x, y int) byte {
			if (x/4+y/4)%2 == 0 {
				return 255
			}
			return 0
		}},
		{"random", 53, 37, 2.0, nil},
		{"wide", 129, 5, 1.0, nil},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			src := make([]byte, tc.w*tc.h)
			if tc.fill != nil {
				for y := 0; y < tc.h; y++ {
					for x := 0; x < tc.w; x++ {
						src[y*tc.w+x] = tc.fill(x, y)
					}
				}
			} else {
				rng := rand.New(rand.NewSource(42))
				for i := range src {
					src[i] = byte(rng.Intn(256))
				}
			}
			got := gaussianBlurGray(src, tc.w, tc.h, tc.radius)
			want := referenceBlurGray(src, tc.w, tc.h, tc.radius)
			for i := range want {
				if got[i] != want[i] {
					t.Fatalf("pixel %d (x=%d y=%d): got %d want %d",
						i, i%tc.w, i/tc.w, got[i], want[i])
				}
			}
		})
	}
}

// TestGaussianBlurReuseAcrossShapes guards the pooled ring against shape
// carry-over: a small blur followed by a large one must not read stale pooled
// rows, and vice versa.
func TestGaussianBlurReuseAcrossShapes(t *testing.T) {
	t.Parallel()
	rng := rand.New(rand.NewSource(7))

	for _, shape := range [][3]float64{{64, 48, 1.2}, {17, 129, 2.0}, {64, 48, 1.2}, {5, 5, 0.5}} {
		w, h := int(shape[0]), int(shape[1])
		radius := shape[2]
		src := make([]byte, w*h)
		for i := range src {
			src[i] = byte(rng.Intn(256))
		}
		got := gaussianBlurGray(src, w, h, radius)
		want := referenceBlurGray(src, w, h, radius)
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("shape %dx%d r=%.1f pixel %d: got %d want %d", w, h, radius, i, got[i], want[i])
			}
		}
	}
}
