package gallery

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/access"
	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/snippets"
)

func TestP2ValidationErrorParity(t *testing.T) {
	t.Parallel()

	// AccessRequest
	if _, errs := access.DecodeAccessRequest([]byte(`{}`)); errs == nil || errs.Detail() != "access_key - Field required" {
		t.Fatalf("AccessRequest missing: got %v", errs)
	}
	if _, errs := access.DecodeAccessRequest([]byte(`{"access_key":"s","extra":1}`)); errs == nil || errs.Detail() != "extra - Extra inputs are not permitted" {
		t.Fatalf("AccessRequest extra: got %v", errs)
	}

	// GallerySearchRequest
	if _, errs := DecodeGallerySearchRequest([]byte(`{"page":0}`)); errs == nil || errs.Detail() != "page - Input should be greater than or equal to 1" {
		t.Fatalf("GallerySearchRequest page=0: got %v", errs)
	}
	if _, errs := DecodeGallerySearchRequest([]byte(`{"page_size":101}`)); errs == nil || errs.Detail() != "page_size - Input should be less than or equal to 100" {
		t.Fatalf("GallerySearchRequest page_size=101: got %v", errs)
	}
	if _, errs := DecodeGallerySearchRequest([]byte(`{"page":"nope"}`)); errs == nil || errs.Detail() != "page - Input should be a valid integer, unable to parse string as an integer" {
		t.Fatalf("GallerySearchRequest page=nope: got %v", errs)
	}
	if _, errs := DecodeGallerySearchRequest([]byte(`{"direction":"forward-way-too-long"}`)); errs == nil || errs.Detail() != "direction - String should have at most 8 characters" {
		t.Fatalf("GallerySearchRequest direction: got %v", errs)
	}

	// GalleryThumbnailStatusRequest
	if _, errs := DecodeGalleryThumbnailStatusRequest([]byte(`{"ids":[]}`)); errs == nil || errs.Detail() != "ids - List should have at least 1 item after validation, not 0" {
		t.Fatalf("GalleryThumbnailStatusRequest empty: got %v", errs)
	}
	if _, errs := DecodeGalleryThumbnailStatusRequest([]byte(`{"ids":["a","a"]}`)); errs == nil || errs.Detail() != "ids - ids must not contain duplicates" {
		t.Fatalf("GalleryThumbnailStatusRequest dup: got %v", errs)
	}

	// PromptSnippetCreateRequest / UpdateRequest / SearchRequest
	if _, errs := snippets.DecodePromptSnippetCreateRequest([]byte(`{}`)); errs == nil || errs.Detail() != "title - Field required; prompt - Field required" {
		t.Fatalf("PromptSnippetCreateRequest missing_all: got %v", errs)
	}
	if _, errs := snippets.DecodePromptSnippetCreateRequest([]byte(`{"prompt":"   ","title":"t"}`)); errs == nil || errs.Detail() != "prompt - value must not be empty" {
		t.Fatalf("PromptSnippetCreateRequest whitespace: got %v", errs)
	}
	if _, errs := snippets.DecodePromptSnippetUpdateRequest([]byte(`{"title":" "}`)); errs == nil || errs.Detail() != "title - value must not be empty" {
		t.Fatalf("PromptSnippetUpdateRequest blank_title: got %v", errs)
	}
	if _, errs := snippets.DecodePromptSnippetSearchRequest([]byte(`{"x":1}`)); errs == nil || errs.Detail() != "x - Extra inputs are not permitted" {
		t.Fatalf("PromptSnippetSearchRequest extra: got %v", errs)
	}
}

func TestGalleryEntryJSONNullability(t *testing.T) {
	t.Parallel()

	entry := GalleryEntry{
		ID:              "img-1",
		Prompt:          "hello",
		Size:            "1024x1024",
		Filename:        "img-1.png",
		ThumbnailStatus: "missing",
		CreatedAt:       "2026-01-01T00:00:00+00:00",
		Diagnostics:     []string{},
	}
	b, err := json.Marshal(entry)
	if err != nil {
		t.Fatalf("Marshal failed: %v", err)
	}
	s := string(b)
	for _, want := range []string{`"diagnostics":[]`, `"completed_at":null`, `"favorite":false`, `"mask_coverage":null`} {
		if !strings.Contains(s, want) {
			t.Fatalf("expected JSON to contain %s, got %s", want, s)
		}
	}
}
