#include "thumb_fast.h"

#include <glib.h>
#include <stdio.h>
#include <jpeglib.h>
#include <math.h>
#include <png.h>
#include <setjmp.h>
#include <stdint.h>
#include <stdlib.h>
#include <string.h>
#include <webp/decode.h>
#include <webp/encode.h>

#ifndef M_PI
#define M_PI 3.14159265358979323846
#endif

static uint32_t read_be32(const uint8_t *p) {
	return ((uint32_t)p[0] << 24) | ((uint32_t)p[1] << 16) | ((uint32_t)p[2] << 8) | (uint32_t)p[3];
}

static uint16_t read_u16(const uint8_t *p, int little_endian) {
	if (little_endian) {
		return (uint16_t)p[0] | ((uint16_t)p[1] << 8);
	}
	return ((uint16_t)p[0] << 8) | (uint16_t)p[1];
}

static uint32_t read_u32(const uint8_t *p, int little_endian) {
	if (little_endian) {
		return (uint32_t)p[0] | ((uint32_t)p[1] << 8) | ((uint32_t)p[2] << 16) | ((uint32_t)p[3] << 24);
	}
	return ((uint32_t)p[0] << 24) | ((uint32_t)p[1] << 16) | ((uint32_t)p[2] << 8) | (uint32_t)p[3];
}

static int compute_target_dims(int w, int h, int max_side, int *dw, int *dh) {
	if (max_side <= 0 || (w <= max_side && h <= max_side)) {
		*dw = w;
		*dh = h;
		return 0;
	}
	int max_dim = w > h ? w : h;
	double scale = (double)max_side / (double)max_dim;
	int tw = (int)llround((double)w * scale);
	int th = (int)llround((double)h * scale);
	if (tw < 1) tw = 1;
	if (th < 1) th = 1;
	*dw = tw;
	*dh = th;
	return 1;
}

static inline uint8_t mul_div255(uint32_t v, uint32_t a) {
	uint32_t t = v * a + 128U;
	return (uint8_t)((t + (t >> 8)) >> 8);
}

static int strip_opaque_alpha_inplace(uint8_t *pix, int w, int h) {
	size_t n = (size_t)w * (size_t)h;
	for (size_t i = 0; i < n; i++) {
		if (pix[i * 4 + 3] < 255) {
			return 0;
		}
	}
	for (size_t i = 0; i < n; i++) {
		pix[i * 3 + 0] = pix[i * 4 + 0];
		pix[i * 3 + 1] = pix[i * 4 + 1];
		pix[i * 3 + 2] = pix[i * 4 + 2];
	}
	return 1;
}

static void premultiply_rgba_inplace(uint8_t *pix, size_t n) {
	for (size_t i = 0; i < n; i++) {
		uint32_t a = pix[i * 4 + 3];
		if (a == 255) {
			continue;
		}
		if (a == 0) {
			pix[i * 4 + 0] = 0;
			pix[i * 4 + 1] = 0;
			pix[i * 4 + 2] = 0;
			continue;
		}
		pix[i * 4 + 0] = mul_div255(pix[i * 4 + 0], a);
		pix[i * 4 + 1] = mul_div255(pix[i * 4 + 1], a);
		pix[i * 4 + 2] = mul_div255(pix[i * 4 + 2], a);
	}
}

static void unpremultiply_rgba_inplace(uint8_t *pix, size_t n) {
	for (size_t i = 0; i < n; i++) {
		uint32_t a = pix[i * 4 + 3];
		if (a == 255 || a == 0) {
			continue;
		}
		uint32_t r = ((uint32_t)pix[i * 4 + 0] * 255U + (a >> 1)) / a;
		uint32_t g = ((uint32_t)pix[i * 4 + 1] * 255U + (a >> 1)) / a;
		uint32_t b = ((uint32_t)pix[i * 4 + 2] * 255U + (a >> 1)) / a;
		pix[i * 4 + 0] = (uint8_t)(r > 255U ? 255U : r);
		pix[i * 4 + 1] = (uint8_t)(g > 255U ? 255U : g);
		pix[i * 4 + 2] = (uint8_t)(b > 255U ? 255U : b);
	}
}

static uint8_t *box_shrink_2x(const uint8_t *src, int sw, int sh, int ch, int *ow, int *oh) {
	int dw = sw / 2;
	int dh = sh / 2;
	if (dw <= 0 || dh <= 0) {
		return NULL;
	}
	uint8_t *dst = (uint8_t *)malloc((size_t)dw * (size_t)dh * (size_t)ch);
	if (!dst) {
		return NULL;
	}
	size_t sstride = (size_t)sw * (size_t)ch;
	if (ch == 3) {
		for (int y = 0; y < dh; y++) {
			const uint8_t *r0 = src + (size_t)(y * 2) * sstride;
			const uint8_t *r1 = r0 + sstride;
			uint8_t *d = dst + (size_t)y * (size_t)dw * 3;
			for (int x = 0; x < dw; x++) {
				int sx = x * 6;
				d[x * 3 + 0] = (uint8_t)((r0[sx + 0] + r0[sx + 3] + r1[sx + 0] + r1[sx + 3] + 2) >> 2);
				d[x * 3 + 1] = (uint8_t)((r0[sx + 1] + r0[sx + 4] + r1[sx + 1] + r1[sx + 4] + 2) >> 2);
				d[x * 3 + 2] = (uint8_t)((r0[sx + 2] + r0[sx + 5] + r1[sx + 2] + r1[sx + 5] + 2) >> 2);
			}
		}
	} else {
		for (int y = 0; y < dh; y++) {
			const uint8_t *r0 = src + (size_t)(y * 2) * sstride;
			const uint8_t *r1 = r0 + sstride;
			uint8_t *d = dst + (size_t)y * (size_t)dw * 4;
			for (int x = 0; x < dw; x++) {
				int sx = x * 8;
				d[x * 4 + 0] = (uint8_t)((r0[sx + 0] + r0[sx + 4] + r1[sx + 0] + r1[sx + 4] + 2) >> 2);
				d[x * 4 + 1] = (uint8_t)((r0[sx + 1] + r0[sx + 5] + r1[sx + 1] + r1[sx + 5] + 2) >> 2);
				d[x * 4 + 2] = (uint8_t)((r0[sx + 2] + r0[sx + 6] + r1[sx + 2] + r1[sx + 6] + 2) >> 2);
				d[x * 4 + 3] = (uint8_t)((r0[sx + 3] + r0[sx + 7] + r1[sx + 3] + r1[sx + 7] + 2) >> 2);
			}
		}
	}
	*ow = dw;
	*oh = dh;
	return dst;
}

