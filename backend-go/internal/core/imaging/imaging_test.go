package imaging

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/png"
	"math"
	"os"
	"path/filepath"
	"testing"
)

type generatedGoldenFile struct {
	Cases []struct {
		Case            string `json:"case"`
		Filename        string `json:"filename"`
		ContentType     string `json:"content_type"`
		DataB64         string `json:"data_b64"`
		Valid           bool   `json:"valid"`
		DetectedFormat  string `json:"detected_format"`
		ValidatedFormat string `json:"validated_format"`
		Dimensions      []int  `json:"dimensions"`
		Error           string `json:"error"`
	} `json:"cases"`
}

func TestGeneratedMediaGoldenVectors(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "testdata", "golden", "generated_media.json"))
	if err != nil {
		t.Fatalf("read generated_media.json: %v", err)
	}
	var golden generatedGoldenFile
	if err := json.Unmarshal(raw, &golden); err != nil {
		t.Fatalf("parse generated_media.json: %v", err)
	}

	const maxSVGBytes = 50 * 1024 * 1024
	const maxPixels = 100_000_000

	for _, tc := range golden.Cases {
		t.Run(tc.Case, func(t *testing.T) {
			data, err := base64.StdEncoding.DecodeString(tc.DataB64)
			if err != nil {
				t.Fatalf("decode b64: %v", err)
			}
			gotFmt, w, h, err := ValidateGeneratedImageBytes(data, tc.Filename, tc.ContentType, maxSVGBytes, maxPixels)
			if tc.Valid {
				if err != nil {
					t.Fatalf("expected valid, got err=%v", err)
				}
				if gotFmt != tc.ValidatedFormat {
					t.Fatalf("format=%q want %q", gotFmt, tc.ValidatedFormat)
				}
				if len(tc.Dimensions) == 2 && (w != tc.Dimensions[0] || h != tc.Dimensions[1]) {
					t.Fatalf("dims=(%d,%d) want (%d,%d)", w, h, tc.Dimensions[0], tc.Dimensions[1])
				}
			} else {
				if err == nil {
					t.Fatalf("expected error %q, got valid %q (%dx%d)", tc.Error, gotFmt, w, h)
				}
				if tc.Error != "" && err.Error() != tc.Error {
					t.Fatalf("err=%q want %q", err.Error(), tc.Error)
				}
			}
		})
	}
}

type spikeManifest struct {
	Cases []struct {
		Name              string `json:"name"`
		File              string `json:"file"`
		ExpectOK          bool   `json:"expect_ok"`
		MaxPixelsOverride int64  `json:"max_pixels_override"`
		RefThumb          string `json:"ref_thumb"`
		RefWidth          int    `json:"ref_width"`
		RefHeight         int    `json:"ref_height"`
		RefHasAlpha       bool   `json:"ref_has_alpha"`
	} `json:"cases"`
}

func computeSSIMAndPSNR(a, b DecodedImage, rgbOnly bool) (ssim, psnr float64, maxDiff int) {
	if a.W != b.W || a.H != b.H {
		return 0, 0, 255
	}
	n := a.W * a.H
	if n == 0 {
		return 1, 99, 0
	}
	channels := 3
	if !rgbOnly && (a.HasAlpha || b.HasAlpha) {
		channels = 4
	}
	var sumSq, sumA, sumB, sumAA, sumBB, sumAB float64
	samples := float64(n * channels)
	for i := 0; i < n; i++ {
		for c := 0; c < channels; c++ {
			va := float64(a.RGBA[i*4+c])
			vb := float64(b.RGBA[i*4+c])
			if d := int(math.Abs(va - vb)); d > maxDiff {
				maxDiff = d
			}
			sumSq += (va - vb) * (va - vb)
			sumA += va
			sumB += vb
			sumAA += va * va
			sumBB += vb * vb
			sumAB += va * vb
		}
	}
	mse := sumSq / samples
	if mse == 0 {
		psnr = 99.99
	} else {
		psnr = 10.0 * math.Log10((255.0*255.0)/mse)
	}
	muA, muB := sumA/samples, sumB/samples
	varA, varB := math.Max(0, sumAA/samples-muA*muA), math.Max(0, sumBB/samples-muB*muB)
	covAB := sumAB/samples - muA*muB
	c1, c2 := (0.01*255.0)*(0.01*255.0), (0.03*255.0)*(0.03*255.0)
	ssim = ((2*muA*muB + c1) * (2*covAB + c2)) / ((muA*muA + muB*muB + c1) * (varA + varB + c2))
	return ssim, psnr, maxDiff
}

