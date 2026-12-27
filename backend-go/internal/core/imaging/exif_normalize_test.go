package imaging

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func exifJPEGForNormalizeTest(t *testing.T, orientation int) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "testdata", "golden", "exif_orientation.json"))
	if err != nil {
		t.Fatalf("read EXIF golden: %v", err)
	}
	var golden exifOrientationGoldenFile
	if err := json.Unmarshal(raw, &golden); err != nil {
		t.Fatalf("parse EXIF golden: %v", err)
	}
	for _, tc := range golden.Cases {
		if tc.Orientation == orientation {
			data, err := base64.StdEncoding.DecodeString(tc.JPEGB64)
			if err != nil {
				t.Fatalf("decode EXIF JPEG: %v", err)
			}
			return data
		}
	}
	t.Fatalf("orientation %d not found", orientation)
	return nil
}

func TestInspectRasterValidAndTruncated(t *testing.T) {
	pixels := make([]byte, 32*24*4)
	for i := 3; i < len(pixels); i += 4 {
		pixels[i] = 255
	}
	valid, err := EncodeRaster(pixels, 32, 24, 4, "png", 6, false, nil)
	if err != nil {
		t.Fatalf("encode valid PNG: %v", err)
	}
	w, h, err := InspectRaster(valid, 100_000)
	if err != nil || w != 32 || h != 24 {
		t.Fatalf("valid InspectRaster = %dx%d, %v", w, h, err)
	}
	truncated := valid[:len(valid)/2]
	if _, _, err := InspectRaster(truncated, 100_000); err == nil {
		t.Fatal("truncated raster passed full streaming decode")
	}
}

