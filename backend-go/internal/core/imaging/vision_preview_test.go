package imaging

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"math"
	"os"
	"path/filepath"
	"testing"
)

func makeTestPNG(w, h int, alpha uint8) []byte {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetNRGBA(x, y, color.NRGBA{R: 40, G: 120, B: 220, A: alpha})
		}
	}
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return buf.Bytes()
}

func TestEncodeVisionPreviewOpaqueAndAlpha(t *testing.T) {
	t.Parallel()
	opaque := makeTestPNG(64, 32, 255)
	resOpaque, err := EncodeVisionPreview(opaque, "test.png", "image/png", 32, 1048576, 100_000_000, "")
	if err != nil {
		t.Fatalf("opaque preview failed: %v", err)
	}
	if resOpaque.MimeType != "image/jpeg" || resOpaque.Width != 32 || resOpaque.Height != 16 || resOpaque.SourceWidth != 64 || resOpaque.SourceHeight != 32 || resOpaque.SourceHasAlpha {
		t.Fatalf("unexpected opaque preview: %+v", resOpaque)
	}

	alpha := makeTestPNG(40, 40, 128)
	resAlpha, err := EncodeVisionPreview(alpha, "alpha.png", "image/png", 20, 1048576, 100_000_000, "")
	if err != nil {
		t.Fatalf("alpha preview failed: %v", err)
	}
	if resAlpha.MimeType != "image/png" || resAlpha.Width != 20 || resAlpha.Height != 20 || !resAlpha.SourceHasAlpha {
		t.Fatalf("unexpected alpha preview: %+v", resAlpha)
	}
}

func TestEncodeVisionPreviewOversizedMatchesFullDecodeReference(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "testdata", "golden", "exif_orientation.json"))
	if err != nil {
		t.Fatalf("read exif_orientation.json: %v", err)
	}
	var golden exifOrientationGoldenFile
	if err := json.Unmarshal(raw, &golden); err != nil {
		t.Fatalf("parse exif_orientation.json: %v", err)
	}
	const maxPixels = 100_000_000
	const maxSide = 4

	for _, tc := range golden.Cases {
		jpegBytes, err := base64.StdEncoding.DecodeString(tc.JPEGB64)
		if err != nil {
			t.Fatalf("orientation %d decode b64: %v", tc.Orientation, err)
		}
		probe, err := ProbeVisionImage(jpegBytes, "exif.jpg", "image/jpeg", maxSide, maxPixels)
		if err != nil {
			t.Fatalf("orientation %d probe: %v", tc.Orientation, err)
		}
		upW, upH := probe.UprightSize()
		if upW != tc.UprightSize[0] || upH != tc.UprightSize[1] {
			t.Fatalf("orientation %d probe upright=%dx%d want %dx%d", tc.Orientation, upW, upH, tc.UprightSize[0], tc.UprightSize[1])
		}

		res, err := EncodeVisionPreviewProbed(jpegBytes, probe, maxSide, 1<<20, maxPixels, "")
		if err != nil {
			t.Fatalf("orientation %d preview: %v", tc.Orientation, err)
		}
		if res.SourceWidth != tc.UprightSize[0] || res.SourceHeight != tc.UprightSize[1] {
			t.Fatalf("orientation %d source=%dx%d want %dx%d", tc.Orientation, res.SourceWidth, res.SourceHeight, tc.UprightSize[0], tc.UprightSize[1])
		}

		// Reference: the previous pipeline (full decode, then scaled decode from the same bytes).
		upright, err := AutorotateDecodeRGBA(jpegBytes, maxPixels)
		if err != nil {
			t.Fatalf("orientation %d full decode: %v", tc.Orientation, err)
		}
		ratio := math.Min(float64(maxSide)/float64(upright.W), float64(maxSide)/float64(upright.H))
		fitW := max(1, int(math.Round(float64(upright.W)*ratio)))
		fitH := max(1, int(math.Round(float64(upright.H)*ratio)))
		ref, err := DecodeRGBAScaled(jpegBytes, maxPixels, fitW, fitH, true)
		if err != nil {
			t.Fatalf("orientation %d reference scaled decode: %v", tc.Orientation, err)
		}
		if res.Width != ref.W || res.Height != ref.H {
			t.Fatalf("orientation %d preview=%dx%d reference=%dx%d", tc.Orientation, res.Width, res.Height, ref.W, ref.H)
		}
	}
}

func TestEncodeRasterJPEGFromRGBA(t *testing.T) {
	opaque := makeTestPNG(16, 8, 255)
	decoded, err := DecodeRGBA(opaque, 100_000_000)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	encoded, err := EncodeRaster(decoded.RGBA, decoded.W, decoded.H, 4, "jpeg", 90, false, nil)
	if err != nil {
		t.Fatalf("encode jpeg from rgba: %v", err)
	}
	back, err := DecodeRGBA(encoded, 100_000_000)
	if err != nil {
		t.Fatalf("decode jpeg: %v", err)
	}
	if back.W != decoded.W || back.H != decoded.H {
		t.Fatalf("roundtrip size=%dx%d want %dx%d", back.W, back.H, decoded.W, decoded.H)
	}
	if back.HasAlpha {
		t.Fatalf("jpeg roundtrip unexpectedly has alpha")
	}
}
