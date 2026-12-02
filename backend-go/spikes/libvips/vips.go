package vips_spike

/*
#cgo pkg-config: vips
#include <vips/vips.h>
#include <stdlib.h>

static int spike_vips_init() {
	if (VIPS_INIT("gpt-image-panel-spike") != 0) {
		return -1;
	}
	vips_concurrency_set(1);
	vips_cache_set_max(0);
	return 0;
}

static void spike_unref(VipsImage *img) {
	if (img != NULL) {
		g_object_unref(img);
	}
}

static int spike_vips_probe_buffer(const void *buf, size_t len, int *w, int *h, int *bands, int *pages) {
	VipsImage *img = vips_image_new_from_buffer(buf, len, "", "access", VIPS_ACCESS_SEQUENTIAL, NULL);
	if (img == NULL) {
		return -1;
	}
	*w = vips_image_get_width(img);
	*h = vips_image_get_height(img);
	*bands = vips_image_get_bands(img);
	int n_pages = 1;
	if (vips_image_get_typeof(img, "n-pages") != 0) {
		vips_image_get_int(img, "n-pages", &n_pages);
	}
	*pages = n_pages;
	g_object_unref(img);
	return 0;
}

static int spike_vips_thumbnail(const void *buf, size_t len, int max_side, int64_t max_pixels, void **out_buf, size_t *out_len, int *out_w, int *out_h, int *out_has_alpha) {
	// 1. Inspect header dimensions first to enforce decompression bomb guard.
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

	if (raw_w <= 0 || raw_h <= 0 || (int64_t)raw_w * (int64_t)raw_h > max_pixels) {
		vips_error("spike", "image exceeds pixel safety limit");
		return -2;
	}

	// 2. Decode (page 0 only for animated formats), autorotate, convert to sRGB, resize down with Lanczos3.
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
	img = rot;

	// 16-bit -> 8-bit via vips_msb (divides by 256 instead of clamping to 255)
	if (vips_image_get_format(img) == VIPS_FORMAT_USHORT) {
		VipsImage *msb = NULL;
		if (vips_msb(img, &msb, NULL) != 0) {
			g_object_unref(img);
			return -1;
		}
		g_object_unref(img);
		img = msb;
	}

	// Untagged CMYK JPEG (no ICC profile): match Pillow's naive RGB conversion
	// R = (255-C)*(255-K)/255, G = (255-M)*(255-K)/255, B = (255-Y)*(255-K)/255
	// Note: JPEG CMYK in libjpeg is inverted (255 - ink) or 0..255 depending on Adobe APP14;
	// libvips cmyk uses 0..255 ink amounts, wait: vips_colourspace uses lcms2 default CMYK profile.
	// Let's convert via vips_colourspace for ICC-tagged images and check untagged CMYK too.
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

	// Strip fully-opaque alpha channel (e.g. gifload always emits RGBA even for opaque GIFs)
	if (vips_image_hasalpha(img) && vips_image_get_bands(img) == 4) {
		VipsImage *alpha_band = NULL;
		if (vips_extract_band(img, &alpha_band, 3, NULL) == 0) {
			double min_alpha = 0.0;
			if (vips_min(alpha_band, &min_alpha, NULL) == 0 && min_alpha >= 254.5) {
				VipsImage *rgb = NULL;
				if (vips_extract_band(img, &rgb, 0, "n", 3, NULL) == 0) {
					g_object_unref(img);
					img = rgb;
				}
			}
			g_object_unref(alpha_band);
		}
	}

	int cur_w = vips_image_get_width(img);
	int cur_h = vips_image_get_height(img);
	if (cur_w > max_side || cur_h > max_side) {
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

static int spike_vips_decode_rgba(const void *buf, size_t len, int target_w, int target_h, int *out_w, int *out_h, int *out_has_alpha, void **out_mem, size_t *out_mem_len) {
	VipsImage *img = vips_image_new_from_buffer(buf, len, "", NULL);
	if (img == NULL) {
		return -1;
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

	int cur_w = vips_image_get_width(img);
	int cur_h = vips_image_get_height(img);
	if (target_w > 0 && target_h > 0 && (cur_w != target_w || cur_h != target_h)) {
		double xscale = (double)target_w / (double)cur_w;
		double yscale = (double)target_h / (double)cur_h;
		VipsImage *resized = NULL;
		if (vips_resize(img, &resized, xscale, "vscale", yscale, "kernel", VIPS_KERNEL_LANCZOS3, NULL) != 0) {
			g_object_unref(img);
			return -1;
		}
		g_object_unref(img);
		img = resized;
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

static int spike_vips_encode_png(const void *rgba, int w, int h, int bands, void **out_buf, size_t *out_len) {
	VipsImage *img = vips_image_new_from_memory(rgba, (size_t)w * (size_t)h * (size_t)bands, w, h, bands, VIPS_FORMAT_UCHAR);
	if (img == NULL) {
		return -1;
	}
	int rc = vips_pngsave_buffer(img, out_buf, out_len, "compression", 5, NULL);
	g_object_unref(img);
	return rc;
}

static void spike_g_free(void *ptr) {
	if (ptr != NULL) {
		g_free(ptr);
	}
}

static const char *spike_vips_last_error() {
	const char *err = vips_error_buffer();
	return err != NULL ? err : "unknown vips error";
}

static void spike_vips_clear_error() {
	vips_error_clear();
}
*/
import "C"
import (
	"fmt"
	"sync"
	"unsafe"
)

