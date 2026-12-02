package gallery

import (
	"context"
	"encoding/base64"
	"testing"
)

const testPNG1x1B64 = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR4nGP4z8DwHwAFAAH/iZk9HQAAAABJRU5ErkJggg=="

func TestAddToGalleryAndUpdate(t *testing.T) {
	store, _, _ := openTestGalleryStore(t)
	pngBytes, _ := base64.StdEncoding.DecodeString(testPNG1x1B64)

	entry, err := store.AddToGallery(context.Background(), pngBytes, "img-add-1", "blue cat", "1024x1024", "img-add-1.png", map[string]any{
		"model":           "gpt-image-2",
		"api_preset_name": "Default",
	})
	if err != nil {
		t.Fatalf("AddToGallery failed: %v", err)
	}
	if entry.ID != "img-add-1" || entry.Prompt != "blue cat" || entry.ThumbnailStatus != "queued" {
		t.Fatalf("unexpected AddToGallery entry: %+v", entry)
	}

	// Deterministic ID replay must upsert the same row without duplicating count
	entry2, err := store.AddToGallery(context.Background(), pngBytes, "img-add-1", "blue cat", "1024x1024", "img-add-1.png", map[string]any{
		"model":           "gpt-image-2.6-flare",
		"api_preset_name": "Default",
	})
	if err != nil {
		t.Fatalf("AddToGallery upsert failed: %v", err)
	}
	cnt, err := store.GetGalleryCount(context.Background(), &Filters{})
	if err != nil || cnt != 1 || *entry2.Model != "gpt-image-2.6-flare" {
		t.Fatalf("expected 1 updated row, got cnt=%d entry=%+v err=%v", cnt, entry2, err)
	}

	// UpdateGalleryEntry
	updated, err := store.UpdateGalleryEntry(context.Background(), "img-add-1", map[string]any{
		"favorite": true,
		"prompt":   "updated prompt",
	})
	if err != nil || updated == nil || !updated.Favorite || updated.Prompt != "updated prompt" {
		t.Fatalf("UpdateGalleryEntry failed: updated=%+v err=%v", updated, err)
	}

	missing, err := store.UpdateGalleryEntry(context.Background(), "no-such-id", map[string]any{"favorite": true})
	if err != nil || missing != nil {
		t.Fatalf("expected (nil, nil) for missing id, got (%+v, %v)", missing, err)
	}
}
