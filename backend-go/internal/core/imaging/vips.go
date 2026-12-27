package imaging

/*
#cgo pkg-config: vips libpng libjpeg libwebp
#cgo CFLAGS: -O3
#cgo LDFLAGS: -lm
#include <vips/vips.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include "thumb_fast.h"

// img_vips_init pins libvips to the worker-oriented defaults (one thread per
// worker, no operation/memory/file caches) because the current deployment runs
// 2 workers x 2 cores and scales through worker processes.
//
// Both knobs stay overridable for a single-worker multi-core deployment:
//   VIPS_CONCURRENCY  libvips thread count inside a process (default 1)
//   VIPS_CACHE_MAX    max cached libvips operations (default 0 = disabled)
static int img_env_positive_int(const char *name, int fallback) {
	const char *raw = getenv(name);
	if (raw == NULL || *raw == '\0') {
		return fallback;
	}
	int value = atoi(raw);
	return value > 0 ? value : fallback;
}

static int img_vips_init() {
	if (VIPS_INIT("gpt-image-panel") != 0) {
		return -1;
	}
	vips_concurrency_set(img_env_positive_int("VIPS_CONCURRENCY", 1));
	int cache_max = img_env_positive_int("VIPS_CACHE_MAX", 0);
	vips_cache_set_max(cache_max);
	if (cache_max == 0) {
		vips_cache_set_max_mem(0);
		vips_cache_set_max_files(0);
	}
	return 0;
}

static int img_vips_prepare_thumb(VipsImage *img, int max_side, void **out_buf, size_t *out_len, int *out_w, int *out_h, int *out_has_alpha) {
	if (vips_image_get_format(img) == VIPS_FORMAT_USHORT) {
		VipsImage *msb = NULL;
		if (vips_msb(img, &msb, NULL) != 0) {
			g_object_unref(img);
			return -1;
		}
		g_object_unref(img);
		img = msb;
	}

	if (vips_image_get_interpretation(img) != VIPS_INTERPRETATION_sRGB) {
		VipsImage *srgb = NULL;
		if (vips_colourspace(img, &srgb, VIPS_INTERPRETATION_sRGB, NULL) != 0) {
			g_object_unref(img);
			return -1;
		}
		g_object_unref(img);
		img = srgb;
	}
	if (vips_image_get_format(img) != VIPS_FORMAT_UCHAR) {
		VipsImage *casted = NULL;
		if (vips_cast_uchar(img, &casted, NULL) != 0) {
			g_object_unref(img);
			return -1;
		}
		g_object_unref(img);
		img = casted;
	}

	if (vips_image_hasalpha(img) && vips_image_get_bands(img) == 4) {
		VipsImage *mem = vips_image_copy_memory(img);
		if (mem == NULL) {
			g_object_unref(img);
			return -1;
		}
		g_object_unref(img);
		img = mem;
		const unsigned char *p = (const unsigned char *)vips_image_get_data(img);
		int w = vips_image_get_width(img);
		int h = vips_image_get_height(img);
		size_t n = (size_t)w * (size_t)h;
		int all_opaque = 1;
		if (p != NULL) {
			for (size_t i = 0; i < n; i++) {
				if (p[i * 4 + 3] < 255) {
					all_opaque = 0;
					break;
				}
			}
		} else {
			all_opaque = 0;
		}
		if (all_opaque) {
			VipsImage *rgb = NULL;
			if (vips_extract_band(img, &rgb, 0, "n", 3, NULL) == 0) {
				g_object_unref(img);
				img = rgb;
			}
		}
	}

	int cur_w = vips_image_get_width(img);
	int cur_h = vips_image_get_height(img);
	if (max_side > 0 && (cur_w > max_side || cur_h > max_side)) {
		VipsImage *thumb = NULL;
		if (vips_thumbnail_image(img, &thumb, max_side,
			"height", max_side,
			"size", VIPS_SIZE_DOWN,
			"no_rotate", TRUE,
			NULL) != 0) {
			g_object_unref(img);
			return -1;
		}
		g_object_unref(img);
		img = thumb;
	}

	*out_w = vips_image_get_width(img);
	*out_h = vips_image_get_height(img);
	*out_has_alpha = vips_image_hasalpha(img) ? 1 : 0;

	if (vips_webpsave_buffer(img, out_buf, out_len, "Q", 82, "effort", 4, NULL) != 0) {
		g_object_unref(img);
		return -1;
	}
	g_object_unref(img);
	return 0;
}

static int img_vips_thumbnail(const void *buf, size_t len, int max_side, int64_t max_pixels, void **out_buf, size_t *out_len, int *out_w, int *out_h, int *out_has_alpha) {
	int fast_rc = img_thumb_fast_render(buf, len, max_side, max_pixels, out_buf, out_len, out_w, out_h, out_has_alpha);
	if (fast_rc == THUMB_FAST_OK) {
		return 0;
	}
	if (fast_rc == THUMB_FAST_BOMB) {
		vips_error("imaging", "image exceeds pixel safety limit");
		return -2;
	}

	VipsImage *probe = vips_image_new_from_buffer(buf, len, "", "access", VIPS_ACCESS_SEQUENTIAL, NULL);
	if (probe == NULL) {
		return -1;
	}
	int raw_w = vips_image_get_width(probe);
	int raw_h = vips_image_get_height(probe);
	int n_pages = 1;
	if (vips_image_get_typeof(probe, "n-pages") != 0) {
		vips_image_get_int(probe, "n-pages", &n_pages);
	}
	g_object_unref(probe);

	if (raw_w <= 0 || raw_h <= 0 || (max_pixels > 0 && (int64_t)raw_w * (int64_t)raw_h > max_pixels)) {
		vips_error("imaging", "image exceeds pixel safety limit");
		return -2;
	}

	if (max_side > 0) {
		VipsImage *thumb = NULL;
		int rc = -1;
		if (n_pages > 1) {
			rc = vips_thumbnail_buffer((void *)buf, len, &thumb, max_side,
				"height", max_side,
				"size", VIPS_SIZE_DOWN,
				"option_string", "page=0,n=1",
				NULL);
		} else {
			rc = vips_thumbnail_buffer((void *)buf, len, &thumb, max_side,
				"height", max_side,
				"size", VIPS_SIZE_DOWN,
				NULL);
		}
		if (rc != 0 || thumb == NULL) {
			return -1;
		}
		return img_vips_prepare_thumb(thumb, 0, out_buf, out_len, out_w, out_h, out_has_alpha);
	}

	VipsImage *img = NULL;
	if (n_pages > 1) {
		img = vips_image_new_from_buffer(buf, len, "", "page", 0, "n", 1, NULL);
	} else {
		img = vips_image_new_from_buffer(buf, len, "", NULL);
	}
	if (img == NULL) {
		return -1;
	}
	VipsImage *rot = NULL;
	if (vips_autorot(img, &rot, NULL) != 0) {
		g_object_unref(img);
		return -1;
	}
	g_object_unref(img);
	return img_vips_prepare_thumb(rot, 0, out_buf, out_len, out_w, out_h, out_has_alpha);
}

static int img_vips_thumbnail_file(const char *path, int max_side, int64_t max_file_bytes, int64_t max_pixels, void **out_buf, size_t *out_len, int *out_w, int *out_h, int *out_has_alpha) {
	FILE *f = fopen(path, "rb");
	if (f == NULL) {
		return -4;
	}
	if (fseek(f, 0, SEEK_END) != 0) {
		fclose(f);
		return -4;
	}
	long sz = ftell(f);
	if (sz < 0 || fseek(f, 0, SEEK_SET) != 0) {
		fclose(f);
		return -4;
	}
	if (sz == 0) {
		fclose(f);
		vips_error("imaging", "empty image file");
		return -1;
	}
	if (max_file_bytes > 0 && (int64_t)sz > max_file_bytes) {
		fclose(f);
		return -3;
	}
	void *buf = malloc((size_t)sz);
	if (buf == NULL) {
		fclose(f);
		return -1;
	}
	size_t nread = fread(buf, 1, (size_t)sz, f);
	fclose(f);
	if (nread != (size_t)sz) {
		free(buf);
		return -4;
	}
	if (max_file_bytes > 0 && (int64_t)nread > max_file_bytes) {
		free(buf);
		return -3;
	}
	int rc = img_vips_thumbnail(buf, nread, max_side, max_pixels, out_buf, out_len, out_w, out_h, out_has_alpha);
	free(buf);
	return rc;
}

static int img_vips_inspect_raster(const void *buf, size_t len, int64_t max_pixels, int *out_w, int *out_h) {
	VipsImage *probe = vips_image_new_from_buffer(buf, len, "", NULL);
	if (probe == NULL) {
		return -1;
	}
	int w = vips_image_get_width(probe);
	int h = vips_image_get_height(probe);
	if (w <= 0 || h <= 0 || (max_pixels > 0 && (int64_t)w * (int64_t)h > max_pixels)) {
		g_object_unref(probe);
		vips_error("imaging", "image exceeds pixel safety limit");
		return -2;
	}
	// Force a streaming full decode to verify integrity without materializing
	// a complete native raster. write_to_memory would allocate w*h*bands bytes
	// for every validation, allowing a small compressed input to exhaust RAM.
	double average = 0;
	if (vips_avg(probe, &average, NULL) != 0) {
		g_object_unref(probe);
		return -1;
	}
	g_object_unref(probe);
	*out_w = w;
	*out_h = h;
	return 0;
}

static int img_vips_svg_to_webp(const void *buf, size_t len, int target_w, int target_h, void **out_buf, size_t *out_len) {
	VipsImage *img = NULL;
	if (vips_svgload_buffer((void *)buf, len, &img, NULL) != 0 || img == NULL) {
		return -1;
	}
	int cur_w = vips_image_get_width(img);
	int cur_h = vips_image_get_height(img);
	if (cur_w <= 0 || cur_h <= 0) {
		g_object_unref(img);
		return -1;
	}
	if (target_w > 0 && target_h > 0 && (cur_w != target_w || cur_h != target_h)) {
		double scale_x = (double)target_w / (double)cur_w;
		double scale_y = (double)target_h / (double)cur_h;
		// Re-load with scale when downscaling so librsvg rasterizes natively near target resolution,
		// then ensure exact dimensions if rounding left a 1px difference.
		VipsImage *scaled = NULL;
		double s = scale_x < scale_y ? scale_x : scale_y;
		if (vips_svgload_buffer((void *)buf, len, &scaled, "scale", s, NULL) == 0 && scaled != NULL) {
			g_object_unref(img);
			img = scaled;
		}
		int sw = vips_image_get_width(img);
		int sh = vips_image_get_height(img);
		if (sw != target_w || sh != target_h) {
			double rx = (double)target_w / (double)sw;
			double ry = (double)target_h / (double)sh;
			VipsImage *resized = NULL;
			if (vips_resize(img, &resized, rx, "vscale", ry, "kernel", VIPS_KERNEL_LANCZOS3, NULL) != 0) {
				g_object_unref(img);
				return -1;
			}
			g_object_unref(img);
			img = resized;
		}
	}
	int out_w = 0, out_h = 0, out_alpha = 0;
	return img_vips_prepare_thumb(img, 0, out_buf, out_len, &out_w, &out_h, &out_alpha);
}

static int img_vips_decode_rgba_full(const void *buf, size_t len, int64_t max_pixels, int autorot, int target_w, int target_h, int *out_w, int *out_h, int *out_has_alpha, int *out_orientation, void **out_icc, size_t *out_icc_len, void **out_mem, size_t *out_mem_len) {
	VipsImage *img = vips_image_new_from_buffer(buf, len, "", NULL);
	if (img == NULL) {
		return -1;
	}
	int w = vips_image_get_width(img);
	int h = vips_image_get_height(img);
	if (w <= 0 || h <= 0 || (max_pixels > 0 && (int64_t)w * (int64_t)h > max_pixels)) {
		g_object_unref(img);
		return -2;
	}
	int orient = 1;
	if (vips_image_get_typeof(img, VIPS_META_ORIENTATION) != 0) {
		if (vips_image_get_int(img, VIPS_META_ORIENTATION, &orient) != 0 || orient < 1 || orient > 8) {
			orient = 1;
		}
	}
	if (out_orientation != NULL) {
		*out_orientation = orient;
	}
	if (out_icc != NULL && out_icc_len != NULL) {
		*out_icc = NULL;
		*out_icc_len = 0;
		const void *icc_ptr = NULL;
		size_t icc_sz = 0;
		if (vips_image_get_typeof(img, VIPS_META_ICC_NAME) != 0 &&
			vips_image_get_blob(img, VIPS_META_ICC_NAME, &icc_ptr, &icc_sz) == 0 &&
			icc_ptr != NULL && icc_sz > 0) {
			void *copy = g_malloc(icc_sz);
			if (copy != NULL) {
				memcpy(copy, icc_ptr, icc_sz);
				*out_icc = copy;
				*out_icc_len = icc_sz;
			}
		}
	}
	if (autorot != 0) {
		VipsImage *rot = NULL;
		if (vips_autorot(img, &rot, NULL) != 0) {
			g_object_unref(img);
			return -1;
		}
		g_object_unref(img);
		img = rot;
	}
	*out_has_alpha = vips_image_hasalpha(img) ? 1 : 0;

	if (vips_image_get_interpretation(img) != VIPS_INTERPRETATION_sRGB) {
		VipsImage *srgb = NULL;
		if (vips_colourspace(img, &srgb, VIPS_INTERPRETATION_sRGB, NULL) != 0) {
			g_object_unref(img);
			return -1;
		}
		g_object_unref(img);
		img = srgb;
	}
	if (vips_image_get_format(img) != VIPS_FORMAT_UCHAR) {
		VipsImage *casted = NULL;
		if (vips_cast_uchar(img, &casted, NULL) != 0) {
			g_object_unref(img);
			return -1;
		}
		g_object_unref(img);
		img = casted;
	}
	if (!vips_image_hasalpha(img)) {
		VipsImage *with_alpha = NULL;
		if (vips_addalpha(img, &with_alpha, NULL) != 0) {
			g_object_unref(img);
			return -1;
		}
		g_object_unref(img);
		img = with_alpha;
	}
	if (target_w > 0 && target_h > 0) {
		int cw = vips_image_get_width(img);
		int ch = vips_image_get_height(img);
		if (cw != target_w || ch != target_h) {
			double rx = (double)target_w / (double)cw;
			double ry = (double)target_h / (double)ch;
			VipsImage *resized = NULL;
			if (vips_resize(img, &resized, rx, "vscale", ry, "kernel", VIPS_KERNEL_LANCZOS3, NULL) != 0) {
				g_object_unref(img);
				return -1;
			}
			g_object_unref(img);
			img = resized;
		}
	}

	*out_w = vips_image_get_width(img);
	*out_h = vips_image_get_height(img);
	*out_mem = vips_image_write_to_memory(img, out_mem_len);
	g_object_unref(img);
	if (*out_mem == NULL) {
		return -1;
	}
	return 0;
}

// img_vips_decode_alpha decodes only the alpha band (the last band) of the
// image, returning a single-channel w*h buffer instead of full RGBA pixels;
// masks consume 4x less memory this way. Returns -3 when the image has no
// alpha band.
static int img_vips_decode_alpha(const void *buf, size_t len, int64_t max_pixels, int *out_w, int *out_h, void **out_mem, size_t *out_mem_len) {
	VipsImage *img = vips_image_new_from_buffer(buf, len, "", NULL);
	if (img == NULL) {
		return -1;
	}
	int w = vips_image_get_width(img);
	int h = vips_image_get_height(img);
	if (w <= 0 || h <= 0 || (max_pixels > 0 && (int64_t)w * (int64_t)h > max_pixels)) {
		g_object_unref(img);
		vips_error("imaging", "image exceeds pixel safety limit");
		return -2;
	}
	if (!vips_image_hasalpha(img)) {
		g_object_unref(img);
		return -3;
	}
	VipsImage *alpha = NULL;
	if (vips_extract_band(img, &alpha, vips_image_get_bands(img) - 1, NULL) != 0) {
		g_object_unref(img);
		return -1;
	}
	g_object_unref(img);
	img = alpha;
	if (vips_image_get_format(img) != VIPS_FORMAT_UCHAR) {
		VipsImage *casted = NULL;
		if (vips_cast_uchar(img, &casted, NULL) != 0) {
			g_object_unref(img);
			return -1;
		}
		g_object_unref(img);
		img = casted;
	}
	*out_w = vips_image_get_width(img);
	*out_h = vips_image_get_height(img);
	*out_mem = vips_image_write_to_memory(img, out_mem_len);
	g_object_unref(img);
	if (*out_mem == NULL) {
		return -1;
	}
	return 0;
}

static int img_vips_encode_raster(const void *pixels, size_t len, int w, int h, int bands, int dst_bands, int fmt_code, int quality, const void *icc_ptr, size_t icc_len, void **out_buf, size_t *out_len) {
	VipsInterpretation interp = (bands <= 2) ? VIPS_INTERPRETATION_B_W : VIPS_INTERPRETATION_sRGB;
	VipsImage *img = vips_image_new_from_memory(pixels, len, w, h, bands, VIPS_FORMAT_UCHAR);
	if (img == NULL) {
		return -1;
	}
	VipsImage *copied = NULL;
	if (vips_copy(img, &copied, "interpretation", interp, NULL) != 0) {
		g_object_unref(img);
		return -1;
	}
	g_object_unref(img);
	img = copied;

	// Optional prefix-band shrink (e.g. RGBA -> RGB) on the vips side,
	// avoiding a full-pixel repack loop in Go.
	if (dst_bands > 0 && dst_bands < bands) {
		VipsImage *shrunk = NULL;
		if (vips_extract_band(img, &shrunk, 0, "n", dst_bands, NULL) != 0) {
			g_object_unref(img);
			return -1;
		}
		g_object_unref(img);
		img = shrunk;
	}

	if (icc_ptr != NULL && icc_len > 0) {
		void *icc_copy = g_malloc(icc_len);
		if (icc_copy != NULL) {
			memcpy(icc_copy, icc_ptr, icc_len);
			vips_image_set_blob(img, VIPS_META_ICC_NAME, (VipsCallbackFn)g_free, icc_copy, icc_len);
		}
	}

	int rc = -1;
	switch (fmt_code) {
	case 0: // png
		rc = vips_pngsave_buffer(img, out_buf, out_len, "compression", quality, NULL);
		break;
	case 1: // jpeg
		if (vips_image_get_bands(img) == 4) {
			// JPEG cannot carry alpha; drop the band in vips instead of
			// rebuilding an RGB copy on the caller side.
			VipsImage *rgb = NULL;
			if (vips_extract_band(img, &rgb, 0, "n", 3, NULL) != 0) {
				g_object_unref(img);
				return -1;
			}
			g_object_unref(img);
			img = rgb;
		}
		rc = vips_jpegsave_buffer(img, out_buf, out_len, "Q", quality, NULL);
		break;
	case 2: // webp lossy
		rc = vips_webpsave_buffer(img, out_buf, out_len, "Q", quality, NULL);
		break;
	case 3: // webp lossless
		rc = vips_webpsave_buffer(img, out_buf, out_len, "lossless", TRUE, NULL);
		break;
	case 4: // tiff
		rc = vips_tiffsave_buffer(img, out_buf, out_len, NULL);
		break;
	}
	g_object_unref(img);
	return rc;
}

static int img_vips_probe_header(const void *buf, size_t len, int64_t max_pixels, int *out_w, int *out_h, int *out_n_pages, int *out_has_alpha, int *out_orientation) {
	VipsImage *probe = vips_image_new_from_buffer(buf, len, "", "access", VIPS_ACCESS_SEQUENTIAL, NULL);
	if (probe == NULL) {
		return -1;
	}
	int w = vips_image_get_width(probe);
	int h = vips_image_get_height(probe);
	int n_pages = vips_image_get_n_pages(probe);
	int has_alpha = vips_image_hasalpha(probe) ? 1 : 0;
	int orient = 1;
	if (vips_image_get_typeof(probe, VIPS_META_ORIENTATION) != 0) {
		if (vips_image_get_int(probe, VIPS_META_ORIENTATION, &orient) != 0 || orient < 1 || orient > 8) {
			orient = 1;
		}
	}
	g_object_unref(probe);
	if (w <= 0 || h <= 0 || (max_pixels > 0 && (int64_t)w * (int64_t)h > max_pixels)) {
		vips_error("imaging", "image exceeds pixel safety limit");
		return -2;
	}
	*out_w = w;
	*out_h = h;
	*out_n_pages = n_pages > 0 ? n_pages : 1;
	*out_has_alpha = has_alpha;
	*out_orientation = orient;
	return 0;
}

static int img_vips_resize_rgba(const void *pixels, size_t len, int src_w, int src_h, int dst_w, int dst_h, void **out_mem, size_t *out_mem_len) {
	VipsImage *img = vips_image_new_from_memory(pixels, len, src_w, src_h, 4, VIPS_FORMAT_UCHAR);
	if (img == NULL) {
		return -1;
	}
	VipsImage *copied = NULL;
	if (vips_copy(img, &copied, "interpretation", VIPS_INTERPRETATION_sRGB, NULL) != 0) {
		g_object_unref(img);
		return -1;
	}
	g_object_unref(img);
	img = copied;
	double rx = (double)dst_w / (double)src_w;
	double ry = (double)dst_h / (double)src_h;
	VipsImage *resized = NULL;
	if (vips_resize(img, &resized, rx, "vscale", ry, "kernel", VIPS_KERNEL_LANCZOS3, NULL) != 0) {
		g_object_unref(img);
		return -1;
	}
	g_object_unref(img);
	*out_mem = vips_image_write_to_memory(resized, out_mem_len);
	g_object_unref(resized);
	return *out_mem != NULL ? 0 : -1;
}

static void img_g_free(void *ptr) {
	if (ptr != NULL) {
		g_free(ptr);
	}
}

static const char *img_vips_last_error() {
	const char *err = vips_error_buffer();
	return err != NULL ? err : "unknown vips error";
}

static void img_vips_clear_error() {
	vips_error_clear();
}
*/
import "C"
import (
	"errors"
	"fmt"
	"math"
	"os"
	"sync"
	"unsafe"
)

