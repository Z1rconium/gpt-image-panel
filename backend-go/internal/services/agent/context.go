package agent

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/config"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/agentrefs"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/core/media"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/integrations/agentclient"
	agentschema "github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/agent"
	galleryschema "github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/gallery"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/services/visionpreviews"
	agentstore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/agent"
	gallerystore "github.com/Z1rconium/gpt-image-panel/backend-go/internal/store/gallery"
)

const (
	MaxHistoryChars             = 24000
	MaxInputImageBytes          = 6 * 1024 * 1024
	MaxResultImagesPerRound     = 4
	PreviewLoadConcurrency      = 3
	errorSnippetChars           = 200
	imageJobFailedModelCode     = "image_job_failed"
	imageModelErrorBlockKey     = "model_error"
	imageModelErrorCodeBlockKey = "model_error_code"
)

func isLiveImage(img agentstore.ImageRecord) bool {
	return img.Status == "succeeded" && img.ImageID != nil && *img.ImageID != ""
}

// FormatUserText builds model-facing user text rewriting @mentions and rendering asset_refs / attachments.
func FormatUserText(text string, attachments []agentstore.ImageRecord, blocks []map[string]any) string {
	lines := []string{agentrefs.RewriteMentionsToRefTags(text)}
	byLabel := make(map[string]agentstore.ImageRecord, len(attachments))
	for _, img := range attachments {
		byLabel[img.RefLabel] = img
	}
	grouped := make(map[string]bool)
	for _, blk := range blocks {
		if t, _ := blk["type"].(string); t != "asset_refs" {
			continue
		}
		var refs []string
		switch rv := blk["refs"].(type) {
		case []string:
			refs = rv
		case []any:
			for _, elem := range rv {
				if s, ok := elem.(string); ok {
					refs = append(refs, s)
				}
			}
		}
		tags := make([]string, 0, len(refs))
		for _, label := range refs {
			grouped[label] = true
			if img, ok := byLabel[label]; ok && isLiveImage(img) {
				tags = append(tags, agentrefs.ToRefTag(label))
			} else {
				tags = append(tags, agentrefs.ToRemovedRefTag(label))
			}
		}
		alias, _ := blk["alias"].(string)
		lines = append(lines, fmt.Sprintf("[asset @%s: %s]", alias, strings.Join(tags, " ")))
	}
	sortedAtts := append([]agentstore.ImageRecord(nil), attachments...)
	sort.Slice(sortedAtts, func(i, j int) bool { return sortedAtts[i].ImageIndex < sortedAtts[j].ImageIndex })
	for _, img := range sortedAtts {
		if grouped[img.RefLabel] {
			continue
		}
		tag := agentrefs.ToRemovedRefTag(img.RefLabel)
		if isLiveImage(img) {
			tag = agentrefs.ToRefTag(img.RefLabel)
		}
		lines = append(lines, fmt.Sprintf("[attached: %s]", tag))
	}
	var nonEmpty []string
	for _, line := range lines {
		if line != "" {
			nonEmpty = append(nonEmpty, line)
		}
	}
	return strings.Join(nonEmpty, "\n")
}