static double lanczos3_weight(double x) {
	if (x < 0.0) x = -x;
	if (x == 0.0) return 1.0;
	if (x >= 3.0) return 0.0;
	double px = M_PI * x;
	return (sin(px) / px) * (sin(px / 3.0) / (px / 3.0));
}

typedef struct {
	int start;
	int len;
	int16_t *weights;
} TapRow16;

static TapRow16 *build_taps16(int src_n, int dst_n, int16_t **out_pool) {
	double scale = (double)src_n / (double)dst_n;
	double filterscale = scale < 1.0 ? 1.0 : scale;
	double support = 3.0 * filterscale;
	int ksize = (int)ceil(support) * 2 + 1;
	TapRow16 *rows = (TapRow16 *)malloc((size_t)dst_n * sizeof(TapRow16));
	int16_t *pool = (int16_t *)malloc((size_t)dst_n * (size_t)ksize * sizeof(int16_t));
	double *tmp = (double *)malloc((size_t)ksize * sizeof(double));
	if (!rows || !pool || !tmp) {
		free(rows);
		free(pool);
		free(tmp);
		*out_pool = NULL;
		return NULL;
	}
	*out_pool = pool;

	for (int i = 0; i < dst_n; i++) {
		double center = ((double)i + 0.5) * scale;
		int xmin = (int)(center - support + 0.5);
		if (xmin < 0) xmin = 0;
		int xmax = (int)(center + support + 0.5);
		if (xmax > src_n) xmax = src_n;
		int len = xmax - xmin;
		if (len <= 0) {
			xmin = 0;
			len = 1;
		}
		double ww = 0.0;
		for (int x = 0; x < len; x++) {
			double w = lanczos3_weight((((double)(xmin + x) + 0.5) - center) / filterscale);
			tmp[x] = w;
			ww += w;
		}
		int16_t *wout = pool + (size_t)i * (size_t)ksize;
		if (ww == 0.0) {
			wout[0] = 16384;
			for (int x = 1; x < len; x++) wout[x] = 0;
		} else {
			for (int x = 0; x < len; x++) {
				wout[x] = (int16_t)llround((tmp[x] / ww) * 16384.0);
			}
		}
		rows[i].start = xmin;
		rows[i].len = len;
		rows[i].weights = wout;
	}
	free(tmp);
	return rows;
}

static inline uint8_t clamp14(int32_t v) {
	v = (v + 8192) >> 14;
	if (v < 0) return 0;
	if (v > 255) return 255;
	return (uint8_t)v;
}

static int resize_lanczos3_fast(const uint8_t *src, int sw, int sh, int ch, uint8_t *dst, int dw, int dh) {
	uint8_t *shrunk = NULL;
	while (sw >= dw * 4 && sh >= dh * 4) {
		int nw = 0, nh = 0;
		uint8_t *next = box_shrink_2x(src, sw, sh, ch, &nw, &nh);
		if (!next) {
			free(shrunk);
			return -1;
		}
		free(shrunk);
		shrunk = next;
		src = shrunk;
		sw = nw;
		sh = nh;
	}

	int16_t *px_pool = NULL, *py_pool = NULL;
	TapRow16 *tx = build_taps16(sw, dw, &px_pool);
	TapRow16 *ty = build_taps16(sh, dh, &py_pool);
	uint8_t *tmp = (uint8_t *)malloc((size_t)sh * (size_t)dw * (size_t)ch);
	int row_bytes = dw * ch;
	int32_t *acc_row = (int32_t *)malloc((size_t)row_bytes * sizeof(int32_t));
	if (!tx || !ty || !tmp || !acc_row) {
		free(acc_row);
		free(tmp);
		free(px_pool);
		free(py_pool);
		free(tx);
		free(ty);
		free(shrunk);
		return -1;
	}

	if (ch == 3) {
		for (int y = 0; y < sh; y++) {
			const uint8_t *srow = src + (size_t)y * (size_t)sw * 3;
			uint8_t *drow = tmp + (size_t)y * (size_t)dw * 3;
			for (int x = 0; x < dw; x++) {
				int start = tx[x].start;
				int len = tx[x].len;
				const int16_t *w = tx[x].weights;
				int32_t r = 0, g = 0, b = 0;
				const uint8_t *sp = srow + (size_t)start * 3;
				for (int k = 0; k < len; k++) {
					int32_t wk = w[k];
					r += sp[k * 3 + 0] * wk;
					g += sp[k * 3 + 1] * wk;
					b += sp[k * 3 + 2] * wk;
				}
				drow[x * 3 + 0] = clamp14(r);
				drow[x * 3 + 1] = clamp14(g);
				drow[x * 3 + 2] = clamp14(b);
			}
		}
	} else {
		for (int y = 0; y < sh; y++) {
			const uint8_t *srow = src + (size_t)y * (size_t)sw * 4;
			uint8_t *drow = tmp + (size_t)y * (size_t)dw * 4;
			for (int x = 0; x < dw; x++) {
				int start = tx[x].start;
				int len = tx[x].len;
				const int16_t *w = tx[x].weights;
				int32_t r = 0, g = 0, b = 0, a = 0;
				const uint8_t *sp = srow + (size_t)start * 4;
				for (int k = 0; k < len; k++) {
					int32_t wk = w[k];
					r += sp[k * 4 + 0] * wk;
					g += sp[k * 4 + 1] * wk;
					b += sp[k * 4 + 2] * wk;
					a += sp[k * 4 + 3] * wk;
				}
				drow[x * 4 + 0] = clamp14(r);
				drow[x * 4 + 1] = clamp14(g);
				drow[x * 4 + 2] = clamp14(b);
				drow[x * 4 + 3] = clamp14(a);
			}
		}
	}

	for (int y = 0; y < dh; y++) {
		int start = ty[y].start;
		int len = ty[y].len;
		const int16_t *w = ty[y].weights;
		memset(acc_row, 0, (size_t)row_bytes * sizeof(int32_t));
		for (int k = 0; k < len; k++) {
			int32_t wk = w[k];
			const uint8_t *srow = tmp + (size_t)(start + k) * (size_t)row_bytes;
			for (int x = 0; x < row_bytes; x++) {
				acc_row[x] += (int32_t)srow[x] * wk;
			}
		}
		uint8_t *drow = dst + (size_t)y * (size_t)row_bytes;
		for (int x = 0; x < row_bytes; x++) {
			drow[x] = clamp14(acc_row[x]);
		}
	}

	free(acc_row);
	free(tmp);
	free(px_pool);
	free(py_pool);
	free(tx);
	free(ty);
	free(shrunk);
	return 0;
}