func TestCorpusThumbnailParity(t *testing.T) {
	t.Parallel()

	corpusDir := filepath.Join("..", "..", "..", "testdata", "spike_corpus")
	raw, err := os.ReadFile(filepath.Join(corpusDir, "manifest.json"))
	if err != nil {
		t.Fatalf("read manifest.json: %v", err)
	}
	var manifest spikeManifest
	if err := json.Unmarshal(raw, &manifest); err != nil {
		t.Fatalf("parse manifest.json: %v", err)
	}

	for _, tc := range manifest.Cases {
		t.Run(tc.Name, func(t *testing.T) {
			maxPixels := int64(100_000_000)
			if tc.MaxPixelsOverride > 0 {
				maxPixels = tc.MaxPixelsOverride
			}
			webpBytes, w, h, hasAlpha, err := RenderThumbnailWebPFromFile(filepath.Join(corpusDir, tc.File), 512, 0, maxPixels)
			if !tc.ExpectOK {
				if err == nil {
					t.Fatalf("expected error for %s, got success (%dx%d)", tc.Name, w, h)
				}
				return
			}
			if err != nil {
				t.Fatalf("RenderThumbnailWebPFromFile(%s): %v", tc.Name, err)
			}
			if w != tc.RefWidth || h != tc.RefHeight {
				t.Fatalf("dims=%dx%d want %dx%d", w, h, tc.RefWidth, tc.RefHeight)
			}
			refBytes, err := os.ReadFile(filepath.Join(corpusDir, tc.RefThumb))
			if err != nil {
				t.Fatalf("read ref thumb: %v", err)
			}
			gotDec, err := DecodeRGBA(webpBytes, 100_000_000)
			if err != nil {
				t.Fatalf("decode got webp: %v", err)
			}
			refDec, err := DecodeRGBA(refBytes, 100_000_000)
			if err != nil {
				t.Fatalf("decode ref webp: %v", err)
			}
			switch tc.Name {
			case "palette_trns_png":
				if !hasAlpha {
					t.Fatalf("expected libvips to preserve palette tRNS alpha")
				}
				ssim, _, _ := computeSSIMAndPSNR(gotDec, refDec, true)
				if ssim < 0.99 {
					t.Fatalf("RGB SSIM=%.5f < 0.99", ssim)
				}
			case "png_16bit":
				if hasAlpha != tc.RefHasAlpha {
					t.Fatalf("alpha=%v want %v", hasAlpha, tc.RefHasAlpha)
				}
				var sumLuma float64
				for i := 0; i < gotDec.W*gotDec.H; i++ {
					sumLuma += float64(gotDec.RGBA[i*4])
				}
				meanLuma := sumLuma / float64(gotDec.W*gotDec.H)
				if meanLuma < 80 || meanLuma > 180 {
					t.Fatalf("meanLuma=%.2f out of [80, 180]", meanLuma)
				}
			case "cmyk_jpeg":
				if hasAlpha != tc.RefHasAlpha {
					t.Fatalf("alpha=%v want %v", hasAlpha, tc.RefHasAlpha)
				}
				ssim, _, _ := computeSSIMAndPSNR(gotDec, refDec, false)
				if ssim < 0.94 {
					t.Fatalf("CMYK SSIM=%.5f < 0.94", ssim)
				}
			default:
				if hasAlpha != tc.RefHasAlpha {
					t.Fatalf("alpha=%v want %v", hasAlpha, tc.RefHasAlpha)
				}
				ssim, psnr, _ := computeSSIMAndPSNR(gotDec, refDec, false)
				if ssim < 0.99 || psnr < 40.0 {
					t.Fatalf("SSIM=%.5f PSNR=%.2fdB below threshold", ssim, psnr)
				}
			}
		})
	}
}

