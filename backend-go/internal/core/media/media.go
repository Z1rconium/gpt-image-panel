package media

import (
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"mime"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/cdn"
)

const (
	ThumbnailExtension   = ".webp"
	ThumbnailContentType = "image/webp"
	MaskExtension        = ".png"
	MaskContentType      = "image/png"
)

var (
	ImageFileExtensions = map[string]bool{
		".svg":  true,
		".avif": true,
		".bmp":  true,
		".gif":  true,
		".heic": true,
		".heif": true,
		".ico":  true,
		".jpg":  true,
		".jpeg": true,
		".png":  true,
		".tif":  true,
		".tiff": true,
		".webp": true,
	}

	ImageExtensionFormats = map[string]string{
		".svg":  "svg",
		".avif": "avif",
		".bmp":  "bmp",
		".gif":  "gif",
		".heic": "heif",
		".heif": "heif",
		".ico":  "ico",
		".jpg":  "jpeg",
		".jpeg": "jpeg",
		".png":  "png",
		".tif":  "tiff",
		".tiff": "tiff",
		".webp": "webp",
	}

	ImageFormatContentTypes = map[string]string{
		"svg":  "image/svg+xml",
		"avif": "image/avif",
		"bmp":  "image/bmp",
		"gif":  "image/gif",
		"heif": "image/heif",
		"ico":  "image/x-icon",
		"jpeg": "image/jpeg",
		"png":  "image/png",
		"tiff": "image/tiff",
		"webp": "image/webp",
	}
)

// ImageContentTypeForFilename returns the stable MIME type for an image filename.
func ImageContentTypeForFilename(filename string) string {
	ext := strings.ToLower(filepath.Ext(filename))
	if imgFmt, ok := ImageExtensionFormats[ext]; ok {
		return ImageFormatContentTypes[imgFmt]
	}
	if guessed := mime.TypeByExtension(ext); guessed != "" {
		mediaType, _, _ := strings.Cut(guessed, ";")
		return strings.TrimSpace(mediaType)
	}
	return "application/octet-stream"
}

// GenerateImageID returns a random RFC 4122 UUIDv4 string.
func GenerateImageID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// GenerateStableImageID computes the deterministic UUIDv5 matching Python's generate_stable_image_id.
func GenerateStableImageID(unitID string, imageIndex int) string {
	// RFC 4122 URL namespace: 6ba7b811-9dad-11d1-80b4-00c04fd430c8
	ns := [16]byte{0x6b, 0xa7, 0xb8, 0x11, 0x9d, 0xad, 0x11, 0xd1, 0x80, 0xb4, 0x00, 0xc0, 0x4f, 0xd4, 0x30, 0xc8}
	h := sha1.New()
	h.Write(ns[:])
	h.Write([]byte(fmt.Sprintf("gpt-image-panel:%s:%d", unitID, imageIndex)))
	sum := h.Sum(nil)
	var b [16]byte
	copy(b[:], sum[:16])
	b[6] = (b[6] & 0x0f) | 0x50 // version 5
	b[8] = (b[8] & 0x3f) | 0x80 // RFC 4122 variant
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// SafePath validates filename is a flat basename with an allowed extension inside baseDir.
func SafePath(filename, baseDir string, allowedSuffixes map[string]bool) (string, bool) {
	if filename == "" ||
		strings.ContainsRune(filename, '\x00') ||
		strings.Contains(filename, "/") ||
		strings.Contains(filename, `\`) ||
		filename == "." || filename == ".." {
		return "", false
	}
	if filepath.Base(filename) != filename {
		return "", false
	}
	ext := strings.ToLower(filepath.Ext(filename))
	if !allowedSuffixes[ext] {
		return "", false
	}

	root, err := filepath.Abs(baseDir)
	if err != nil {
		return "", false
	}
	if resolvedRoot, err := filepath.EvalSymlinks(root); err == nil {
		root = resolvedRoot
	}
	target := filepath.Join(root, filename)
	if resolvedTarget, err := filepath.EvalSymlinks(target); err == nil {
		target = resolvedTarget
	}
	rel, err := filepath.Rel(root, target)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", false
	}
	return target, true
}

// SafeImagePath resolves a safe image file path inside imagesDir.
func SafeImagePath(imagesDir, filename string) (string, bool) {
	return SafePath(filename, imagesDir, ImageFileExtensions)
}

// SafeThumbnailPath resolves a safe thumbnail file path inside thumbsDir.
func SafeThumbnailPath(thumbsDir, filename string) (string, bool) {
	return SafePath(filename, thumbsDir, map[string]bool{ThumbnailExtension: true})
}

// SafeMaskPath resolves a safe mask file path inside masksDir.
func SafeMaskPath(masksDir, filename string) (string, bool) {
	return SafePath(filename, masksDir, map[string]bool{MaskExtension: true})
}

// ThumbnailFilenameForImage matches backend/app/repositories/thumbnails.py thumbnail_filename_for_image.
func ThumbnailFilenameForImage(filename string) (string, bool) {
	if filename == "" ||
		strings.ContainsRune(filename, '\x00') ||
		strings.Contains(filename, "/") ||
		strings.Contains(filename, `\`) ||
		filepath.Base(filename) != filename {
		return "", false
	}
	ext := strings.ToLower(filepath.Ext(filename))
	if !ImageFileExtensions[ext] {
		return "", false
	}

	stem := strings.TrimSuffix(filename, filepath.Ext(filename))
	var b strings.Builder
	b.Grow(len(stem))
	for _, r := range stem {
		if unicode.IsLetter(r) || unicode.IsNumber(r) || r == '-' || r == '_' || r == '.' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	safeStem := strings.Trim(b.String(), "._")
	if safeStem == "" {
		safeStem = "image"
	}
	runes := []rune(safeStem)
	if len(runes) > 80 {
		safeStem = string(runes[:80])
	}

	sum := sha256.Sum256([]byte(filename))
	digest := hex.EncodeToString(sum[:])[:12]
	return safeStem + "-" + digest + ThumbnailExtension, true
}

// ImageURLForFilename returns the public or relative image URL matching Python image_url_for_filename.
func ImageURLForFilename(cfg *config.Config, filename string, now time.Time) (string, bool) {
	if cfg == nil {
		return "", false
	}
	if _, ok := SafeImagePath(cfg.ImagesDir, filename); !ok {
		return "", false
	}
	if cfg.PublicImageBaseURL != "" {
		signed, err := cdn.SignedMediaURL(cfg.PublicImageBaseURL, filename, cfg.CDNSigningSecret, cfg.CDNURLTTLSeconds, now)
		if err != nil {
			return "", false
		}
		return signed, true
	}
	return "/api/image/" + cdn.QuotePathSegment(filename), true
}

// ThumbnailURLForFilename returns the public or relative thumbnail URL matching Python thumbnail_url_for_filename.
func ThumbnailURLForFilename(cfg *config.Config, filename string, now time.Time) (string, bool) {
	if cfg == nil {
		return "", false
	}
	if _, ok := SafeImagePath(cfg.ImagesDir, filename); !ok {
		return "", false
	}
	thumbName, ok := ThumbnailFilenameForImage(filename)
	if !ok {
		return "", false
	}
	if cfg.PublicThumbnailBaseURL != "" {
		signed, err := cdn.SignedMediaURL(cfg.PublicThumbnailBaseURL, thumbName, cfg.CDNSigningSecret, cfg.CDNURLTTLSeconds, now)
		if err != nil {
			return "", false
		}
		return signed, true
	}
	return "/api/thumb/" + cdn.QuotePathSegment(filename), true
}