static int apply_exif_orientation(const uint8_t *src, int w, int h, int ch, int orient, uint8_t **out_pix, int *out_w, int *out_h) {
	if (orient <= 1 || orient > 8) {
		*out_pix = NULL;
		*out_w = w;
		*out_h = h;
		return 0;
	}
	int dw = (orient >= 5) ? h : w;
	int dh = (orient >= 5) ? w : h;
	uint8_t *dst = (uint8_t *)malloc((size_t)dw * (size_t)dh * (size_t)ch);
	if (!dst) {
		return -1;
	}
	/* One loop per orientation: the switch used to sit in the innermost
	   loop and dominated transform time on large inputs. */
	const size_t row_bytes = (size_t)dw * (size_t)ch;
	switch (orient) {
	case 2: /* flip horizontal */
		for (int dy = 0; dy < dh; dy++) {
			const uint8_t *sp = src + (size_t)dy * (size_t)w * (size_t)ch;
			uint8_t *dp = dst + (size_t)dy * row_bytes;
			for (int dx = 0; dx < dw; dx++) {
				memcpy(dp + (size_t)dx * (size_t)ch,
				       sp + (size_t)(w - 1 - dx) * (size_t)ch, (size_t)ch);
			}
		}
		break;
	case 3: /* rotate 180 */
		for (int dy = 0; dy < dh; dy++) {
			const uint8_t *sp = src + (size_t)(h - 1 - dy) * (size_t)w * (size_t)ch;
			uint8_t *dp = dst + (size_t)dy * row_bytes;
			for (int dx = 0; dx < dw; dx++) {
				memcpy(dp + (size_t)dx * (size_t)ch,
				       sp + (size_t)(w - 1 - dx) * (size_t)ch, (size_t)ch);
			}
		}
		break;
	case 4: /* flip vertical: whole-row copies */
		for (int dy = 0; dy < dh; dy++) {
			memcpy(dst + (size_t)dy * row_bytes,
			       src + (size_t)(h - 1 - dy) * (size_t)w * (size_t)ch, row_bytes);
		}
		break;
	case 5: /* transpose */
		for (int dy = 0; dy < dh; dy++) {
			uint8_t *dp = dst + (size_t)dy * row_bytes;
			for (int dx = 0; dx < dw; dx++) {
				memcpy(dp + (size_t)dx * (size_t)ch,
				       src + ((size_t)dx * (size_t)w + (size_t)dy) * (size_t)ch, (size_t)ch);
			}
		}
		break;
	case 6: /* rotate 90 CW */
		for (int dy = 0; dy < dh; dy++) {
			uint8_t *dp = dst + (size_t)dy * row_bytes;
			for (int dx = 0; dx < dw; dx++) {
				memcpy(dp + (size_t)dx * (size_t)ch,
				       src + ((size_t)(h - 1 - dx) * (size_t)w + (size_t)dy) * (size_t)ch, (size_t)ch);
			}
		}
		break;
	case 7: /* transpose + flip both axes */
		for (int dy = 0; dy < dh; dy++) {
			uint8_t *dp = dst + (size_t)dy * row_bytes;
			for (int dx = 0; dx < dw; dx++) {
				memcpy(dp + (size_t)dx * (size_t)ch,
				       src + ((size_t)(h - 1 - dx) * (size_t)w + (size_t)(w - 1 - dy)) * (size_t)ch, (size_t)ch);
			}
		}
		break;
	case 8: /* rotate 270 */
		for (int dy = 0; dy < dh; dy++) {
			uint8_t *dp = dst + (size_t)dy * row_bytes;
			for (int dx = 0; dx < dw; dx++) {
				memcpy(dp + (size_t)dx * (size_t)ch,
				       src + ((size_t)dx * (size_t)w + (size_t)(w - 1 - dy)) * (size_t)ch, (size_t)ch);
			}
		}
		break;
	}
	*out_pix = dst;
	*out_w = dw;
	*out_h = dh;
	return 0;
}

/* Growing glib-owned output buffer; the encoder writes straight into it so
   the final full-output copy disappears. */
typedef struct {
	uint8_t *buf;
	size_t len;
	size_t cap;
} GWebPWriter;

static int gwebp_write(const uint8_t *data, size_t data_size, const WebPPicture *pic) {
	GWebPWriter *w = (GWebPWriter *)pic->custom_ptr;
	if (w->len + data_size > w->cap) {
		size_t ncap = w->cap ? w->cap : 65536;
		while (ncap < w->len + data_size) {
			ncap *= 2;
		}
		uint8_t *nb = (uint8_t *)g_realloc(w->buf, ncap);
		if (!nb) {
			return 0;
		}
		w->buf = nb;
		w->cap = ncap;
	}
	memcpy(w->buf + w->len, data, data_size);
	w->len += data_size;
	return 1;
}

