#ifndef IMG_THUMB_FAST_H
#define IMG_THUMB_FAST_H

#include <stddef.h>
#include <stdint.h>

#define THUMB_FAST_OK 0
#define THUMB_FAST_FALLBACK 1
#define THUMB_FAST_BOMB -2

// img_thumb_fast_render attempts a fast decode+resize+WebP encode for common PNG/JPEG/WebP inputs.
// On THUMB_FAST_OK, *out_buf is allocated via g_malloc and must be freed with g_free.
// Returns THUMB_FAST_FALLBACK when the input requires full libvips handling (ICC, 16-bit, CMYK, animation, etc.).
int img_thumb_fast_render(
	const void *buf, size_t len,
	int max_side, int64_t max_pixels,
	void **out_buf, size_t *out_len,
	int *out_w, int *out_h, int *out_has_alpha
);

#endif