var (
	vipsInitOnce sync.Once
	vipsInitErr  error
)

// InitVips initializes the libvips runtime idempotently with caches disabled.
func InitVips() error {
	vipsInitOnce.Do(func() {
		if C.img_vips_init() != 0 {
			vipsInitErr = fmt.Errorf("vips init failed: %s", C.GoString(C.img_vips_last_error()))
			C.img_vips_clear_error()
		}
	})
	return vipsInitErr
}

// goBytes copies length bytes from a C allocation into a Go-owned slice.
// C.GoBytes takes a C.int length, which would silently truncate a size_t
// larger than MaxInt32; outputs are bounded well below that by maxPixels
// limits, but guard the conversion so a future bound change cannot corrupt
// data silently.
func goBytes(ptr unsafe.Pointer, length C.size_t) ([]byte, error) {
	if uint64(length) > math.MaxInt32 {
		return nil, errors.New("vips output exceeds GoBytes length limit")
	}
	if length == 0 {
		return nil, nil
	}
	return C.GoBytes(ptr, C.int(length)), nil
}

// DecodedImage holds uncompressed RGBA pixel data decoded by libvips.
type DecodedImage struct {
	W, H        int
	HasAlpha    bool
	Orientation int
	ICCProfile  []byte
	RGBA        []byte
}

