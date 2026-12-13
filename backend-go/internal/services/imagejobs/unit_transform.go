package imagejobs

import (
	"context"
	"encoding/base64"
	"fmt"
	"strings"
	"time"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/imaging"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/media"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/upstream"
)

func buildPreviewDataURL(mimeType string, imgBytes []byte) string {
	buf := make([]byte, 0, len("data:")+len(mimeType)+len(";base64,")+base64.StdEncoding.EncodedLen(len(imgBytes)))
	buf = append(buf, "data:"...)
	buf = append(buf, mimeType...)
	buf = append(buf, ";base64,"...)
	buf = base64.StdEncoding.AppendEncode(buf, imgBytes)
	return string(buf)
}

func buildPreviewDataURLFromB64(mimeType, b64 string) string {
	buf := make([]byte, 0, len("data:")+len(mimeType)+len(";base64,")+len(b64))
	buf = append(buf, "data:"...)
	buf = append(buf, mimeType...)
	buf = append(buf, ";base64,"...)
	buf = append(buf, b64...)
	return string(buf)
}

func (e *unitExecution) settleArtifact(
	ctx context.Context,
	idx, total int,
	art upstream.RawImageArtifact,
	duration, completedAt string,
	nVal int,
	maxBytes, maxPixels int64,
) (map[string]any, error) {
	cfg := e.svc.cfgStore.Load()
	imgBytes := art.Bytes
	imageID := e.stableImageID(idx)
	if imageID == "" {
		imageID = media.GenerateImageID()
	}
	ext := art.FormatExtension
	if ext == "" {
		ext = "png"
	}
	filename := imageID + "." + ext
	detectedFormat := art.DetectedFormat

	entryMeta := make(map[string]any, len(art.Metadata)+10)
	for k, v := range art.Metadata {
		entryMeta[k] = v
	}
	var actualSize *[2]int
	if art.Width > 0 && art.Height > 0 {
		actualSize = &[2]int{art.Width, art.Height}
	}
	sentPrompt := art.SentPrompt
	if sentPrompt == "" {
		sentPrompt = e.genReq.Prompt
	}
	entryMeta["diagnostics"] = upstream.ImageDiagnostics(
		e.genReq, art.APIPath, e.promptGuard, sentPrompt,
		art.RevisedPrompt, art.ReportedSize, art.ReportedQuality, actualSize,
	)

	// P1-5: post-processing re-acquires its pixel weight before executing —
	// the upstream call's reservation was released when that call returned.
	// The whole settle phase's peak is reserved up front (chroma and
	// paste-back never hold partial reservations while waiting), and the
	// weight is released once these bytes are no longer referenced below.
	postPixels := int64(max(0, art.Width)) * int64(max(0, art.Height))
	if e.operation == "edit" && e.editMaskSource != nil && (e.editReq == nil || e.editReq.PasteBack == nil || *e.editReq.PasteBack) && len(e.editImageSources) > 0 {
		if pbPixels := int64(max(0, e.editImageSources[0].Width)) * int64(max(0, e.editImageSources[0].Height)); pbPixels > postPixels {
			postPixels = pbPixels
		}
	}
	releasePost, rerr := e.svc.upstream.ReservePostProcessing(ctx, postPixels)
	if rerr != nil {
		return nil, &upstream.UpstreamImageDownloadError{Message: rerr.Error(), Err: rerr}
	}
	defer releasePost()

	chromaMode := ""
	if e.operation != "edit" && strings.HasPrefix(e.genReq.Background, "chroma_") {
		chromaMode = e.genReq.Background
	}
	if chromaMode != "" {
		e.session.Progress("chroma_removal", fmt.Sprintf("Removing solid background (%d/%d)", idx+1, total))
		cStart := time.Now()
		outBytes, cStatus, cerr := imaging.RemoveChromaBackground(imgBytes, chromaMode, maxPixels)
		e.stageTimer.ObserveSince("chroma_removal", cStart)
		if cerr != nil {
			return nil, &upstream.UpstreamImageDownloadError{Message: cerr.Error(), Err: cerr}
		}
		imgBytes = outBytes
		entryMeta["chroma_status"] = cStatus
		if cStatus == "applied" {
			detectedFormat = "png"
			filename = imageID + ".png"
		}
	}

	knownW, knownH := art.Width, art.Height
	if e.operation == "edit" && e.editMaskSource != nil && e.editReq != nil && (e.editReq.PasteBack == nil || *e.editReq.PasteBack) && len(e.editImageSources) > 0 {
		e.session.Progress("paste_back", fmt.Sprintf("Pasting masked edit (%d/%d)", idx+1, total))
		pbOpts := imaging.PasteBackOptions{
			OutputFormat:      e.editReq.OutputFormat,
			OutputCompression: e.editReq.OutputCompression,
			Background:        e.editReq.Background,
		}
		pStart := time.Now()
		outBytes, pbStatus, pMeta, perr := imaging.PasteBackFile(imgBytes, e.editImageSources[0].TempPath, e.editMaskSource.TempPath, pbOpts, maxFileBytesLimit(cfg, maxBytes), maxPixels)
		e.stageTimer.ObserveSince("paste_back", pStart)
		if perr != nil {
			return nil, &upstream.UpstreamImageDownloadError{Message: perr.Error(), Err: perr}
		}
		imgBytes = outBytes
		for k, v := range pMeta {
			entryMeta[k] = v
		}
		if df := imaging.DetectImageFormat(imgBytes); df != "" {
			detectedFormat = df
			if de := upstream.DetectedFormatExtensions[df]; de != "" {
				filename = imageID + "." + de
			}
		}
		if !strings.HasPrefix(pbStatus, "skipped:") {
			if hdr, herr := imaging.ProbeHeader(imgBytes, maxPixels); herr == nil && hdr.W > 0 && hdr.H > 0 {
				knownW, knownH = hdr.W, hdr.H
			} else {
				knownW, knownH = 0, 0
			}
		}
	}

	if int64(len(imgBytes)) > maxBytes {
		return nil, &upstream.UpstreamImageDownloadError{Message: fmt.Sprintf("Processed image too large: %d bytes (max %d)", len(imgBytes), maxBytes)}
	}
	if detectedFormat != "" {
		entryMeta["output_format"] = detectedFormat
	}
	if e.operation == "edit" {
		if e.editMaskApplied {
			entryMeta["mask_applied"] = true
		}
		if e.editMaskCoverage != nil {
			entryMeta["mask_coverage"] = *e.editMaskCoverage
		}
		if e.editMarkupApplied {
			entryMeta["markup_applied"] = true
		}
	}
	entryMeta["duration"] = duration
	entryMeta["completed_at"] = completedAt
	entryMeta["n"] = nVal

	saveMsg := "Saving generated images"
	if e.operation == "edit" {
		saveMsg = "Saving edited images"
	}
	e.session.Progress("saving_images", fmt.Sprintf("%s (%d/%d)", saveMsg, idx+1, total))
	if e.svc.settleBlockHook != nil {
		e.svc.settleBlockHook(ctx)
	}
	// P1-1: the final image reference commit re-checks the claim fence
	// (claim token, lease validity, parent not cancelled) in the same write
	// transaction, so a worker that lost the unit can no longer publish a
	// result another owner would duplicate.
	saveStart := time.Now()
	saved, err := e.svc.gallery.AddValidatedToGalleryFenced(ctx, e.svc.store.UnitCommitFence(e.unitID, e.claimToken), imgBytes, imageID, e.genReq.Prompt, e.genReq.Size, filename, detectedFormat, knownW, knownH, entryMeta)
	e.stageTimer.ObserveSince("gallery_save", saveStart)
	if err != nil {
		return nil, err
	}
	return GalleryEntryJobResult(cfg, saved), nil
}

func maxFileBytesLimit(cfg *config.Config, fallback int64) int64 {
	if cfg != nil && cfg.MaxFileSizeMB > 0 {
		return int64(cfg.MaxFileSizeMB) * 1024 * 1024
	}
	return fallback
}
