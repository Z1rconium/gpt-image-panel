package media

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
)

type thumbnailGoldenFile struct {
	Cases []struct {
		Filename          string  `json:"filename"`
		ThumbnailFilename *string `json:"thumbnail_filename"`
	} `json:"cases"`
}

func TestThumbnailFilenameGoldenVectors(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "testdata", "golden", "thumbnail_filename.json"))
	if err != nil {
		t.Fatalf("read golden vectors: %v", err)
	}
	var golden thumbnailGoldenFile
	if err := json.Unmarshal(raw, &golden); err != nil {
		t.Fatalf("parse golden vectors: %v", err)
	}

	for _, tc := range golden.Cases {
		got, ok := ThumbnailFilenameForImage(tc.Filename)
		if tc.ThumbnailFilename == nil {
			if ok {
				t.Fatalf("filename=%q: expected invalid, got %q", tc.Filename, got)
			}
			continue
		}
		if !ok || got != *tc.ThumbnailFilename {
			t.Fatalf("filename=%q: got (%q, %v), want %q", tc.Filename, got, ok, *tc.ThumbnailFilename)
		}
	}
}

func TestSafePathsAndURLs(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	cfg := &config.Config{
		ImagesDir:              dir,
		ThumbnailsDir:          filepath.Join(dir, "thumbs"),
		MasksDir:               filepath.Join(dir, "masks"),
		PublicImageBaseURL:     "https://cdn.example.com/images",
		PublicThumbnailBaseURL: "https://cdn.example.com/thumbs",
		CDNSigningSecret:       strings.Repeat("k", 32),
		CDNURLTTLSeconds:       300,
	}

	if _, ok := SafeImagePath(dir, "../secret.png"); ok {
		t.Fatal("expected traversal path to be rejected")
	}
	if _, ok := SafeImagePath(dir, "ok.png"); !ok {
		t.Fatal("expected valid image filename to pass")
	}

	now := time.Unix(1700000000, 0).UTC()
	imgURL, ok := ImageURLForFilename(cfg, "ok.png", now)
	if !ok || !strings.HasPrefix(imgURL, "https://cdn.example.com/images/ok.png?exp=1700000300&sig=") {
		t.Fatalf("unexpected signed image URL: %q (%v)", imgURL, ok)
	}
	thumbURL, ok := ThumbnailURLForFilename(cfg, "ok.png", now)
	if !ok || !strings.HasPrefix(thumbURL, "https://cdn.example.com/thumbs/ok-") {
		t.Fatalf("unexpected signed thumb URL: %q (%v)", thumbURL, ok)
	}

	cfg.PublicImageBaseURL = ""
	cfg.PublicThumbnailBaseURL = ""
	relImg, ok := ImageURLForFilename(cfg, "my pic.png", now)
	if !ok || relImg != "/api/image/my%20pic.png" {
		t.Fatalf("unexpected relative image URL: %q (%v)", relImg, ok)
	}
	relThumb, ok := ThumbnailURLForFilename(cfg, "my pic.png", now)
	if !ok || relThumb != "/api/thumb/my%20pic.png" {
		t.Fatalf("unexpected relative thumb URL: %q (%v)", relThumb, ok)
	}
}