// RenderThumbnailWebP transcodes src bytes to a WebP (q=82, effort=4) thumbnail with longest side <= maxSide.
func RenderThumbnailWebP(src []byte, maxSide int, maxPixels int64) (webpBytes []byte, w, h int, hasAlpha bool, err error) {
	if err := InitVips(); err != nil {
		return nil, 0, 0, false, err
	}
	if len(src) == 0 {
		return nil, 0, 0, false, fmt.Errorf("empty image buffer")
	}
	var outBuf unsafe.Pointer
	var outLen C.size_t
	var outW, outH, outAlpha C.int

	rc := C.img_vips_thumbnail(
		unsafe.Pointer(&src[0]),
		C.size_t(len(src)),
		C.int(maxSide),
		C.int64_t(maxPixels),
		&outBuf,
		&outLen,
		&outW,
		&outH,
		&outAlpha,
	)
	if rc != 0 {
		msg := C.GoString(C.img_vips_last_error())
		C.img_vips_clear_error()
		return nil, 0, 0, false, fmt.Errorf("thumbnail failed (%d): %s", int(rc), msg)
	}
	defer C.img_g_free(outBuf)
	dst, gbErr := goBytes(outBuf, outLen)
	if gbErr != nil {
		return nil, 0, 0, false, gbErr
	}
	return dst, int(outW), int(outH), outAlpha != 0, nil
}

