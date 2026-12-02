package gallery

import "testing"

func TestP3GallerySchemaDecoders(t *testing.T) {
	t.Parallel()

	// AssetAlias rules (Unicode + round conflict + whitespace stripping before limit check)
	spaced := "  " + "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" + "  " // 32 'a's
	if norm, err := NormalizeAssetAlias(&spaced); err != nil || norm == nil || len(*norm) != 32 {
		t.Fatalf("expected 32-char trimmed alias valid, got (%v, %v)", norm, err)
	}
	for _, bad := range []string{"round-1", "ROUND-12", "第2轮图", "2轮图", "bad alias"} {
		v := bad
		if _, err := NormalizeAssetAlias(&v); err == nil {
			t.Fatalf("expected alias %q rejected", bad)
		}
	}
	cjk := "角色_主角-1"
	if norm, err := NormalizeAssetAlias(&cjk); err != nil || norm == nil || *norm != cjk {
		t.Fatalf("expected CJK alias valid, got (%v, %v)", norm, err)
	}

	// Tri-state asset_alias in UpdateRequest
	uNull, errs := DecodeGalleryCollectionUpdateRequest([]byte(`{"asset_alias":null}`))
	if errs != nil || !uNull.AssetAliasSet || uNull.AssetAlias != nil {
		t.Fatalf("expected asset_alias=null to set AssetAliasSet=true and nil, got (%+v, %v)", uNull, errs)
	}
	uOmit, errs := DecodeGalleryCollectionUpdateRequest([]byte(`{"name":"  My   Album "}`))
	if errs != nil || uOmit.AssetAliasSet || uOmit.Name == nil || *uOmit.Name != "My Album" {
		t.Fatalf("unexpected update decode: (%+v, %v)", uOmit, errs)
	}

	// Batch XOR rule
	if _, errs := DecodeGalleryBatchRequest([]byte(`{}`)); errs == nil {
		t.Fatal("expected error when both ids and selection_token omitted")
	}
	if _, errs := DecodeGalleryBatchRequest([]byte(`{"ids":["a"],"selection_token":"sel-1"}`)); errs == nil {
		t.Fatal("expected error when both ids and selection_token provided")
	}
	if req, errs := DecodeGalleryBatchRequest([]byte(`{"ids":["a","b"]}`)); errs != nil || len(req.IDs) != 2 {
		t.Fatalf("expected valid ids batch, got (%+v, %v)", req, errs)
	}

	// Export multi-target rejection
	if _, errs := DecodeGalleryExportRequest([]byte(`{"ids":["a"],"collection_id":"c1"}`)); errs == nil {
		t.Fatal("expected error when multiple export targets provided")
	}
	if _, errs := DecodeGalleryExportRequest(nil); errs != nil {
		t.Fatalf("expected empty export body valid, got %v", errs)
	}
}
