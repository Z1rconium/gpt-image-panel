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

// referenceBlurGrayExplicit is the diagnostic variant from plan §3.4: every
// product is rounded to float32 by an explicit conversion before the
// accumulation, which blocks FMA fusion per the Go spec. It computes the
// kernel independently, like referenceBlurGray. Differences between this and
// the production entry localize fuse-related divergence.
func referenceBlurGrayExplicit(src []byte, w, h int, radius float64) []byte {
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
				acc += float32(float32(src[y*w+sx]) * kernel[k+kRadius])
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
				acc += float32(horizontal[sy*w+x] * kernel[k+kRadius])
			}
			value := acc + float32(0.5)
			if value >= 255 {
				dst[y*w+x] = 255
			} else {
				dst[y*w+x] = byte(value)
			}
		}
	}
	return dst
}

// ringBlurCase is one of the nine shared blur inputs. fill paints the input
// when non-nil; otherwise the input is drawn from math/rand with seed.
type ringBlurCase struct {
	name   string
	w, h   int
	radius float64
	fill   func(x, y int) byte
	seed   int64
}

// ringBlurCases returns the nine canonical blur inputs shared by the ring
// test and the pure-Go coexistence tests (plan §4 并存).
func ringBlurCases() []ringBlurCase {
	return []ringBlurCase{
		{"tiny", 3, 2, 0.8, func(x, y int) byte { return byte((x*7 + y*13) % 256) }, 0},
		{"single_row", 17, 1, 1.5, func(x, y int) byte { return byte(x * 15) }, 0},
		{"single_col", 1, 17, 1.5, func(x, y int) byte { return byte(y * 15) }, 0},
		{"radius_exceeds_height", 8, 3, 4.0, func(x, y int) byte { return byte(x*31 + y*3) }, 0},
		{"flat_mask_runs", 64, 64, 1.2, func(x, y int) byte {
			if y < 10 {
				return 0
			}
			if y < 40 {
				return 255
			}
			return 0
		}, 0},
		{"solid", 32, 32, 2.5, func(x, y int) byte { return 255 }, 0},
		{"checker", 32, 32, 0.8, func(x, y int) byte {
			if (x/4+y/4)%2 == 0 {
				return 255
			}
			return 0
		}, 0},
		{"random", 53, 37, 2.0, nil, 42},
		{"wide", 129, 5, 1.0, nil, 42},
	}
}

// ringBlurInput builds the deterministic input for a ringBlurCase.
func ringBlurInput(tc ringBlurCase) []byte {
	src := make([]byte, tc.w*tc.h)
	if tc.fill != nil {
		for y := 0; y < tc.h; y++ {
			for x := 0; x < tc.w; x++ {
				src[y*tc.w+x] = tc.fill(x, y)
			}
		}
	} else {
		rng := rand.New(rand.NewSource(tc.seed))
		for i := range src {
			src[i] = byte(rng.Intn(256))
		}
	}
	return src
}

func TestGaussianBlurRingMatchesReference(t *testing.T) {
	t.Parallel()

	for _, tc := range ringBlurCases() {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			src := ringBlurInput(tc)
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