// RenderThumbnailWebPFromFile reads path (bounded by maxFileBytes if > 0) and renders a WebP thumbnail.
func RenderThumbnailWebPFromFile(path string, maxSide int, maxFileBytes int64, maxPixels int64) ([]byte, int, int, bool, error) {
	if err := InitVips(); err != nil {
		return nil, 0, 0, false, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, 0, 0, false, err
	}
	if maxFileBytes > 0 && info.Size() > maxFileBytes {
		return nil, 0, 0, false, fmt.Errorf("image file exceeds byte limit")
	}

	cPath := C.CString(path)
	defer C.free(unsafe.Pointer(cPath))

	var outBuf unsafe.Pointer
	var outLen C.size_t
	var outW, outH, outAlpha C.int

	rc := C.img_vips_thumbnail_file(
		cPath,
		C.int(maxSide),
		C.int64_t(maxFileBytes),
		C.int64_t(maxPixels),
		&outBuf,
		&outLen,
		&outW,
		&outH,
		&outAlpha,
	)
	if rc == -3 {
		C.img_vips_clear_error()
		return nil, 0, 0, false, fmt.Errorf("image file exceeds byte limit")
	}
	if rc != 0 {
		msg := C.GoString(C.img_vips_last_error())
		C.img_vips_clear_error()
		return nil, 0, 0, false, fmt.Errorf("thumbnail failed (%d): %s", int(rc), msg)
	}
	defer C.img_g_free(outBuf)
	dst, gbErr := goBytes(outBuf, outLen)
	if gbErr != nil {
		return nil, 0, 0, false, gbErr
	}
	return dst, int(outW), int(outH), outAlpha != 0, nil
}

