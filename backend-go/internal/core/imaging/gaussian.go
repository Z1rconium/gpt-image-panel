package imaging

/*
#include <stddef.h>
#include <stdint.h>
#include <string.h>

static void blur_gray(const uint8_t *src, uint8_t *dst, double *horizontal, double *row,
		int *row_groups, int width, int height, const double *kernel, int radius) {
	for (int y = 0; y < height; y++) {
		const uint8_t *input = src + (size_t)y * width;
		if (y > 0 && memcmp(input, input - width, (size_t)width) == 0) {
			row_groups[y] = row_groups[y - 1];
			continue;
		}
		row_groups[y] = y;
		double *out = horizontal + (size_t)y * width;
		for (int k = -radius; k <= radius; k++) {
			double weight = kernel[k + radius];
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
	int previous_group = -1;
	for (int y = 0; y < height; y++) {
		uint8_t *out = dst + (size_t)y * width;
		int first = row_groups[y > radius ? y - radius : 0];
		int last = row_groups[y + radius < height ? y + radius : height - 1];
		int group = first == last ? first : -1;
		if (group >= 0 && group == previous_group) {
			memcpy(out, out - width, (size_t)width);
			continue;
		}
		previous_group = group;
		memset(row, 0, (size_t)width * sizeof(*row));
		for (int k = -radius; k <= radius; k++) {
			int sy = y + k;
			if (sy < 0) sy = 0;
			if (sy >= height) sy = height - 1;
			const double *input = horizontal + (size_t)row_groups[sy] * width;
			double weight = kernel[k + radius];
			for (int x = 0; x < width; x++) {
				row[x] += input[x] * weight;
			}
		}
		for (int x = 0; x < width; x++) {
			double value = row[x] + 0.5;
			out[x] = value >= 255.0 ? 255 : (uint8_t)value;
		}
	}
}
*/
import "C"

import (
	"math"
	"unsafe"
)

func gaussianBlurGray(src []byte, w, h int, radius float64) []byte {
	dst := make([]byte, len(src))
	if radius <= 0 || len(src) == 0 {
		copy(dst, src)
		return dst
	}
	kRadius := max(1, int(math.Ceil(radius*3)))
	kernel := make([]float64, 2*kRadius+1)
	var sum float64
	inv2s2 := 1 / (2 * radius * radius)
	for i := -kRadius; i <= kRadius; i++ {
		weight := math.Exp(-float64(i*i) * inv2s2)
		kernel[i+kRadius] = weight
		sum += weight
	}
	for i := range kernel {
		kernel[i] /= sum
	}

	// Accumulate each coefficient across contiguous rows so the compiler can
	// vectorize both passes. Keep the coefficient order and clamp at both edges.
	horizontal := make([]float64, len(src))
	row := make([]float64, w)
	rowGroups := make([]C.int, h)
	C.blur_gray(
		(*C.uint8_t)(unsafe.Pointer(&src[0])),
		(*C.uint8_t)(unsafe.Pointer(&dst[0])),
		(*C.double)(unsafe.Pointer(&horizontal[0])),
		(*C.double)(unsafe.Pointer(&row[0])),
		&rowGroups[0], C.int(w), C.int(h),
		(*C.double)(unsafe.Pointer(&kernel[0])),
		C.int(kRadius),
	)
	return dst
}
