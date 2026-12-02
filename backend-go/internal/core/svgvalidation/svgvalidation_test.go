package svgvalidation

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

type svgGoldenFile struct {
	Cases []struct {
		Case   string `json:"case"`
		SVG    string `json:"svg"`
		Valid  bool   `json:"valid"`
		Width  int    `json:"width"`
		Height int    `json:"height"`
		Error  string `json:"error"`
	} `json:"cases"`
}

func TestSVGValidationGoldenVectors(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "testdata", "golden", "svg_validation.json"))
	if err != nil {
		t.Fatalf("read golden svg_validation.json: %v", err)
	}
	var golden svgGoldenFile
	if err := json.Unmarshal(raw, &golden); err != nil {
		t.Fatalf("parse golden svg_validation.json: %v", err)
	}

	v := NewValidator()
	const maxFileBytes = 50 * 1024 * 1024
	const maxPixels = 100_000_000

	for _, tc := range golden.Cases {
		t.Run(tc.Case, func(t *testing.T) {
			w, h, err := v.ValidateSVGBytes([]byte(tc.SVG), maxFileBytes, maxPixels)
			if tc.Valid {
				if err != nil {
					t.Fatalf("expected valid, got err=%v", err)
				}
				if w != tc.Width || h != tc.Height {
					t.Fatalf("dims=(%d,%d) want (%d,%d)", w, h, tc.Width, tc.Height)
				}
				// Verify cached second hit gives identical result.
				w2, h2, err2 := v.ValidateSVGBytes([]byte(tc.SVG), maxFileBytes, maxPixels)
				if err2 != nil || w2 != w || h2 != h {
					t.Fatalf("cached mismatch: (%d,%d,%v)", w2, h2, err2)
				}
			} else {
				if err == nil {
					t.Fatalf("expected error %q, got valid (%dx%d)", tc.Error, w, h)
				}
				if err.Error() != tc.Error {
					t.Fatalf("error=%q want %q", err.Error(), tc.Error)
				}
			}
		})
	}
}
