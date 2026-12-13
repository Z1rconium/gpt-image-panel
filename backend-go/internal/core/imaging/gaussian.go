package imaging

/*
#include <stddef.h>
#include <stdint.h>
#include <string.h>

// blur_gray accumulates in float32: the buffer is a 0..255 alpha mask, so
// single precision keeps far more headroom than the 8-bit output needs while
// halving the 2048^2 scratch footprint and the memory traffic of both passes.
//
// The horizontal pass writes into a ring of ring_rows = 2*radius+1 rows and
// runs `radius` rows ahead of the vertical pass, so only ~radius rows of
// float32 scratch stay live instead of a full height*width plane (16MB vs
// 400KB at 2048^2). Every row owns a valid ring slot: duplicate input rows
// copy the previous slot, fresh rows accumulate in place, so the vertical
// pass always reads row (y+k) % ring_rows whose next overwrite happens at
// iteration (y+k)+ring_rows > y. Slot values equal the full-plane layout, so
// results are bit-identical to the previous implementation.
static void blur_gray(const uint8_t *src, uint8_t *dst, float *ring, float *row,
		int *row_groups, int width, int height, const float *kernel, int radius, int ring_rows) {
	int previous_group = -1;
	for (int y = 0; y < height + radius; y++) {
		if (y < height) {
			const uint8_t *input = src + (size_t)y * width;
			float *out = ring + (size_t)(y % ring_rows) * width;
			if (y > 0 && memcmp(input, input - width, (size_t)width) == 0) {
				// Duplicate input row: copy the previous horizontal result
				// so this row's own slot stays valid for the vertical pass.
				row_groups[y] = row_groups[y - 1];
				memcpy(out, ring + (size_t)((y - 1) % ring_rows) * width, (size_t)width * sizeof(*out));
			} else {
				row_groups[y] = y;
				memset(out, 0, (size_t)width * sizeof(*out));
				for (int k = -radius; k <= radius; k++) {
					float weight = kernel[k + radius];
					int first = k < 0 ? -k : 0;
					int end = k > 0 ? width - k : width;
					if (first > width) first = width;
					if (end < 0) end = 0;
					for (int x = 0; x < first; x++) {
						out[x] += input[0] * weight;
					}
					for (int x = first; x < end; x++) {
						out[x] += input[x + k] * weight;
					}
					for (int x = end; x < width; x++) {
						out[x] += input[width - 1] * weight;
					}
				}
			}
		}
		int vy = y - radius;
		if (vy < 0) {
			continue;
		}
		uint8_t *out = dst + (size_t)vy * width;
		// row_groups only feeds the all-rows-identical shortcut below; the
		// comparisons never dereference the group-start slot, so stale group
		// indices are harmless.
		int first = row_groups[vy > radius ? vy - radius : 0];
		int last = row_groups[vy + radius < height ? vy + radius : height - 1];
		int group = first == last ? first : -1;
		if (group >= 0 && group == previous_group) {
			memcpy(out, out - width, (size_t)width);
			continue;
		}
		previous_group = group;
		memset(row, 0, (size_t)width * sizeof(*row));
		for (int k = -radius; k <= radius; k++) {
			int sy = vy + k;
			if (sy < 0) sy = 0;
			if (sy >= height) sy = height - 1;
			const float *input = ring + (size_t)(sy % ring_rows) * width;
			float weight = kernel[k + radius];
			for (int x = 0; x < width; x++) {
				row[x] += input[x] * weight;
			}
		}
		for (int x = 0; x < width; x++) {
			float value = row[x] + 0.5f;
			out[x] = value >= 255.0f ? 255 : (uint8_t)value;
		}
	}
}
*/
import "C"

import (
	"math"
	"sync"
	"unsafe"
)

const maxPooledGaussianScratchElems = 4 * 1024 * 1024

// gaussianScratchPool recycles the ring+row float32 scratch across calls; a
// 2048^2 blur needs ~205K floats (~800KB) instead of the previous 4M-float
// full-row plane.
var gaussianScratchPool sync.Pool

func acquireGaussianScratch(n int) ([]float32, bool) {
	if n > maxPooledGaussianScratchElems {
		return make([]float32, n), false
	}
	if pooled, ok := gaussianScratchPool.Get().(*[]float32); ok && pooled != nil && cap(*pooled) >= n {
		return (*pooled)[:n], true
	}
	return make([]float32, n), true
}

func gaussianBlurGray(src []byte, w, h int, radius float64) []byte {
	dst := make([]byte, len(src))
	gaussianBlurGrayInto(src, dst, w, h, radius)
	return dst
}

// gaussianBlurGrayInto blurs src into the caller-provided dst (len(dst) must
// equal len(src)), letting hot callers pool the output buffer.
func gaussianBlurGrayInto(src, dst []byte, w, h int, radius float64) {
	if radius <= 0 || len(src) == 0 {
		copy(dst, src)
		return
	}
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

	// P2-1: one ring of 2*kRadius+1 horizontal rows plus the vertical
	// accumulator row, so peak scratch drops from w*h to (2*kRadius+2)*w
	// floats while keeping coefficient order — and therefore output bits —
	// identical to the full-plane layout.
	ringRows := 2*kRadius + 1
	scratch, shouldPool := acquireGaussianScratch(ringRows*w + w)
	if shouldPool {
		defer func(buf []float32) {
			gaussianScratchPool.Put(&buf)
		}(scratch)
	}
	ring := scratch[:ringRows*w]
	row := scratch[ringRows*w:]
	rowGroups := make([]C.int, h)
	C.blur_gray(
		(*C.uint8_t)(unsafe.Pointer(&src[0])),
		(*C.uint8_t)(unsafe.Pointer(&dst[0])),
		(*C.float)(unsafe.Pointer(&ring[0])),
		(*C.float)(unsafe.Pointer(&row[0])),
		&rowGroups[0], C.int(w), C.int(h),
		(*C.float)(unsafe.Pointer(&kernel[0])),
		C.int(kRadius),
		C.int(ringRows),
	)
}