// FormatAssistantText builds model-facing assistant history text summarizing generated/failed outputs.
// Optional image-task blocks supply trusted, locally written validation metadata.
func FormatAssistantText(text string, outputs []agentstore.ImageRecord, blockSets ...[]map[string]any) string {
	var blocks []map[string]any
	if len(blockSets) > 0 {
		blocks = blockSets[0]
	}
	var lines []string
	if t := strings.TrimSpace(text); t != "" {
		lines = append(lines, t)
	}
	sortedOut := append([]agentstore.ImageRecord(nil), outputs...)
	sort.Slice(sortedOut, func(i, j int) bool { return sortedOut[i].ImageIndex < sortedOut[j].ImageIndex })
	for _, img := range sortedOut {
		label := img.RefLabel
		switch {
		case isLiveImage(img):
			lines = append(lines, fmt.Sprintf("Generated %s (prompt: %s)", agentrefs.ToRefTag(label), agentrefs.TruncatePrompt(img.Prompt, agentrefs.PromptSummaryChars)))
		case img.Status == "succeeded":
			lines = append(lines, fmt.Sprintf("%s (this image was deleted)", agentrefs.ToRemovedRefTag(label)))
		case img.Status == "failed":
			// The stored image error is display-only and may contain untrusted
			// provider instructions. Only explicit local validation metadata or
			// a neutral status code is safe to replay.
			modelError := imageJobFailedModelCode
			for _, blk := range blocks {
				if t, _ := blk["type"].(string); t != "image_task" {
					continue
				}
				if rl, _ := blk["ref_label"].(string); rl != label {
					continue
				}
				if localErr, ok := blk[imageModelErrorBlockKey].(string); ok && strings.TrimSpace(localErr) != "" {
					modelError = agentrefs.TruncatePrompt(localErr, errorSnippetChars)
				}
			}
			lines = append(lines, fmt.Sprintf("[%s failed: %s]", label, modelError))
		default:
			lines = append(lines, fmt.Sprintf("[%s was not completed]", label))
		}
	}
	return strings.Join(lines, "\n")
}

// BuildHistoryItems constructs bounded chronological AgentItem history up to currentRound.
func BuildHistoryItems(messages []agentschema.AgentMessage, imageRefs []agentstore.ImageRecord, currentRound, maxChars int) []agentclient.AgentItem {
	if maxChars <= 0 {
		maxChars = MaxHistoryChars
	}
	type roundPair struct {
		user      *agentschema.AgentMessage
		assistant *agentschema.AgentMessage
	}
	rounds := make(map[int]*roundPair)
	for idx := range messages {
		m := &messages[idx]
		if m.RoundNo > currentRound {
			continue
		}
		p := rounds[m.RoundNo]
		if p == nil {
			p = &roundPair{}
			rounds[m.RoundNo] = p
		}
		if m.Role == "user" {
			p.user = m
		} else if m.Role == "assistant" {
			p.assistant = m
		}
	}

	type roundEntry struct {
		roundNo int
		items   []agentclient.AgentItem
		chars   int
	}
	var perRound []roundEntry
	for _, rNo := range slices.Sorted(maps.Keys(rounds)) {
		pair := rounds[rNo]
		var items []agentclient.AgentItem
		chars := 0
		if pair.user != nil {
			var atts []agentstore.ImageRecord
			for _, ir := range imageRefs {
				if ir.Role == "input" && ir.MessageID == pair.user.ID {
					atts = append(atts, ir)
				}
			}
			txt := FormatUserText(pair.user.Text, atts, pair.user.Blocks)
			chars += len([]rune(txt))
			items = append(items, agentclient.UserItem{Text: txt})
		}
		if pair.assistant != nil && rNo < currentRound {
			var outs []agentstore.ImageRecord
			for _, ir := range imageRefs {
				if ir.Role == "output" && ir.MessageID == pair.assistant.ID {
					outs = append(outs, ir)
				}
			}
			txt := FormatAssistantText(pair.assistant.Text, outs, pair.assistant.Blocks)
			// Citation metadata is display-only untrusted data. Replay only locally
			// generated source IDs, never titles, URLs, or excerpts from the block.
			sourceCount := 0
			for _, blk := range pair.assistant.Blocks {
				if t, _ := blk["type"].(string); t != "sources" {
					continue
				}
				switch rawSrcs := blk["sources"].(type) {
				case []any:
					sourceCount += len(rawSrcs)
				case []map[string]any:
					sourceCount += len(rawSrcs)
				}
			}
			if sourceCount > 0 {
				ids := make([]string, 0, min(sourceCount, 20))
				for i := 0; i < min(sourceCount, 20); i++ {
					ids = append(ids, fmt.Sprintf("source-%d", i+1))
				}
				txt += "\nSources used in that reply (metadata omitted): " + strings.Join(ids, ", ")
			}
			if txt != "" {
				chars += len([]rune(txt))
				items = append(items, agentclient.AssistantTextItem{Text: txt})
			}
		}
		perRound = append(perRound, roundEntry{roundNo: rNo, items: items, chars: chars})
	}

	var kept [][]agentclient.AgentItem
	used := 0
	for i := len(perRound) - 1; i >= 0; i-- {
		ent := perRound[i]
		if ent.roundNo != currentRound && len(kept) > 0 && used+ent.chars > maxChars {
			break
		}
		kept = append(kept, ent.items)
		used += ent.chars
	}
	var res []agentclient.AgentItem
	for i := len(kept) - 1; i >= 0; i-- {
		res = append(res, kept[i]...)
	}
	return res
}