// InspectRaster forces a streaming full pixel decode via libvips to verify
// integrity and return dimensions without materializing a complete raster.
func InspectRaster(src []byte, maxPixels int64) (w, h int, err error) {
	if err := InitVips(); err != nil {
		return 0, 0, err
	}
	if len(src) == 0 {
		return 0, 0, fmt.Errorf("empty image buffer")
	}
	var outW, outH C.int
	rc := C.img_vips_inspect_raster(
		unsafe.Pointer(&src[0]),
		C.size_t(len(src)),
		C.int64_t(maxPixels),
		&outW,
		&outH,
	)
	if rc != 0 {
		msg := C.GoString(C.img_vips_last_error())
		C.img_vips_clear_error()
		return 0, 0, fmt.Errorf("inspect failed (%d): %s", int(rc), msg)
	}
	return int(outW), int(outH), nil
}

// RenderSVGRasterToWebP rasterizes validated SVG bytes to targetW x targetH WebP via libvips/librsvg.
func RenderSVGRasterToWebP(svgData []byte, targetW, targetH int) ([]byte, error) {
	if err := InitVips(); err != nil {
		return nil, err
	}
	if len(svgData) == 0 {
		return nil, fmt.Errorf("empty SVG buffer")
	}
	var outBuf unsafe.Pointer
	var outLen C.size_t
	rc := C.img_vips_svg_to_webp(
		unsafe.Pointer(&svgData[0]),
		C.size_t(len(svgData)),
		C.int(targetW),
		C.int(targetH),
		&outBuf,
		&outLen,
	)
	if rc != 0 {
		msg := C.GoString(C.img_vips_last_error())
		C.img_vips_clear_error()
		return nil, fmt.Errorf("svg render failed (%d): %s", int(rc), msg)
	}
	defer C.img_g_free(outBuf)
	dst, gbErr := goBytes(outBuf, outLen)
	if gbErr != nil {
		return nil, gbErr
	}
	return dst, nil
}