static int encode_webp_galloc(const uint8_t *pix, int w, int h, int ch, void **out_buf, size_t *out_len) {
	WebPConfig cfg;
	if (!WebPConfigInit(&cfg)) {
		return -1;
	}
	cfg.quality = 82.0f;
	cfg.method = 4;

	WebPPicture pic;
	if (!WebPPictureInit(&pic)) {
		return -1;
	}
	pic.width = w;
	pic.height = h;

	GWebPWriter wrt;
	wrt.buf = NULL;
	wrt.len = 0;
	wrt.cap = 0;
	pic.writer = gwebp_write;
	pic.custom_ptr = &wrt;

	int ok = 0;
	if (ch == 4) {
		ok = WebPPictureImportRGBA(&pic, pix, w * 4);
	} else {
		ok = WebPPictureImportRGB(&pic, pix, w * 3);
	}
	if (!ok || !WebPEncode(&cfg, &pic)) {
		g_free(wrt.buf);
		WebPPictureFree(&pic);
		return -1;
	}
	WebPPictureFree(&pic);

	*out_buf = wrt.buf;
	*out_len = wrt.len;
	return 0;
}

// ---------------- PNG Fast-Path ----------------

typedef struct {
	const uint8_t *data;
	size_t size;
	size_t offset;
} PngMemReader;

static void png_read_mem_cb(png_structp png_ptr, png_bytep out, png_size_t len) {
	PngMemReader *r = (PngMemReader *)png_get_io_ptr(png_ptr);
	if (r == NULL || len > r->size - r->offset) {
		png_error(png_ptr, "unexpected EOF");
		return;
	}
	memcpy(out, r->data + r->offset, len);
	r->offset += len;
}

static void png_silent_warn_cb(png_structp png_ptr, png_const_charp msg) {
	(void)png_ptr;
	(void)msg;
}

typedef struct {
	png_structp png;
	png_infop info;
	uint8_t *raw;
	png_bytep *rows;
	uint8_t *resized;
} PngDecodeState;

static void cleanup_png_state(PngDecodeState *st) {
	if (st->png != NULL) {
		png_destroy_read_struct(&st->png, st->info != NULL ? &st->info : NULL, NULL);
	}
	free(st->rows);
	free(st->raw);
	free(st->resized);
	memset(st, 0, sizeof(*st));
}

// ---------------- PNG streaming downscale helpers ----------------
// Separable variants of the fast resizer so PNG rows can be downscaled
// horizontally the moment they are decoded, without materializing the
// full-resolution pixel plane (an 8K PNG used to peak ~132MB here).

static void box_shrink_row_2x_inplace(uint8_t *row, int sw, int ch) {
	int dw = sw / 2;
	if (ch == 3) {
		for (int x = 0; x < dw; x++) {
			int sx = x * 6;
			row[x * 3 + 0] = (uint8_t)((row[sx + 0] + row[sx + 3] + 1) >> 1);
			row[x * 3 + 1] = (uint8_t)((row[sx + 1] + row[sx + 4] + 1) >> 1);
			row[x * 3 + 2] = (uint8_t)((row[sx + 2] + row[sx + 5] + 1) >> 1);
		}
	} else {
		for (int x = 0; x < dw; x++) {
			int sx = x * 8;
			row[x * 4 + 0] = (uint8_t)((row[sx + 0] + row[sx + 4] + 1) >> 1);
			row[x * 4 + 1] = (uint8_t)((row[sx + 1] + row[sx + 5] + 1) >> 1);
			row[x * 4 + 2] = (uint8_t)((row[sx + 2] + row[sx + 6] + 1) >> 1);
			row[x * 4 + 3] = (uint8_t)((row[sx + 3] + row[sx + 7] + 1) >> 1);
		}
	}
}

static void resize_row_lanczos3_h(const uint8_t *srow, int sw, int dw, int ch, const TapRow16 *tx, uint8_t *drow) {
	if (ch == 3) {
		for (int x = 0; x < dw; x++) {
			int start = tx[x].start;
			int len = tx[x].len;
			const int16_t *w = tx[x].weights;
			int32_t r = 0, g = 0, b = 0;
			const uint8_t *sp = srow + (size_t)start * 3;
			for (int k = 0; k < len; k++) {
				int32_t wk = w[k];
				r += sp[k * 3 + 0] * wk;
				g += sp[k * 3 + 1] * wk;
				b += sp[k * 3 + 2] * wk;
			}
			drow[x * 3 + 0] = clamp14(r);
			drow[x * 3 + 1] = clamp14(g);
			drow[x * 3 + 2] = clamp14(b);
		}
	} else {
		for (int x = 0; x < dw; x++) {
			int start = tx[x].start;
			int len = tx[x].len;
			const int16_t *w = tx[x].weights;
			int32_t r = 0, g = 0, b = 0, a = 0;
			const uint8_t *sp = srow + (size_t)start * 4;
			for (int k = 0; k < len; k++) {
				int32_t wk = w[k];
				r += sp[k * 4 + 0] * wk;
				g += sp[k * 4 + 1] * wk;
				b += sp[k * 4 + 2] * wk;
				a += sp[k * 4 + 3] * wk;
			}
			drow[x * 4 + 0] = clamp14(r);
			drow[x * 4 + 1] = clamp14(g);
			drow[x * 4 + 2] = clamp14(b);
			drow[x * 4 + 3] = clamp14(a);
		}
	}
	(void)sw;
}

// Halves the row count of a dw-wide buffer in place (upper half of the rows
// becomes garbage; the caller continues with height/2).
static void box_shrink_rows_2x_inplace(uint8_t *buf, int sh, int dw, int ch) {
	int dh = sh / 2;
	size_t stride = (size_t)dw * (size_t)ch;
	for (int y = 0; y < dh; y++) {
		const uint8_t *r0 = buf + (size_t)(y * 2) * stride;
		const uint8_t *r1 = r0 + stride;
		uint8_t *out = buf + (size_t)y * stride;
		for (size_t x = 0; x < stride; x++) {
			out[x] = (uint8_t)((r0[x] + r1[x] + 1) >> 1);
		}
	}
}

