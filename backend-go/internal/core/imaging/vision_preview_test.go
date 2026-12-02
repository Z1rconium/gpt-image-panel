package imaging

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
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