var vipsInitOnce sync.Once
var vipsInitErr error

func InitVips() error {
	vipsInitOnce.Do(func() {
		if C.spike_vips_init() != 0 {
			vipsInitErr = fmt.Errorf("vips init failed: %s", C.GoString(C.spike_vips_last_error()))
			C.spike_vips_clear_error()
		}
	})
	return vipsInitErr
}

type DecodedImage struct {
	W, H     int
	HasAlpha bool
	RGBA     []byte
}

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

	rc := C.spike_vips_thumbnail(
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
		msg := C.GoString(C.spike_vips_last_error())
		C.spike_vips_clear_error()
		return nil, 0, 0, false, fmt.Errorf("thumbnail failed (%d): %s", int(rc), msg)
	}
	defer C.spike_g_free(outBuf)
	result := C.GoBytes(outBuf, C.int(outLen))
	return result, int(outW), int(outH), outAlpha != 0, nil
}

func DecodeRGBA(src []byte, targetW, targetH int) (DecodedImage, error) {
	if err := InitVips(); err != nil {
		return DecodedImage{}, err
	}
	if len(src) == 0 {
		return DecodedImage{}, fmt.Errorf("empty image buffer")
	}
	var outW, outH, outAlpha C.int
	var outMem unsafe.Pointer
	var outLen C.size_t
	rc := C.spike_vips_decode_rgba(
		unsafe.Pointer(&src[0]),
		C.size_t(len(src)),
		C.int(targetW),
		C.int(targetH),
		&outW,
		&outH,
		&outAlpha,
		&outMem,
		&outLen,
	)
	if rc != 0 {
		msg := C.GoString(C.spike_vips_last_error())
		C.spike_vips_clear_error()
		return DecodedImage{}, fmt.Errorf("decode failed: %s", msg)
	}
	defer C.spike_g_free(outMem)
	return DecodedImage{
		W:        int(outW),
		H:        int(outH),
		HasAlpha: outAlpha != 0,
		RGBA:     C.GoBytes(outMem, C.int(outLen)),
	}, nil
}

func EncodePNG(pixels []byte, w, h, bands int) ([]byte, error) {
	if err := InitVips(); err != nil {
		return nil, err
	}
	var outBuf unsafe.Pointer
	var outLen C.size_t
	rc := C.spike_vips_encode_png(
		unsafe.Pointer(&pixels[0]),
		C.int(w),
		C.int(h),
		C.int(bands),
		&outBuf,
		&outLen,
	)
	if rc != 0 {
		msg := C.GoString(C.spike_vips_last_error())
		C.spike_vips_clear_error()
		return nil, fmt.Errorf("encode png failed: %s", msg)
	}
	defer C.spike_g_free(outBuf)
	return C.GoBytes(outBuf, C.int(outLen)), nil
}
