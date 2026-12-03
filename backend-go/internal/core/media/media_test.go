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

func TestSafePathSymlinkContainment(t *testing.T) {
	t.Parallel()

	outsideDir := t.TempDir()
	outsideImg := filepath.Join(outsideDir, "outside.png")
	outsideThumb := filepath.Join(outsideDir, "outside.webp")
	if err := os.WriteFile(outsideImg, []byte("png"), 0o644); err != nil {
		t.Fatalf("write outside img: %v", err)
	}
	if err := os.WriteFile(outsideThumb, []byte("webp"), 0o644); err != nil {
		t.Fatalf("write outside thumb: %v", err)
	}

	baseDir := t.TempDir()
	imagesDir := filepath.Join(baseDir, "images")
	thumbsDir := filepath.Join(imagesDir, "thumbs")
	if err := os.MkdirAll(thumbsDir, 0o755); err != nil {
		t.Fatalf("mkdir thumbs: %v", err)
	}
	regularImg := filepath.Join(imagesDir, "regular.png")
	regularThumb := filepath.Join(thumbsDir, "regular.webp")
	if err := os.WriteFile(regularImg, []byte("png"), 0o644); err != nil {
		t.Fatalf("write regular img: %v", err)
	}
	if err := os.WriteFile(regularThumb, []byte("webp"), 0o644); err != nil {
		t.Fatalf("write regular thumb: %v", err)
	}

	if err := os.Symlink(outsideImg, filepath.Join(imagesDir, "escape.png")); err != nil {
		t.Skipf("symlinks unsupported: %v", err)
	}
	if err := os.Symlink(outsideThumb, filepath.Join(thumbsDir, "escape.webp")); err != nil {
		t.Fatalf("symlink thumb escape: %v", err)
	}
	if err := os.Symlink(regularImg, filepath.Join(imagesDir, "alias.png")); err != nil {
		t.Fatalf("symlink alias: %v", err)
	}
	if err := os.Symlink(filepath.Join(imagesDir, "nonexistent.png"), filepath.Join(imagesDir, "broken.png")); err != nil {
		t.Fatalf("symlink broken: %v", err)
	}

	if _, ok := SafeImagePath(imagesDir, "escape.png"); ok {
		t.Fatal("expected symlink escaping imagesDir to be rejected")
	}
	if _, ok := SafeThumbnailPath(thumbsDir, "escape.webp"); ok {
		t.Fatal("expected symlink escaping thumbsDir to be rejected")
	}
	if _, ok := SafeImagePath(imagesDir, "broken.png"); ok {
		t.Fatal("expected broken symlink to be rejected")
	}
	if _, ok := SafeImagePath(imagesDir, "alias.png"); !ok {
		t.Fatal("expected in-directory symlink to be accepted")
	}

	resolvedImgs, ok := ResolveSafeDir(imagesDir)
	if !ok {
		t.Fatal("ResolveSafeDir imagesDir failed")
	}
	resolvedThumbs, ok := ResolveSafeDir(thumbsDir)
	if !ok {
		t.Fatal("ResolveSafeDir thumbsDir failed")
	}

	if _, ok, isReg := SafePathInResolvedDir(resolvedImgs, "regular.png", ImageFileExtensions); !ok || !isReg {
		t.Fatalf("expected regular.png safe=true isReg=true, got (%v, %v)", ok, isReg)
	}
	if _, ok, isReg := SafePathInResolvedDir(resolvedImgs, "missing.png", ImageFileExtensions); !ok || isReg {
		t.Fatalf("expected missing.png safe=true isReg=false, got (%v, %v)", ok, isReg)
	}
	if _, ok, isReg := SafeThumbnailPathInResolvedDir(resolvedThumbs, "escape.webp"); ok || isReg {
		t.Fatalf("expected escape.webp rejected, got (%v, %v)", ok, isReg)
	}
}