// Vertical-only Lanczos pass from a dw-wide intermediate of sh rows into dst.
static int resize_lanczos3_v(const uint8_t *mid, int sh, int dw, int dh, int ch, uint8_t *dst) {
	int16_t *py_pool = NULL;
	TapRow16 *ty = build_taps16(sh, dh, &py_pool);
	int row_bytes = dw * ch;
	int32_t *acc_row = (int32_t *)malloc((size_t)row_bytes * sizeof(int32_t));
	if (!ty || !acc_row) {
		free(acc_row);
		free(py_pool);
		free(ty);
		return -1;
	}
	for (int y = 0; y < dh; y++) {
		int start = ty[y].start;
		int len = ty[y].len;
		const int16_t *w = ty[y].weights;
		memset(acc_row, 0, (size_t)row_bytes * sizeof(int32_t));
		for (int k = 0; k < len; k++) {
			int32_t wk = w[k];
			const uint8_t *srow = mid + (size_t)(start + k) * (size_t)row_bytes;
			for (int x = 0; x < row_bytes; x++) {
				acc_row[x] += (int32_t)srow[x] * wk;
			}
		}
		uint8_t *drow = dst + (size_t)y * (size_t)row_bytes;
		for (int x = 0; x < row_bytes; x++) {
			drow[x] = clamp14(acc_row[x]);
		}
	}
	free(acc_row);
	free(py_pool);
	free(ty);
	return 0;
}