func TestRenderSVGThumbnailSandboxed(t *testing.T) {
	t.Parallel()

	svg := []byte(`<svg xmlns="http://www.w3.org/2000/svg" width="1024" height="512"><rect width="1024" height="512" fill="#336699"/></svg>`)
	webp, err := RenderSVGThumbnailSandboxed(context.Background(), svg, 512, 1024*1024, 100_000_000, nil)
	if err != nil {
		t.Fatalf("RenderSVGThumbnailSandboxed: %v", err)
	}
	if DetectImageFormat(webp) != "webp" {
		t.Fatalf("expected webp output, got %q", DetectImageFormat(webp))
	}
	w, h, err := InspectRaster(webp, 100_000_000)
	if err != nil || w != 512 || h != 256 {
		t.Fatalf("svg thumb dims=(%d,%d) err=%v want 512x256", w, h, err)
	}

	unsafeSVG := []byte(`<svg xmlns="http://www.w3.org/2000/svg" width="100" height="100"><script>alert(1)</script></svg>`)
	if _, err := RenderSVGThumbnailSandboxed(context.Background(), unsafeSVG, 512, 1024*1024, 100_000_000, nil); err == nil {
		t.Fatal("expected unsafe SVG to be rejected before rendering")
	}
}

type exifOrientationGoldenFile struct {
	Cases []struct {
		Orientation         int              `json:"orientation"`
		DetectedOrientation int              `json:"detected_orientation"`
		RawSize             []int            `json:"raw_size"`
		UprightSize         []int            `json:"upright_size"`
		SwapsAxes           bool             `json:"swaps_axes"`
		JPEGB64             string           `json:"jpeg_b64"`
		UprightCornersRGB   map[string][]int `json:"upright_corners_rgb"`
	} `json:"cases"`
}

func TestExifOrientationGoldenVectors(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "testdata", "golden", "exif_orientation.json"))
	if err != nil {
		t.Fatalf("read exif_orientation.json: %v", err)
	}
	var golden exifOrientationGoldenFile
	if err := json.Unmarshal(raw, &golden); err != nil {
		t.Fatalf("parse exif_orientation.json: %v", err)
	}
	if len(golden.Cases) != 8 {
		t.Fatalf("expected 8 EXIF orientation cases, got %d", len(golden.Cases))
	}

	absDiff := func(a, b int) int {
		if a < b {
			return b - a
		}
		return a - b
	}

	for _, tc := range golden.Cases {
		jpegBytes, err := base64.StdEncoding.DecodeString(tc.JPEGB64)
		if err != nil {
			t.Fatalf("orientation %d decode b64: %v", tc.Orientation, err)
		}
		dec, err := AutorotateDecodeRGBA(jpegBytes, 100_000_000)
		if err != nil {
			t.Fatalf("orientation %d AutorotateDecodeRGBA: %v", tc.Orientation, err)
		}
		if dec.W != tc.UprightSize[0] || dec.H != tc.UprightSize[1] {
			t.Fatalf("orientation %d size=%dx%d want %dx%d", tc.Orientation, dec.W, dec.H, tc.UprightSize[0], tc.UprightSize[1])
		}
		corners := map[string][2]int{
			"top_left":     {0, 0},
			"top_right":    {dec.W - 1, 0},
			"bottom_left":  {0, dec.H - 1},
			"bottom_right": {dec.W - 1, dec.H - 1},
		}
		for name, pt := range corners {
			want := tc.UprightCornersRGB[name]
			idx := (pt[1]*dec.W + pt[0]) * 4
			for c := 0; c < 3; c++ {
				if d := absDiff(int(dec.RGBA[idx+c]), want[c]); d > 2 {
					t.Fatalf("orientation %d %s[%d]=%d want %d (diff=%d)", tc.Orientation, name, c, dec.RGBA[idx+c], want[c], d)
				}
			}
		}

		// Also verify RenderThumbnailWebP produces the expected upright orientation dimensions.
		_, tw, th, _, err := RenderThumbnailWebP(jpegBytes, 512, 100_000_000)
		if err != nil {
			t.Fatalf("orientation %d RenderThumbnailWebP: %v", tc.Orientation, err)
		}
		if tw != tc.UprightSize[0] || th != tc.UprightSize[1] {
			t.Fatalf("orientation %d thumb=%dx%d want %dx%d", tc.Orientation, tw, th, tc.UprightSize[0], tc.UprightSize[1])
		}
	}
}