func decodeRGBAWithOpts(src []byte, maxPixels int64, autorot bool) (DecodedImage, error) {
	return DecodeRGBAScaled(src, maxPixels, 0, 0, autorot)
}

// DecodeRGBAScaled decodes src into RGBA pixels with optional Lanczos3 resize and EXIF autorotation.
func DecodeRGBAScaled(src []byte, maxPixels int64, targetW, targetH int, autorot bool) (DecodedImage, error) {
	if err := InitVips(); err != nil {
		return DecodedImage{}, err
	}
	if len(src) == 0 {
		return DecodedImage{}, fmt.Errorf("empty image buffer")
	}
	var outW, outH, outAlpha, outOrient C.int
	var outICC, outMem unsafe.Pointer
	var outICCLen, outLen C.size_t
	autorotFlag := C.int(0)
	if autorot {
		autorotFlag = 1
	}
	rc := C.img_vips_decode_rgba_full(
		unsafe.Pointer(&src[0]),
		C.size_t(len(src)),
		C.int64_t(maxPixels),
		autorotFlag,
		C.int(targetW),
		C.int(targetH),
		&outW,
		&outH,
		&outAlpha,
		&outOrient,
		&outICC,
		&outICCLen,
		&outMem,
		&outLen,
	)
	if outICC != nil {
		defer C.img_g_free(outICC)
	}
	if rc != 0 {
		msg := C.GoString(C.img_vips_last_error())
		C.img_vips_clear_error()
		return DecodedImage{}, fmt.Errorf("decode failed (%d): %s", int(rc), msg)
	}
	defer C.img_g_free(outMem)
	var icc []byte
	if outICC != nil && outICCLen > 0 {
		iccBuf, iccErr := goBytes(outICC, outICCLen)
		if iccErr != nil {
			return DecodedImage{}, iccErr
		}
		icc = iccBuf
	}
	rgba, gbErr := goBytes(outMem, outLen)
	if gbErr != nil {
		return DecodedImage{}, gbErr
	}
	return DecodedImage{
		W:           int(outW),
		H:           int(outH),
		HasAlpha:    outAlpha != 0,
		Orientation: int(outOrient),
		ICCProfile:  icc,
		RGBA:        rgba,
	}, nil
}