static int try_thumb_png(
	const uint8_t *buf, size_t len,
	int max_side, int64_t max_pixels,
	void **out_buf, size_t *out_len,
	int *out_w, int *out_h, int *out_has_alpha
) {
	if (len < 33 || memcmp(buf, "\x89PNG\r\n\x1a\n", 8) != 0) {
		return THUMB_FAST_FALLBACK;
	}

	size_t pos = 8;
	int seen_ihdr = 0;
	while (pos + 12 <= len) {
		uint32_t chunk_len = read_be32(buf + pos);
		if ((size_t)chunk_len > len - pos - 12) {
			return THUMB_FAST_FALLBACK;
		}
		const uint8_t *ctype = buf + pos + 4;
		const uint8_t *cdata = buf + pos + 8;

		if (memcmp(ctype, "IHDR", 4) == 0) {
			if (chunk_len < 13) {
				return THUMB_FAST_FALLBACK;
			}
			uint32_t w = read_be32(cdata);
			uint32_t h = read_be32(cdata + 4);
			uint8_t bit_depth = cdata[8];
			if (w == 0 || h == 0) {
				return THUMB_FAST_FALLBACK;
			}
			if (max_pixels > 0 && (int64_t)w * (int64_t)h > max_pixels) {
				return THUMB_FAST_BOMB;
			}
			if (bit_depth == 16) {
				return THUMB_FAST_FALLBACK;
			}
			seen_ihdr = 1;
		} else if (memcmp(ctype, "acTL", 4) == 0 ||
			memcmp(ctype, "iCCP", 4) == 0 ||
			memcmp(ctype, "eXIf", 4) == 0) {
			return THUMB_FAST_FALLBACK;
		} else if (memcmp(ctype, "IDAT", 4) == 0 || memcmp(ctype, "IEND", 4) == 0) {
			break;
		}
		pos += 12 + (size_t)chunk_len;
	}
	if (!seen_ihdr) {
		return THUMB_FAST_FALLBACK;
	}

	PngDecodeState st;
	memset(&st, 0, sizeof(st));
	st.png = png_create_read_struct(PNG_LIBPNG_VER_STRING, NULL, NULL, png_silent_warn_cb);
	if (!st.png) {
		return THUMB_FAST_FALLBACK;
	}
	st.info = png_create_info_struct(st.png);
	if (!st.info) {
		cleanup_png_state(&st);
		return THUMB_FAST_FALLBACK;
	}
	if (setjmp(png_jmpbuf(st.png))) {
		cleanup_png_state(&st);
		return THUMB_FAST_FALLBACK;
	}

	PngMemReader mr = {buf, len, 0};
	png_set_read_fn(st.png, &mr, png_read_mem_cb);
	png_read_info(st.png, st.info);

	uint32_t w = png_get_image_width(st.png, st.info);
	uint32_t h = png_get_image_height(st.png, st.info);
	if (w == 0 || h == 0) {
		cleanup_png_state(&st);
		return THUMB_FAST_FALLBACK;
	}
	if (max_pixels > 0 && (int64_t)w * (int64_t)h > max_pixels) {
		cleanup_png_state(&st);
		return THUMB_FAST_BOMB;
	}

	int ct = png_get_color_type(st.png, st.info);
	int bd = png_get_bit_depth(st.png, st.info);
	if (bd == 16) {
		cleanup_png_state(&st);
		return THUMB_FAST_FALLBACK;
	}
	if (ct == PNG_COLOR_TYPE_PALETTE) {
		png_set_palette_to_rgb(st.png);
	}
	if (ct == PNG_COLOR_TYPE_GRAY && bd < 8) {
		png_set_expand_gray_1_2_4_to_8(st.png);
	}
	if (png_get_valid(st.png, st.info, PNG_INFO_tRNS)) {
		png_set_tRNS_to_alpha(st.png);
	}
	if (ct == PNG_COLOR_TYPE_GRAY || ct == PNG_COLOR_TYPE_GRAY_ALPHA) {
		png_set_gray_to_rgb(st.png);
	}
	png_read_update_info(st.png, st.info);

	int ch = png_get_channels(st.png, st.info);
	size_t rb = png_get_rowbytes(st.png, st.info);
	if ((ch != 3 && ch != 4) || rb == 0 || (size_t)h > SIZE_MAX / rb) {
		cleanup_png_state(&st);
		return THUMB_FAST_FALLBACK;
	}

	int dw = (int)w, dh = (int)h;
	int need_resize = compute_target_dims((int)w, (int)h, max_side, &dw, &dh);
	int interlace = png_get_interlace_type(st.png, st.info);
	uint8_t *final_pix = NULL;

	if (need_resize && interlace == PNG_INTERLACE_NONE) {
		// Streaming downscale: decode row by row and apply the horizontal
		// box/Lanczos passes immediately, so the full-resolution pixel plane
		// is never materialized (an 8K PNG used to peak ~132MB here; the
		// intermediate is only dw wide).
		int box_levels = 0;
		int cur_w = (int)w;
		while (cur_w >= dw * 4 && cur_w / 2 > 0) {
			cur_w /= 2;
			box_levels++;
		}
		int16_t *tx_pool = NULL;
		TapRow16 *tx = build_taps16(cur_w, dw, &tx_pool);
		uint8_t *row = (uint8_t *)malloc(rb);
		uint8_t *mid = (uint8_t *)malloc((size_t)dw * (size_t)h * (size_t)ch);
		if (!tx || !row || !mid) {
			free(tx_pool);
			free(tx);
			free(row);
			free(mid);
			cleanup_png_state(&st);
			return THUMB_FAST_FALLBACK;
		}
		size_t mid_stride = (size_t)dw * (size_t)ch;
		for (uint32_t y = 0; y < h; y++) {
			png_read_rows(st.png, &row, NULL, 1);
			if (ch == 4) {
				premultiply_rgba_inplace(row, (size_t)w);
			}
			int cw = (int)w;
			for (int i = 0; i < box_levels; i++) {
				box_shrink_row_2x_inplace(row, cw, ch);
				cw /= 2;
			}
			resize_row_lanczos3_h(row, cw, dw, ch, tx, mid + (size_t)y * mid_stride);
		}
		png_read_end(st.png, NULL);
		free(tx_pool);
		free(tx);
		free(row);
		png_destroy_read_struct(&st.png, &st.info, NULL);
		st.png = NULL;
		st.info = NULL;

		int cur_h = (int)h;
		while (cur_h >= dh * 4 && cur_h / 2 > 0) {
			box_shrink_rows_2x_inplace(mid, cur_h, dw, ch);
			cur_h /= 2;
		}
		st.resized = (uint8_t *)malloc((size_t)dw * (size_t)dh * (size_t)ch);
		if (!st.resized || resize_lanczos3_v(mid, cur_h, dw, dh, ch, st.resized) != 0) {
			free(mid);
			cleanup_png_state(&st);
			return THUMB_FAST_FALLBACK;
		}
		free(mid);
		if (ch == 4) {
			unpremultiply_rgba_inplace(st.resized, (size_t)dw * (size_t)dh);
			if (strip_opaque_alpha_inplace(st.resized, dw, dh)) {
				ch = 3;
			}
		}
		final_pix = st.resized;
	} else {
		// No downscale, or an Adam7-interlaced image (rows arrive in pass
		// order): read the full frame like before.
		st.raw = (uint8_t *)malloc((size_t)h * rb);
		st.rows = (png_bytep *)malloc((size_t)h * sizeof(png_bytep));
		if (!st.raw || !st.rows) {
			cleanup_png_state(&st);
			return THUMB_FAST_FALLBACK;
		}
		for (uint32_t y = 0; y < h; y++) {
			st.rows[y] = st.raw + (size_t)y * rb;
		}
		png_read_image(st.png, st.rows);
		png_read_end(st.png, NULL);

		png_destroy_read_struct(&st.png, &st.info, NULL);
		st.png = NULL;
		st.info = NULL;
		free(st.rows);
		st.rows = NULL;

		if (ch == 4 && strip_opaque_alpha_inplace(st.raw, (int)w, (int)h)) {
			ch = 3;
		}

		final_pix = st.raw;
		if (need_resize) {
			if (ch == 4) {
				premultiply_rgba_inplace(st.raw, (size_t)w * (size_t)h);
			}
			st.resized = (uint8_t *)malloc((size_t)dw * (size_t)dh * (size_t)ch);
			if (!st.resized || resize_lanczos3_fast(st.raw, (int)w, (int)h, ch, st.resized, dw, dh) != 0) {
				cleanup_png_state(&st);
				return THUMB_FAST_FALLBACK;
			}
			free(st.raw);
			st.raw = NULL;
			if (ch == 4) {
				unpremultiply_rgba_inplace(st.resized, (size_t)dw * (size_t)dh);
				if (strip_opaque_alpha_inplace(st.resized, dw, dh)) {
					ch = 3;
				}
			}
			final_pix = st.resized;
		}
	}

	if (encode_webp_galloc(final_pix, dw, dh, ch, out_buf, out_len) != 0) {
		cleanup_png_state(&st);
		return THUMB_FAST_FALLBACK;
	}

	*out_w = dw;
	*out_h = dh;
	*out_has_alpha = (ch == 4) ? 1 : 0;
	cleanup_png_state(&st);
	return THUMB_FAST_OK;
}

// ---------------- JPEG Fast-Path ----------------

static int parse_exif_orientation(const uint8_t *data, unsigned int len) {
	if (len < 14 || memcmp(data, "Exif\0\0", 6) != 0) {
		return 1;
	}
	const uint8_t *tiff = data + 6;
	unsigned int tlen = len - 6;
	if (tlen < 8) {
		return 1;
	}
	int le = -1;
	if (tiff[0] == 'I' && tiff[1] == 'I') le = 1;
	else if (tiff[0] == 'M' && tiff[1] == 'M') le = 0;
	else return 1;

	if (read_u16(tiff + 2, le) != 42) {
		return 1;
	}
	uint32_t ifd_off = read_u32(tiff + 4, le);
	if (ifd_off > tlen || tlen - ifd_off < 2) {
		return 1;
	}
	uint16_t entries = read_u16(tiff + ifd_off, le);
	unsigned int pos = ifd_off + 2;
	for (uint16_t i = 0; i < entries; i++) {
		if (pos > tlen || tlen - pos < 12) {
			break;
		}
		uint16_t tag = read_u16(tiff + pos, le);
		if (tag == 0x0112) {
			uint16_t type = read_u16(tiff + pos + 2, le);
			uint32_t count = read_u32(tiff + pos + 4, le);
			if (type == 3 && count >= 1) {
				uint16_t val = read_u16(tiff + pos + 8, le);
				if (val >= 1 && val <= 8) {
					return (int)val;
				}
			}
			return 1;
		}
		pos += 12;
	}
	return 1;
}