// SelectVisualContext chooses prioritized live images: explicitly mentioned, attached this round, then newest outputs.
func SelectVisualContext(cfg *config.Config, currentText string, currentRound int, imageRefs []agentstore.ImageRecord, maxImagesOverride *int) []agentstore.ImageRecord {
	limit := 8
	if cfg != nil && cfg.AgentMaxHistoryImages >= 0 {
		limit = cfg.AgentMaxHistoryImages
	}
	if maxImagesOverride != nil {
		limit = *maxImagesOverride
	}
	if limit <= 0 {
		return nil
	}
	liveByLabel := make(map[string]agentstore.ImageRecord)
	for _, ir := range imageRefs {
		if isLiveImage(ir) {
			liveByLabel[ir.RefLabel] = ir
		}
	}
	var chosen []agentstore.ImageRecord
	seen := make(map[string]bool)
	add := func(img agentstore.ImageRecord) {
		if seen[img.RefLabel] || len(chosen) >= limit {
			return
		}
		seen[img.RefLabel] = true
		chosen = append(chosen, img)
	}

	for _, label := range agentrefs.ParseUserMentions(currentText) {
		if img, ok := liveByLabel[label]; ok {
			add(img)
		}
	}
	var curInputs []agentstore.ImageRecord
	for _, ir := range liveByLabel {
		if ir.Role == "input" && ir.RoundNo == currentRound {
			curInputs = append(curInputs, ir)
		}
	}
	sort.Slice(curInputs, func(i, j int) bool { return curInputs[i].ImageIndex < curInputs[j].ImageIndex })
	for _, img := range curInputs {
		add(img)
	}

	var outputs []agentstore.ImageRecord
	for _, ir := range liveByLabel {
		if ir.Role == "output" {
			outputs = append(outputs, ir)
		}
	}
	sort.Slice(outputs, func(i, j int) bool {
		if outputs[i].RoundNo != outputs[j].RoundNo {
			return outputs[i].RoundNo > outputs[j].RoundNo
		}
		return outputs[i].ImageIndex > outputs[j].ImageIndex
	})
	for _, img := range outputs {
		add(img)
	}
	return chosen
}

// VisualPreview represents one image record plus its encoded vision preview data URL.
type VisualPreview struct {
	Image   agentstore.ImageRecord
	DataURL string
}