// EncodeRaster encodes raw UCHAR pixel memory (2=LA, 3=RGB, 4=RGBA bands) into PNG, JPEG, WebP, or TIFF.
func EncodeRaster(pixels []byte, w, h, bands int, format string, quality int, lossless bool, iccProfile []byte) ([]byte, error) {
	return encodeRasterBands(pixels, w, h, bands, bands, format, quality, lossless, iccProfile)
}

// EncodeRasterBandSelect encodes pixels laid out with srcBands bands per pixel, shrinking to
// dstBands (a band-count prefix, e.g. 4->3 for RGBA->RGB) on the libvips side before saving.
func EncodeRasterBandSelect(pixels []byte, w, h, srcBands, dstBands int, format string, quality int, lossless bool, iccProfile []byte) ([]byte, error) {
	if dstBands <= 0 || dstBands > srcBands {
		return nil, fmt.Errorf("invalid band selection %d->%d", srcBands, dstBands)
	}
	return encodeRasterBands(pixels, w, h, srcBands, dstBands, format, quality, lossless, iccProfile)
}

func encodeRasterBands(pixels []byte, w, h, srcBands, dstBands int, format string, quality int, lossless bool, iccProfile []byte) ([]byte, error) {
	if err := InitVips(); err != nil {
		return nil, err
	}
	if len(pixels) == 0 || len(pixels) != w*h*srcBands {
		return nil, fmt.Errorf("pixel buffer size mismatch (%d != %dx%dx%d)", len(pixels), w, h, srcBands)
	}
	var fmtCode C.int
	switch format {
	case "png":
		fmtCode = 0
		if quality < 0 {
			quality = 5
		}
	case "jpeg":
		fmtCode = 1
		if quality <= 0 {
			quality = 95
		}
	case "webp":
		if lossless {
			fmtCode = 3
		} else {
			fmtCode = 2
			if quality <= 0 {
				quality = 95
			}
		}
	case "tiff":
		fmtCode = 4
	default:
		return nil, fmt.Errorf("unsupported raster encode format %q", format)
	}

	var iccPtr unsafe.Pointer
	var iccLen C.size_t
	if len(iccProfile) > 0 {
		iccPtr = unsafe.Pointer(&iccProfile[0])
		iccLen = C.size_t(len(iccProfile))
	}
	var outBuf unsafe.Pointer
	var outLen C.size_t
	rc := C.img_vips_encode_raster(
		unsafe.Pointer(&pixels[0]),
		C.size_t(len(pixels)),
		C.int(w),
		C.int(h),
		C.int(srcBands),
		C.int(dstBands),
		fmtCode,
		C.int(quality),
		iccPtr,
		iccLen,
		&outBuf,
		&outLen,
	)
	if rc != 0 {
		msg := C.GoString(C.img_vips_last_error())
		C.img_vips_clear_error()
		return nil, fmt.Errorf("encode %s failed (%d): %s", format, int(rc), msg)
	}
	defer C.img_g_free(outBuf)
	dst, gbErr := goBytes(outBuf, outLen)
	if gbErr != nil {
		return nil, gbErr
	}
	return dst, nil
}

// DecodeRGBA decodes src into uncompressed RGBA bytes (mainly for test assertions).
func DecodeRGBA(src []byte, maxPixels int64) (DecodedImage, error) {
	return decodeRGBAWithOpts(src, maxPixels, false)
}