typedef struct {
	struct jpeg_error_mgr pub;
	jmp_buf jmp;
} FastJpegErrorMgr;

static void fast_jpeg_error_exit(j_common_ptr cinfo) {
	FastJpegErrorMgr *err = (FastJpegErrorMgr *)cinfo->err;
	longjmp(err->jmp, 1);
}

static void fast_jpeg_emit_message(j_common_ptr cinfo, int msg_level) {
	(void)cinfo;
	(void)msg_level;
}

typedef struct {
	struct jpeg_decompress_struct cinfo;
	FastJpegErrorMgr jerr;
	int cinfo_active;
	uint8_t *raw;
	uint8_t *resized;
	uint8_t *oriented;
} JpegDecodeState;

static void cleanup_jpeg_state(JpegDecodeState *st) {
	if (st->cinfo_active) {
		jpeg_destroy_decompress(&st->cinfo);
		st->cinfo_active = 0;
	}
	free(st->raw);
	free(st->resized);
	free(st->oriented);
	st->raw = NULL;
	st->resized = NULL;
	st->oriented = NULL;
}

static int try_thumb_jpeg(
	const uint8_t *buf, size_t len,
	int max_side, int64_t max_pixels,
	void **out_buf, size_t *out_len,
	int *out_w, int *out_h, int *out_has_alpha
) {
	if (len < 4 || buf[0] != 0xFF || buf[1] != 0xD8 || buf[2] != 0xFF) {
		return THUMB_FAST_FALLBACK;
	}

	JpegDecodeState st;
	memset(&st, 0, sizeof(st));
	st.cinfo.err = jpeg_std_error(&st.jerr.pub);
	st.jerr.pub.error_exit = fast_jpeg_error_exit;
	st.jerr.pub.emit_message = fast_jpeg_emit_message;

	if (setjmp(st.jerr.jmp)) {
		cleanup_jpeg_state(&st);
		return THUMB_FAST_FALLBACK;
	}

	jpeg_create_decompress(&st.cinfo);
	st.cinfo_active = 1;
	jpeg_mem_src(&st.cinfo, buf, (unsigned long)len);
	jpeg_save_markers(&st.cinfo, JPEG_APP0 + 1, 0xFFFF);
	jpeg_save_markers(&st.cinfo, JPEG_APP0 + 2, 0xFFFF);

	if (jpeg_read_header(&st.cinfo, TRUE) != JPEG_HEADER_OK) {
		cleanup_jpeg_state(&st);
		return THUMB_FAST_FALLBACK;
	}

	int raw_w = (int)st.cinfo.image_width;
	int raw_h = (int)st.cinfo.image_height;
	if (raw_w <= 0 || raw_h <= 0) {
		cleanup_jpeg_state(&st);
		return THUMB_FAST_FALLBACK;
	}
	if (max_pixels > 0 && (int64_t)raw_w * (int64_t)raw_h > max_pixels) {
		cleanup_jpeg_state(&st);
		return THUMB_FAST_BOMB;
	}

	if (st.cinfo.jpeg_color_space == JCS_CMYK || st.cinfo.jpeg_color_space == JCS_YCCK) {
		cleanup_jpeg_state(&st);
		return THUMB_FAST_FALLBACK;
	}

	int orient = 1;
	for (jpeg_saved_marker_ptr m = st.cinfo.marker_list; m != NULL; m = m->next) {
		if (m->marker == JPEG_APP0 + 2 && m->data_length >= 12 &&
			memcmp(m->data, "ICC_PROFILE\0", 12) == 0) {
			cleanup_jpeg_state(&st);
			return THUMB_FAST_FALLBACK;
		}
		if (m->marker == JPEG_APP0 + 1 && orient == 1 &&
			m->data_length >= 14 && memcmp(m->data, "Exif\0\0", 6) == 0) {
			orient = parse_exif_orientation(m->data, m->data_length);
		}
	}

	int denom = 1;
	if (max_side > 0) {
		int raw_max = raw_w > raw_h ? raw_w : raw_h;
		if (raw_max >= max_side * 16) denom = 8;
		else if (raw_max >= max_side * 8) denom = 4;
		else if (raw_max >= max_side * 4) denom = 2;
	}
	st.cinfo.scale_num = 1;
	st.cinfo.scale_denom = (unsigned int)denom;
	st.cinfo.out_color_space = JCS_RGB;

	jpeg_start_decompress(&st.cinfo);
	int w = (int)st.cinfo.output_width;
	int h = (int)st.cinfo.output_height;
	int ch = (int)st.cinfo.output_components;
	if (w <= 0 || h <= 0 || ch != 3) {
		cleanup_jpeg_state(&st);
		return THUMB_FAST_FALLBACK;
	}

	size_t stride = (size_t)w * 3;
	st.raw = (uint8_t *)malloc((size_t)h * stride);
	if (!st.raw) {
		cleanup_jpeg_state(&st);
		return THUMB_FAST_FALLBACK;
	}
	/* Batch scanline reads: one call per 16 rows instead of per row cuts
	   per-call overhead on multi-megapixel inputs. */
	JSAMPROW batch_rows[16];
	while (st.cinfo.output_scanline < st.cinfo.output_height) {
		int remaining = (int)st.cinfo.output_height - (int)st.cinfo.output_scanline;
		int batch = remaining < 16 ? remaining : 16;
		for (int i = 0; i < batch; i++) {
			batch_rows[i] = st.raw + ((size_t)st.cinfo.output_scanline + (size_t)i) * stride;
		}
		jpeg_read_scanlines(&st.cinfo, batch_rows, (unsigned int)batch);
	}
	jpeg_finish_decompress(&st.cinfo);
	jpeg_destroy_decompress(&st.cinfo);
	st.cinfo_active = 0;

	int dw = w, dh = h;
	uint8_t *cur = st.raw;
	if (compute_target_dims(w, h, max_side, &dw, &dh)) {
		st.resized = (uint8_t *)malloc((size_t)dw * (size_t)dh * 3);
		if (!st.resized || resize_lanczos3_fast(cur, w, h, 3, st.resized, dw, dh) != 0) {
			cleanup_jpeg_state(&st);
			return THUMB_FAST_FALLBACK;
		}
		free(st.raw);
		st.raw = NULL;
		cur = st.resized;
	}

	if (orient > 1) {
		int ow = dw, oh = dh;
		if (apply_exif_orientation(cur, dw, dh, 3, orient, &st.oriented, &ow, &oh) != 0) {
			cleanup_jpeg_state(&st);
			return THUMB_FAST_FALLBACK;
		}
		if (st.oriented != NULL) {
			free(st.raw);
			st.raw = NULL;
			free(st.resized);
			st.resized = NULL;
			cur = st.oriented;
			dw = ow;
			dh = oh;
		}
	}

	if (encode_webp_galloc(cur, dw, dh, 3, out_buf, out_len) != 0) {
		cleanup_jpeg_state(&st);
		return THUMB_FAST_FALLBACK;
	}

	*out_w = dw;
	*out_h = dh;
	*out_has_alpha = 0;
	cleanup_jpeg_state(&st);
	return THUMB_FAST_OK;
}