func TestThumbnailFastPathAndLimits(t *testing.T) {
	t.Parallel()

	makePNG := func(w, h int, rgba bool, alpha byte) []byte {
		if rgba {
			img := image.NewNRGBA(image.Rect(0, 0, w, h))
			for y := 0; y < h; y++ {
				for x := 0; x < w; x++ {
					off := y*img.Stride + x*4
					img.Pix[off+0] = byte(x)
					img.Pix[off+1] = byte(y)
					img.Pix[off+2] = byte(x ^ y)
					img.Pix[off+3] = alpha
				}
			}
			var buf bytes.Buffer
			if err := png.Encode(&buf, img); err != nil {
				t.Fatalf("png.Encode: %v", err)
			}
			return buf.Bytes()
		}
		rawRGB := make([]byte, w*h*3)
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				off := (y*w + x) * 3
				rawRGB[off+0] = byte(x)
				rawRGB[off+1] = byte(y)
				rawRGB[off+2] = byte(x + y)
			}
		}
		encoded, err := EncodeRaster(rawRGB, w, h, 3, "png", 1, false, nil)
		if err != nil {
			t.Fatalf("EncodeRaster png: %v", err)
		}
		return encoded
	}

	// 1. 2048x2048 RGB PNG
	rgbPNG := makePNG(2048, 2048, false, 255)
	webpRGB, w, h, hasAlpha, err := RenderThumbnailWebP(rgbPNG, 512, 100_000_000)
	if err != nil || w != 512 || h != 512 || hasAlpha || DetectImageFormat(webpRGB) != "webp" {
		t.Fatalf("rgb png thumb=(%dx%d alpha=%v fmt=%q err=%v)", w, h, hasAlpha, DetectImageFormat(webpRGB), err)
	}

	// 2. 2048x2048 Opaque RGBA PNG strips alpha
	opaquePNG := makePNG(2048, 2048, true, 255)
	webpOp, w, h, hasAlpha, err := RenderThumbnailWebP(opaquePNG, 512, 100_000_000)
	if err != nil || w != 512 || h != 512 || hasAlpha || DetectImageFormat(webpOp) != "webp" {
		t.Fatalf("opaque rgba png thumb=(%dx%d alpha=%v fmt=%q err=%v)", w, h, hasAlpha, DetectImageFormat(webpOp), err)
	}

	// 3. 2048x2048 Translucent RGBA PNG preserves alpha
	transPNG := makePNG(2048, 2048, true, 180)
	webpTr, w, h, hasAlpha, err := RenderThumbnailWebP(transPNG, 512, 100_000_000)
	if err != nil || w != 512 || h != 512 || !hasAlpha || DetectImageFormat(webpTr) != "webp" {
		t.Fatalf("translucent rgba png thumb=(%dx%d alpha=%v fmt=%q err=%v)", w, h, hasAlpha, DetectImageFormat(webpTr), err)
	}

	// 4. JPEG downscale
	rawRGB := make([]byte, 2048*1024*3)
	for i := range rawRGB {
		rawRGB[i] = byte(i * 31)
	}
	jpegSrc, err := EncodeRaster(rawRGB, 2048, 1024, 3, "jpeg", 90, false, nil)
	if err != nil {
		t.Fatalf("EncodeRaster jpeg: %v", err)
	}
	webpJPG, w, h, hasAlpha, err := RenderThumbnailWebP(jpegSrc, 512, 100_000_000)
	if err != nil || w != 512 || h != 256 || hasAlpha || DetectImageFormat(webpJPG) != "webp" {
		t.Fatalf("jpeg thumb=(%dx%d alpha=%v fmt=%q err=%v)", w, h, hasAlpha, DetectImageFormat(webpJPG), err)
	}

	// 5. WebP downscale (RGB & RGBA opaque strip)
	webpSrcRGB, err := EncodeRaster(rawRGB, 2048, 1024, 3, "webp", 90, false, nil)
	if err != nil {
		t.Fatalf("EncodeRaster webp rgb: %v", err)
	}
	webpOutRGB, w, h, hasAlpha, err := RenderThumbnailWebP(webpSrcRGB, 512, 100_000_000)
	if err != nil || w != 512 || h != 256 || hasAlpha || DetectImageFormat(webpOutRGB) != "webp" {
		t.Fatalf("webp rgb thumb=(%dx%d alpha=%v fmt=%q err=%v)", w, h, hasAlpha, DetectImageFormat(webpOutRGB), err)
	}
	rawRGBA := make([]byte, 1024*1024*4)
	for i := 0; i < 1024*1024; i++ {
		rawRGBA[i*4+0] = byte(i)
		rawRGBA[i*4+1] = byte(i >> 2)
		rawRGBA[i*4+2] = byte(i >> 4)
		rawRGBA[i*4+3] = 255
	}
	webpSrcRGBA, err := EncodeRaster(rawRGBA, 1024, 1024, 4, "webp", 90, false, nil)
	if err != nil {
		t.Fatalf("EncodeRaster webp rgba: %v", err)
	}
	webpOutRGBA, w, h, hasAlpha, err := RenderThumbnailWebP(webpSrcRGBA, 512, 100_000_000)
	if err != nil || w != 512 || h != 512 || hasAlpha || DetectImageFormat(webpOutRGBA) != "webp" {
		t.Fatalf("webp opaque rgba thumb=(%dx%d alpha=%v fmt=%q err=%v)", w, h, hasAlpha, DetectImageFormat(webpOutRGBA), err)
	}

	// 6. Decompression bomb rejection across PNG, JPEG, WebP
	for name, payload := range map[string][]byte{
		"png":  rgbPNG,
		"jpeg": jpegSrc,
		"webp": webpSrcRGB,
	} {
		if _, _, _, _, err := RenderThumbnailWebP(payload, 512, 100_000); err == nil {
			t.Fatalf("%s bomb expected error under maxPixels=100000", name)
		}
	}

	// 7. RenderThumbnailWebPFromFile & byte limit
	tmpFile := filepath.Join(t.TempDir(), "sample.png")
	if err := os.WriteFile(tmpFile, rgbPNG, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, _, _, err := RenderThumbnailWebPFromFile(tmpFile, 512, 10, 100_000_000); err == nil {
		t.Fatalf("expected file byte limit error")
	}
	fromFileOut, w, h, hasAlpha, err := RenderThumbnailWebPFromFile(tmpFile, 512, 50<<20, 100_000_000)
	if err != nil || w != 512 || h != 512 || hasAlpha || DetectImageFormat(fromFileOut) != "webp" {
		t.Fatalf("fromFile thumb=(%dx%d alpha=%v fmt=%q err=%v)", w, h, hasAlpha, DetectImageFormat(fromFileOut), err)
	}
}