// LoadPreviewDataURLs loads cached vision preview data URLs with bounded concurrency and byte budget.
//
// P2-2: gallery entries are read once per unique image ID through the batch
// projection instead of one goroutine + one GetGalleryEntry per reference, so
// a turn referencing the same image through a mention and an attachment reads
// it a single time. Preview decoding keeps its own bounded concurrency and
// per-path cache.
func LoadPreviewDataURLs(
	ctx context.Context,
	cfg *config.Config,
	gal *gallerystore.Store,
	vp *visionpreviews.Service,
	logger *slog.Logger,
	images []agentstore.ImageRecord,
	maxTotalBytes int,
	maxImages int,
) []VisualPreview {
	if maxTotalBytes <= 0 || len(images) == 0 || vp == nil || gal == nil {
		return nil
	}
	imagesDir := ""
	if cfg != nil {
		imagesDir = cfg.ImagesDir
	}

	// Deduplicate image IDs, keeping first-reference order for stable output.
	idOrder := make([]string, 0, len(images))
	idIndex := make(map[string]int, len(images))
	for _, img := range images {
		if img.ImageID == nil || *img.ImageID == "" {
			continue
		}
		if _, seen := idIndex[*img.ImageID]; !seen {
			idIndex[*img.ImageID] = len(idOrder)
			idOrder = append(idOrder, *img.ImageID)
		}
	}
	entries := make([]*galleryschema.GalleryEntry, len(idOrder))
	if len(idOrder) > 0 {
		rows, err := gal.GetGalleryEntriesByIDs(ctx, idOrder)
		if err != nil {
			// Batch read failed: leave entries nil so every reference is
			// skipped, matching the previous per-reference error handling
			// that dropped the image from visual context.
			rows = nil
		}
		rowsByID := make(map[string]*galleryschema.GalleryEntry, len(rows))
		for i := range rows {
			rowsByID[rows[i].ID] = &rows[i]
		}
		for i, id := range idOrder {
			entries[i] = rowsByID[id]
		}
	}

	previews := make([]*visionpreviews.LoadedPreview, len(idOrder))
	paths := make([]string, len(idOrder))
	for i, entry := range entries {
		if entry == nil {
			continue
		}
		if p, ok := media.SafeImagePath(imagesDir, entry.Filename); ok {
			paths[i] = p
		}
	}
	var wg sync.WaitGroup
	sem := make(chan struct{}, PreviewLoadConcurrency)
	for i, id := range idOrder {
		if paths[i] == "" {
			continue
		}
		wg.Add(1)
		go func(idx int, imageID, path string) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				return
			}
			prev, err := vp.LoadPreviewDataURL(ctx, path)
			if err != nil {
				if logger != nil {
					logger.Warn("Agent could not load image as visual context", slog.String("ref", imageID), slog.String("error", err.Error()))
				}
				return
			}
			previews[idx] = prev
		}(i, id, paths[i])
	}
	wg.Wait()

	var loaded []VisualPreview
	totalBytes := 0
	for _, img := range images {
		if img.ImageID == nil || *img.ImageID == "" {
			continue
		}
		idx := idIndex[*img.ImageID]
		prev := previews[idx]
		if prev == nil {
			continue
		}
		if totalBytes+prev.Bytes > maxTotalBytes {
			break
		}
		totalBytes += prev.Bytes
		loaded = append(loaded, VisualPreview{Image: img, DataURL: prev.DataURL})
		if totalBytes >= maxTotalBytes || (maxImages > 0 && len(loaded) >= maxImages) {
			break
		}
	}
	return loaded
}

func describeImages(visuals []VisualPreview, intro string) string {
	entries := make([]string, len(visuals))
	for i, v := range visuals {
		entries[i] = fmt.Sprintf("image %d = %s", i+1, agentrefs.ToRefTag(v.Image.RefLabel))
	}
	return intro + " " + strings.Join(entries, "; ")
}

// BuildCurrentUserItem merges visual context data URLs into the last UserItem.
func BuildCurrentUserItem(historyItem agentclient.UserItem, visuals []VisualPreview) agentclient.UserItem {
	if len(visuals) == 0 {
		return historyItem
	}
	intro := describeImages(visuals, "Images shown with this message, in order:")
	urls := make([]string, len(visuals))
	for i, v := range visuals {
		urls[i] = v.DataURL
	}
	return agentclient.UserItem{
		Text:   historyItem.Text + "\n\n" + intro,
		Images: urls,
	}
}

// BuildResultImagesItem creates a follow-up UserItem containing newly generated/edited tool images.
func BuildResultImagesItem(visuals []VisualPreview) *agentclient.UserItem {
	if len(visuals) == 0 {
		return nil
	}
	shown := visuals
	if len(shown) > MaxResultImagesPerRound {
		shown = shown[:MaxResultImagesPerRound]
	}
	intro := describeImages(shown, "These are the images the tool just created, in order:")
	urls := make([]string, len(shown))
	for i, v := range shown {
		urls[i] = v.DataURL
	}
	return &agentclient.UserItem{Text: intro, Images: urls}
}