// ---------------- WebP Fast-Path ----------------

static int try_thumb_webp(
	const uint8_t *buf, size_t len,
	int max_side, int64_t max_pixels,
	void **out_buf, size_t *out_len,
	int *out_w, int *out_h, int *out_has_alpha
) {
	if (len < 16 || memcmp(buf, "RIFF", 4) != 0 || memcmp(buf + 8, "WEBP", 4) != 0) {
		return THUMB_FAST_FALLBACK;
	}

	if (len >= 30 && memcmp(buf + 12, "VP8X", 4) == 0) {
		uint8_t flags = buf[20];
		// Fall back to libvips if ICCP (0x20), EXIF (0x08), or ANIM (0x02) flags are set.
		if ((flags & (0x20 | 0x08 | 0x02)) != 0) {
			return THUMB_FAST_FALLBACK;
		}
	}

	WebPDecoderConfig config;
	if (!WebPInitDecoderConfig(&config)) {
		return THUMB_FAST_FALLBACK;
	}
	if (WebPGetFeatures(buf, len, &config.input) != VP8_STATUS_OK) {
		return THUMB_FAST_FALLBACK;
	}
	if (config.input.has_animation) {
		return THUMB_FAST_FALLBACK;
	}
	int w = config.input.width;
	int h = config.input.height;
	if (w <= 0 || h <= 0) {
		return THUMB_FAST_FALLBACK;
	}
	if (max_pixels > 0 && (int64_t)w * (int64_t)h > max_pixels) {
		return THUMB_FAST_BOMB;
	}

	int dw = w, dh = h;
	if (compute_target_dims(w, h, max_side, &dw, &dh)) {
		config.options.use_scaling = 1;
		config.options.scaled_width = dw;
		config.options.scaled_height = dh;
	}

	int ch = config.input.has_alpha ? 4 : 3;
	config.output.colorspace = (ch == 4) ? MODE_RGBA : MODE_RGB;
	size_t buf_sz = (size_t)dw * (size_t)dh * (size_t)ch;
	uint8_t *pix = (uint8_t *)malloc(buf_sz);
	if (!pix) {
		return THUMB_FAST_FALLBACK;
	}
	config.output.u.RGBA.rgba = pix;
	config.output.u.RGBA.stride = dw * ch;
	config.output.u.RGBA.size = buf_sz;
	config.output.is_external_memory = 1;

	if (WebPDecode(buf, len, &config) != VP8_STATUS_OK) {
		free(pix);
		WebPFreeDecBuffer(&config.output);
		return THUMB_FAST_FALLBACK;
	}
	WebPFreeDecBuffer(&config.output);

	if (ch == 4 && strip_opaque_alpha_inplace(pix, dw, dh)) {
		ch = 3;
	}

	int rc = encode_webp_galloc(pix, dw, dh, ch, out_buf, out_len);
	free(pix);
	if (rc != 0) {
		return THUMB_FAST_FALLBACK;
	}

	*out_w = dw;
	*out_h = dh;
	*out_has_alpha = (ch == 4) ? 1 : 0;
	return THUMB_FAST_OK;
}

int img_thumb_fast_render(
	const void *buf, size_t len,
	int max_side, int64_t max_pixels,
	void **out_buf, size_t *out_len,
	int *out_w, int *out_h, int *out_has_alpha
) {
	if (buf == NULL || len < 12) {
		return THUMB_FAST_FALLBACK;
	}
	const uint8_t *p = (const uint8_t *)buf;
	if (p[0] == 0x89 && p[1] == 'P' && p[2] == 'N' && p[3] == 'G') {
		return try_thumb_png(p, len, max_side, max_pixels, out_buf, out_len, out_w, out_h, out_has_alpha);
	}
	if (p[0] == 0xFF && p[1] == 0xD8 && p[2] == 0xFF) {
		return try_thumb_jpeg(p, len, max_side, max_pixels, out_buf, out_len, out_w, out_h, out_has_alpha);
	}
	if (p[0] == 'R' && p[1] == 'I' && p[2] == 'F' && p[3] == 'F' &&
		len >= 12 && memcmp(p + 8, "WEBP", 4) == 0) {
		return try_thumb_webp(p, len, max_side, max_pixels, out_buf, out_len, out_w, out_h, out_has_alpha);
	}
	return THUMB_FAST_FALLBACK;
}