func TestNormalizeEXIFReservationsAndOriginalPreservation(t *testing.T) {
	raw := exifJPEGForNormalizeTest(t, 6)
	header, err := ProbeHeader(raw, 100_000)
	if err != nil {
		t.Fatalf("probe source: %v", err)
	}

	t.Run("success releases decode and commits output", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "oriented.jpg")
		if err := os.WriteFile(path, raw, 0o640); err != nil {
			t.Fatal(err)
		}
		var reservedInput, reservedPixels, additional, previous, normalized int64
		released := false
		inputReleased := false
		format, w, h, size, err := ValidateAndNormalizeImageFile(context.Background(), path, "oriented.jpg", "image/jpeg", NormalizeImageFileOptions{
			MaxPixels: 100_000,
			ReserveInputBytes: func(_ context.Context, bytes int64) (func(), error) {
				reservedInput += bytes
				return func() { inputReleased = true }, nil
			},
			ReserveDecodedPixels: func(_ context.Context, pixels int64) (func(), error) {
				reservedPixels = pixels
				return func() { released = true }, nil
			},
			ReserveOutputBytes: func(_ context.Context, n int64) error {
				additional = n
				return nil
			},
			CommitOutputBytes: func(_ context.Context, oldSize, newSize int64) error {
				previous, normalized = oldSize, newSize
				return nil
			},
		})
		if err != nil {
			t.Fatalf("normalize: %v", err)
		}
		if format != "jpeg" || w != header.H || h != header.W || size <= 0 {
			t.Fatalf("unexpected normalized result %s %dx%d %d", format, w, h, size)
		}
		if reservedInput != int64(len(raw)) || !inputReleased {
			t.Fatalf("input reservation bytes=%d released=%v", reservedInput, inputReleased)
		}
		if reservedPixels != int64(header.W)*int64(header.H) || !released {
			t.Fatalf("decode reservation pixels=%d released=%v", reservedPixels, released)
		}
		if additional != size || previous != int64(len(raw)) || normalized != size {
			t.Fatalf("output accounting additional=%d previous=%d normalized=%d size=%d", additional, previous, normalized, size)
		}
		assertNoNormalizeTempFiles(t, filepath.Dir(path))
	})

	t.Run("input reservation failure preserves original", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "oriented.jpg")
		if err := os.WriteFile(path, raw, 0o644); err != nil {
			t.Fatal(err)
		}
		wantErr := errors.New("input capacity rejected")
		decodeCalled := false
		_, _, _, _, err := ValidateAndNormalizeImageFile(context.Background(), path, "oriented.jpg", "image/jpeg", NormalizeImageFileOptions{
			MaxPixels: 100_000,
			ReserveInputBytes: func(_ context.Context, _ int64) (func(), error) {
				return nil, wantErr
			},
			ReserveDecodedPixels: func(_ context.Context, _ int64) (func(), error) {
				decodeCalled = true
				return func() {}, nil
			},
		})
		if !errors.Is(err, wantErr) || decodeCalled {
			t.Fatalf("error=%v decodeCalled=%v", err, decodeCalled)
		}
		assertFileBytes(t, path, raw)
		assertNoNormalizeTempFiles(t, filepath.Dir(path))
	})

	t.Run("decode reservation failure preserves original", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "oriented.jpg")
		if err := os.WriteFile(path, raw, 0o644); err != nil {
			t.Fatal(err)
		}
		wantErr := errors.New("decode capacity rejected")
		outputCalled := false
		inputReleased := false
		_, _, _, _, err := ValidateAndNormalizeImageFile(context.Background(), path, "oriented.jpg", "image/jpeg", NormalizeImageFileOptions{
			MaxPixels: 100_000,
			ReserveInputBytes: func(_ context.Context, _ int64) (func(), error) {
				return func() { inputReleased = true }, nil
			},
			ReserveDecodedPixels: func(_ context.Context, _ int64) (func(), error) {
				return nil, wantErr
			},
			ReserveOutputBytes: func(_ context.Context, _ int64) error {
				outputCalled = true
				return nil
			},
		})
		if !errors.Is(err, wantErr) || outputCalled || !inputReleased {
			t.Fatalf("error=%v outputCalled=%v inputReleased=%v", err, outputCalled, inputReleased)
		}
		assertFileBytes(t, path, raw)
		assertNoNormalizeTempFiles(t, filepath.Dir(path))
	})

	t.Run("output reservation failure preserves original", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "oriented.jpg")
		if err := os.WriteFile(path, raw, 0o644); err != nil {
			t.Fatal(err)
		}
		wantErr := errors.New("disk capacity rejected")
		_, _, _, _, err := ValidateAndNormalizeImageFile(context.Background(), path, "oriented.jpg", "image/jpeg", NormalizeImageFileOptions{
			MaxPixels: 100_000,
			ReserveOutputBytes: func(_ context.Context, _ int64) error {
				return wantErr
			},
		})
		if !errors.Is(err, wantErr) {
			t.Fatalf("error=%v want %v", err, wantErr)
		}
		assertFileBytes(t, path, raw)
		assertNoNormalizeTempFiles(t, filepath.Dir(path))
	})

	t.Run("output commit failure restores original", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "oriented.jpg")
		if err := os.WriteFile(path, raw, 0o644); err != nil {
			t.Fatal(err)
		}
		wantErr := errors.New("reservation commit failed")
		_, _, _, _, err := ValidateAndNormalizeImageFile(context.Background(), path, "oriented.jpg", "image/jpeg", NormalizeImageFileOptions{
			MaxPixels: 100_000,
			ReserveOutputBytes: func(_ context.Context, _ int64) error {
				return nil
			},
			CommitOutputBytes: func(_ context.Context, _, _ int64) error {
				return wantErr
			},
		})
		if !errors.Is(err, wantErr) {
			t.Fatalf("error=%v want %v", err, wantErr)
		}
		assertFileBytes(t, path, raw)
		assertNoNormalizeTempFiles(t, filepath.Dir(path))
	})

	t.Run("post encode byte cap preserves original", func(t *testing.T) {
		// Find a golden orientation whose quality-95 rewrite grows. This
		// distinguishes the post-encode check from the pre-read input check.
		for orientation := 2; orientation <= 8; orientation++ {
			candidate := exifJPEGForNormalizeTest(t, orientation)
			dir := t.TempDir()
			path := filepath.Join(dir, "oriented.jpg")
			if err := os.WriteFile(path, candidate, 0o644); err != nil {
				t.Fatal(err)
			}
			_, _, _, normalizedSize, err := ValidateAndNormalizeImageFile(context.Background(), path, "oriented.jpg", "image/jpeg", NormalizeImageFileOptions{MaxPixels: 100_000})
			if err != nil {
				t.Fatalf("orientation %d normalize: %v", orientation, err)
			}
			if normalizedSize <= int64(len(candidate)) {
				continue
			}
			if err := os.WriteFile(path, candidate, 0o644); err != nil {
				t.Fatal(err)
			}
			_, _, _, _, err = ValidateAndNormalizeImageFile(context.Background(), path, "oriented.jpg", "image/jpeg", NormalizeImageFileOptions{
				MaxPixels: 100_000,
				MaxBytes:  int64(len(candidate)),
			})
			if !errors.Is(err, ErrImageExceedsByteLimit) {
				t.Fatalf("orientation %d error=%v, want byte limit (raw=%d normalized=%d)", orientation, err, len(candidate), normalizedSize)
			}
			assertFileBytes(t, path, candidate)
			assertNoNormalizeTempFiles(t, dir)
			return
		}
		t.Fatal("no growing EXIF fixture found for post-encode cap test")
	})
}

func assertFileBytes(t *testing.T, path string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(want) {
		t.Fatalf("original file changed: got %d bytes want %d", len(got), len(want))
	}
}

func assertNoNormalizeTempFiles(t *testing.T, dir string) {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(dir, ".image-normalize-*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) != 0 {
		t.Fatalf("temporary normalization files remain: %v", matches)
	}
}