// AutorotateDecodeRGBA decodes src, applies EXIF orientation transpose, and returns upright RGBA bytes.
func AutorotateDecodeRGBA(src []byte, maxPixels int64) (DecodedImage, error) {
	return decodeRGBAWithOpts(src, maxPixels, true)
}

// ErrNoAlpha reports that the decoded image carries no alpha band.
var ErrNoAlpha = errors.New("image has no alpha channel")

// DecodeAlpha decodes only the alpha band of src into a w*h single-channel
// buffer. Masks only ever consume alpha, so this avoids materializing the 4x
// larger RGBA pixel plane for them.
func DecodeAlpha(src []byte, maxPixels int64) (alpha []byte, w, h int, err error) {
	if err := InitVips(); err != nil {
		return nil, 0, 0, err
	}
	if len(src) == 0 {
		return nil, 0, 0, fmt.Errorf("empty image buffer")
	}
	var outW, outH C.int
	var outMem unsafe.Pointer
	var outLen C.size_t
	rc := C.img_vips_decode_alpha(
		unsafe.Pointer(&src[0]),
		C.size_t(len(src)),
		C.int64_t(maxPixels),
		&outW,
		&outH,
		&outMem,
		&outLen,
	)
	if rc == -3 {
		return nil, 0, 0, ErrNoAlpha
	}
	if rc != 0 {
		msg := C.GoString(C.img_vips_last_error())
		C.img_vips_clear_error()
		return nil, 0, 0, fmt.Errorf("alpha decode failed (%d): %s", int(rc), msg)
	}
	defer C.img_g_free(outMem)
	dst, gbErr := goBytes(outMem, outLen)
	if gbErr != nil {
		return nil, 0, 0, gbErr
	}
	return dst, int(outW), int(outH), nil
}

// HeaderInfo describes image metadata read from the container header, without decoding pixels.
type HeaderInfo struct {
	W, H        int // stored (pre-EXIF-rotation) dimensions
	Pages       int
	HasAlpha    bool
	Orientation int // EXIF orientation 1..8, 1 when absent
}

// UprightSize returns the dimensions after EXIF autorotation (orientations 5-8 swap axes).
func (hi HeaderInfo) UprightSize() (int, int) {
	if hi.Orientation >= 5 && hi.Orientation <= 8 {
		return hi.H, hi.W
	}
	return hi.W, hi.H
}

// ProbeHeader inspects image dimensions, page count, alpha flag and EXIF orientation via libvips without full pixel decode.
func ProbeHeader(src []byte, maxPixels int64) (HeaderInfo, error) {
	if err := InitVips(); err != nil {
		return HeaderInfo{}, err
	}
	if len(src) == 0 {
		return HeaderInfo{}, fmt.Errorf("empty image buffer")
	}
	var cw, ch, cpages, calpha, corient C.int
	rc := C.img_vips_probe_header(
		unsafe.Pointer(&src[0]),
		C.size_t(len(src)),
		C.int64_t(maxPixels),
		&cw,
		&ch,
		&cpages,
		&calpha,
		&corient,
	)
	if rc != 0 {
		msg := C.GoString(C.img_vips_last_error())
		C.img_vips_clear_error()
		return HeaderInfo{}, fmt.Errorf("probe failed (%d): %s", int(rc), msg)
	}
	return HeaderInfo{
		W:           int(cw),
		H:           int(ch),
		Pages:       int(cpages),
		HasAlpha:    calpha != 0,
		Orientation: int(corient),
	}, nil
}

// ResizeRGBA resizes an RGBA UCHAR pixel buffer to dstW x dstH using Lanczos3.
func ResizeRGBA(pixels []byte, srcW, srcH, dstW, dstH int) ([]byte, error) {
	if err := InitVips(); err != nil {
		return nil, err
	}
	if len(pixels) == 0 || len(pixels) != srcW*srcH*4 || dstW <= 0 || dstH <= 0 {
		return nil, fmt.Errorf("invalid resize arguments")
	}
	if srcW == dstW && srcH == dstH {
		cp := make([]byte, len(pixels))
		copy(cp, pixels)
		return cp, nil
	}
	var outMem unsafe.Pointer
	var outLen C.size_t
	rc := C.img_vips_resize_rgba(
		unsafe.Pointer(&pixels[0]),
		C.size_t(len(pixels)),
		C.int(srcW),
		C.int(srcH),
		C.int(dstW),
		C.int(dstH),
		&outMem,
		&outLen,
	)
	if rc != 0 {
		msg := C.GoString(C.img_vips_last_error())
		C.img_vips_clear_error()
		return nil, fmt.Errorf("resize failed (%d): %s", int(rc), msg)
	}
	defer C.img_g_free(outMem)
	dst, gbErr := goBytes(outMem, outLen)
	if gbErr != nil {
		return nil, gbErr
	}
	return dst, nil
}