func TestRenderThumbnailStreamingLargePNG(t *testing.T) {
	t.Parallel()

	// 4096x2048 exercises the streaming PNG downscale path (per-row horizontal
	// box+Lanczos into a 512-wide intermediate, then vertical pass).
	w, h := 4096, 2048
	pix := make([]byte, w*h*3)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			i := (y*w + x) * 3
			pix[i] = byte(x * 255 / w)
			pix[i+1] = byte(y * 255 / h)
			pix[i+2] = byte((x + y) % 256)
		}
	}
	pngBytes, err := EncodeRaster(pix, w, h, 3, "png", 6, false, nil)
	if err != nil {
		t.Fatalf("encode source png: %v", err)
	}
	webp, tw, th, hasAlpha, err := RenderThumbnailWebP(pngBytes, 512, 100_000_000)
	if err != nil {
		t.Fatalf("RenderThumbnailWebP: %v", err)
	}
	if tw != 512 || th != 256 {
		t.Fatalf("thumb dims=%dx%d want 512x256", tw, th)
	}
	if hasAlpha {
		t.Fatal("opaque PNG must not gain alpha")
	}
	dec, err := DecodeRGBA(webp, 100_000_000)
	if err != nil {
		t.Fatalf("decode thumb: %v", err)
	}
	// The horizontal gradient must survive: left third much darker than right third.
	var leftMean, rightMean float64
	for y := 0; y < dec.H; y++ {
		for x := 0; x < dec.W; x++ {
			v := float64(dec.RGBA[(y*dec.W+x)*4])
			if x < dec.W/3 {
				leftMean += v
			} else if x >= 2*dec.W/3 {
				rightMean += v
			}
		}
	}
	n := float64(dec.H * (dec.W / 3))
	if leftMean/n > rightMean/n/3 {
		t.Fatalf("gradient lost: left=%.1f right=%.1f", leftMean/n, rightMean/n)
	}
}
