package gallery

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

type galleryFiltersGolden struct {
	BuildGalleryFilterWhere []struct {
		Filters  map[string]any `json:"filters"`
		Params   []any          `json:"params"`
		WhereSQL string         `json:"where_sql"`
	} `json:"build_gallery_filter_where"`
	FTSPhraseQuery []struct {
		Input string `json:"input"`
		Query string `json:"query"`
	} `json:"fts_phrase_query"`
	LikeContainsParam []struct {
		Input string `json:"input"`
		Param string `json:"param"`
	} `json:"like_contains_param"`
	NormalizeGalleryFilterBool []struct {
		Input      any  `json:"input"`
		Normalized *int `json:"normalized"`
	} `json:"normalize_gallery_filter_bool"`
}

func TestGalleryFiltersGoldenVectors(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "testdata", "golden", "gallery_filters.json"))
	if err != nil {
		t.Fatalf("read golden file: %v", err)
	}
	var golden galleryFiltersGolden
	if err := json.Unmarshal(raw, &golden); err != nil {
		t.Fatalf("parse golden file: %v", err)
	}

	for _, tc := range golden.FTSPhraseQuery {
		if got := FTSPhraseQuery(tc.Input); got != tc.Query {
			t.Fatalf("FTSPhraseQuery(%q) = %q, want %q", tc.Input, got, tc.Query)
		}
	}

	for _, tc := range golden.LikeContainsParam {
		if got := LikeContainsParam(tc.Input); got != tc.Param {
			t.Fatalf("LikeContainsParam(%q) = %q, want %q", tc.Input, got, tc.Param)
		}
	}

	for _, tc := range golden.NormalizeGalleryFilterBool {
		got := NormalizeGalleryFilterBool(tc.Input)
		if !reflect.DeepEqual(got, tc.Normalized) {
			t.Fatalf("NormalizeGalleryFilterBool(%#v) = %v, want %v", tc.Input, got, tc.Normalized)
		}
	}

	for _, tc := range golden.BuildGalleryFilterWhere {
		var f *Filters
		if tc.Filters != nil {
			f = &Filters{}
			if v, ok := tc.Filters["prompt"].(string); ok {
				f.Prompt = v
			}
			if v, ok := tc.Filters["model"].(string); ok {
				f.Model = v
			}
			if v, ok := tc.Filters["preset"].(string); ok {
				f.Preset = v
			}
			if v, ok := tc.Filters["size"].(string); ok {
				f.Size = v
			}
			if v, ok := tc.Filters["date_from"].(string); ok {
				f.DateFrom = v
			}
			if v, ok := tc.Filters["date_to"].(string); ok {
				f.DateTo = v
			}
			if v, ok := tc.Filters["collection_id"].(string); ok {
				f.CollectionID = v
			}
			if v, exists := tc.Filters["favorite"]; exists {
				f.Favorite = NormalizeGalleryFilterBool(v)
			}
			if v, exists := tc.Filters["mask_only"]; exists {
				f.MaskOnly = NormalizeGalleryFilterBool(v)
			}
		}

		whereSQL, params := BuildGalleryFilterWhere(f, true)
		normWhere := strings.Join(strings.Fields(whereSQL), " ")
		if normWhere != tc.WhereSQL {
			t.Fatalf("BuildGalleryFilterWhere(%#v) where=%q, want %q", tc.Filters, normWhere, tc.WhereSQL)
		}
		if len(params) != len(tc.Params) {
			t.Fatalf("BuildGalleryFilterWhere(%#v) params len=%d, want %d", tc.Filters, len(params), len(tc.Params))
		}
		for i := range params {
			var want any = tc.Params[i]
			if fval, ok := want.(float64); ok {
				want = int(fval)
			}
			if !reflect.DeepEqual(params[i], want) {
				t.Fatalf("param[%d]=%#v (%T), want %#v (%T)", i, params[i], params[i], want, want)
			}
		}
	}
}
