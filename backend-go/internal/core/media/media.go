package media

import (
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"mime"
	"os"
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

	thumbnailSuffixes = map[string]bool{ThumbnailExtension: true}
	maskSuffixes      = map[string]bool{MaskExtension: true}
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

func isContainedPath(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	return err == nil && rel != "." && rel != ".." &&
		!strings.HasPrefix(rel, ".."+string(filepath.Separator)) &&
		!filepath.IsAbs(rel)
}

// ResolveSafeDir normalizes and resolves symlinks on baseDir once for repeated path checks.
func ResolveSafeDir(baseDir string) (string, bool) {
	root, err := filepath.Abs(baseDir)
	if err != nil {
		return "", false
	}
	if resolvedRoot, err := filepath.EvalSymlinks(root); err == nil {
		root = resolvedRoot
	}
	return root, true
}

// SafePathInResolvedDir validates filename against an already-resolved base directory,
// returning (resolvedPath, safeOK, isRegularFile) with a single Lstat syscall for regular or missing files.
func SafePathInResolvedDir(resolvedRoot, filename string, allowedSuffixes map[string]bool) (string, bool, bool) {
	if resolvedRoot == "" ||
		filename == "" ||
		strings.ContainsRune(filename, '\x00') ||
		strings.Contains(filename, "/") ||
		strings.Contains(filename, `\`) ||
		filename == "." || filename == ".." {
		return "", false, false
	}
	if filepath.Base(filename) != filename {
		return "", false, false
	}
	ext := strings.ToLower(filepath.Ext(filename))
	if !allowedSuffixes[ext] {
		return "", false, false
	}

	target := filepath.Join(resolvedRoot, filename)
	info, err := os.Lstat(target)
	if err == nil {
		if info.Mode()&os.ModeSymlink == 0 {
			return target, true, info.Mode().IsRegular()
		}
		resolvedTarget, symErr := filepath.EvalSymlinks(target)
		if symErr != nil || !isContainedPath(resolvedRoot, resolvedTarget) {
			return "", false, false
		}
		statInfo, statErr := os.Stat(resolvedTarget)
		return resolvedTarget, true, statErr == nil && statInfo.Mode().IsRegular()
	}
	if os.IsNotExist(err) {
		if !isContainedPath(resolvedRoot, target) {
			return "", false, false
		}
		return target, true, false
	}
	if resolvedTarget, symErr := filepath.EvalSymlinks(target); symErr == nil {
		target = resolvedTarget
	}
	if !isContainedPath(resolvedRoot, target) {
		return "", false, false
	}
	statInfo, statErr := os.Stat(target)
	return target, true, statErr == nil && statInfo.Mode().IsRegular()
}

// SafeImagePathInResolvedDir validates an image filename against a pre-resolved images directory.
func SafeImagePathInResolvedDir(resolvedImagesDir, filename string) (string, bool) {
	p, ok, _ := SafePathInResolvedDir(resolvedImagesDir, filename, ImageFileExtensions)
	return p, ok
}

// SafeThumbnailPathInResolvedDir validates a thumbnail filename against a pre-resolved thumbnails directory.
func SafeThumbnailPathInResolvedDir(resolvedThumbsDir, filename string) (string, bool, bool) {
	return SafePathInResolvedDir(resolvedThumbsDir, filename, thumbnailSuffixes)
}

// SafePath validates filename is a flat basename with an allowed extension inside baseDir.
func SafePath(filename, baseDir string, allowedSuffixes map[string]bool) (string, bool) {
	root, ok := ResolveSafeDir(baseDir)
	if !ok {
		return "", false
	}
	target, safeOK, _ := SafePathInResolvedDir(root, filename, allowedSuffixes)
	return target, safeOK
}

// SafeImagePath resolves a safe image file path inside imagesDir.
func SafeImagePath(imagesDir, filename string) (string, bool) {
	return SafePath(filename, imagesDir, ImageFileExtensions)
}

// SafeThumbnailPath resolves a safe thumbnail file path inside thumbsDir.
func SafeThumbnailPath(thumbsDir, filename string) (string, bool) {
	return SafePath(filename, thumbsDir, thumbnailSuffixes)
}

// SafeMaskPath resolves a safe mask file path inside masksDir.
func SafeMaskPath(masksDir, filename string) (string, bool) {
	return SafePath(filename, masksDir, maskSuffixes)
}

// resolvedDirOr prefers the config snapshot's pre-resolved directory and falls
// back to resolving on demand (configs built outside Load in tests/fixtures).
func resolvedDirOr(resolved, raw string) string {
	if resolved != "" {
		return resolved
	}
	root, ok := ResolveSafeDir(raw)
	if !ok {
		return ""
	}
	return root
}

// ResolvedMediaDirs returns the canonical images and thumbnails roots from cfg
// without re-running filepath.EvalSymlinks on every request.
func ResolvedMediaDirs(cfg *config.Config) (imagesDir, thumbsDir string) {
	if cfg == nil {
		return "", ""
	}
	return resolvedDirOr(cfg.ResolvedImagesDir, cfg.ImagesDir), resolvedDirOr(cfg.ResolvedThumbnailsDir, cfg.ThumbnailsDir)
}

// SafeImagePathForConfig is SafeImagePath using the snapshot's resolved images dir.
func SafeImagePathForConfig(cfg *config.Config, filename string) (string, bool) {
	root := resolvedDirOr(cfg.ResolvedImagesDir, cfg.ImagesDir)
	if root == "" {
		return "", false
	}
	p, ok, _ := SafePathInResolvedDir(root, filename, ImageFileExtensions)
	return p, ok
}

// SafeImageFileForConfig validates filename against the resolved images dir and
// reports whether the resolved target is a regular file in a single stat pass.
func SafeImageFileForConfig(cfg *config.Config, filename string) (string, bool, bool) {
	if cfg == nil {
		return "", false, false
	}
	root := resolvedDirOr(cfg.ResolvedImagesDir, cfg.ImagesDir)
	if root == "" {
		return "", false, false
	}
	return SafePathInResolvedDir(root, filename, ImageFileExtensions)
}

// SafeThumbnailPathForConfig is SafeThumbnailPath using the snapshot's resolved
// thumbnails dir, also reporting whether the target is a regular file so callers
// do not need a second stat.
func SafeThumbnailPathForConfig(cfg *config.Config, filename string) (string, bool, bool) {
	root := resolvedDirOr(cfg.ResolvedThumbnailsDir, cfg.ThumbnailsDir)
	if root == "" {
		return "", false, false
	}
	return SafePathInResolvedDir(root, filename, thumbnailSuffixes)
}

// SafeMaskPathForConfig is SafeMaskPath using the snapshot's resolved masks dir.
func SafeMaskPathForConfig(cfg *config.Config, filename string) (string, bool) {
	root := resolvedDirOr(cfg.ResolvedMasksDir, cfg.MasksDir)
	if root == "" {
		return "", false
	}
	p, ok, _ := SafePathInResolvedDir(root, filename, maskSuffixes)
	return p, ok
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

func imageURLForSafeFilename(cfg *config.Config, filename string, now time.Time) (string, bool) {
	if cfg.PublicImageBaseURL != "" {
		signed, err := cdn.SignedMediaURL(cfg.PublicImageBaseURL, filename, cfg.CDNSigningSecret, cfg.CDNURLTTLSeconds, now)
		if err != nil {
			return "", false
		}
		return signed, true
	}
	return "/api/image/" + cdn.QuotePathSegment(filename), true
}

func thumbnailURLForSafeFilename(cfg *config.Config, filename, thumbName string, now time.Time) (string, bool) {
	if cfg.PublicThumbnailBaseURL != "" {
		signed, err := cdn.SignedMediaURL(cfg.PublicThumbnailBaseURL, thumbName, cfg.CDNSigningSecret, cfg.CDNURLTTLSeconds, now)
		if err != nil {
			return "", false
		}
		return signed, true
	}
	return "/api/thumb/" + cdn.QuotePathSegment(filename), true
}

// MediaURLsForValidatedFilename returns image and thumbnail URLs for a filename already validated against ImagesDir.
func MediaURLsForValidatedFilename(cfg *config.Config, filename string, now time.Time) (*string, *string) {
	if cfg == nil {
		return nil, nil
	}
	var imgURLPtr, thumbURLPtr *string
	if u, ok := imageURLForSafeFilename(cfg, filename, now); ok {
		imgURLPtr = &u
	}
	if cfg.PublicThumbnailBaseURL != "" {
		if thumbName, ok := ThumbnailFilenameForImage(filename); ok {
			if u, ok := thumbnailURLForSafeFilename(cfg, filename, thumbName, now); ok {
				thumbURLPtr = &u
			}
		}
	} else {
		// Relative /api/thumb/{filename} URLs do not embed the thumbnail hash; filename is already validated.
		u := "/api/thumb/" + cdn.QuotePathSegment(filename)
		thumbURLPtr = &u
	}
	return imgURLPtr, thumbURLPtr
}

// ImageURLForFilename returns the public or relative image URL matching Python image_url_for_filename.
func ImageURLForFilename(cfg *config.Config, filename string, now time.Time) (string, bool) {
	if cfg == nil {
		return "", false
	}
	if _, ok := SafeImagePath(cfg.ImagesDir, filename); !ok {
		return "", false
	}
	return imageURLForSafeFilename(cfg, filename, now)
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
	return thumbnailURLForSafeFilename(cfg, filename, thumbName, now)
}
