package provider

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestGoldenCapabilitiesAndResolution(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "testdata", "golden", "provider_mapping.json"))
	if err != nil {
		t.Fatalf("read golden: %v", err)
	}
	var doc struct {
		V1Capabilities    ProviderCapabilities `json:"v1_capabilities"`
		V2Capabilities    ProviderCapabilities `json:"v2_capabilities"`
		V2ResolvedVersion int                  `json:"v2_resolved_version"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal golden: %v", err)
	}

	v1 := map[string]any{
		"submit": map[string]any{"path": "/jobs", "body": map[string]any{"prompt": "{{prompt}}"}},
		"poll":   map[string]any{"url_path": "$.poll", "status_path": "$.state", "done": []any{"OK"}},
		"result": map[string]any{"images_path": "$.imgs[*]"},
	}
	resV1, err := ResolveProviderConfig(v1)
	if err != nil {
		t.Fatalf("resolve v1: %v", err)
	}
	if resV1.Version != 1 {
		t.Fatalf("want v1, got %d", resV1.Version)
	}
	if !reflect.DeepEqual(resV1.Capabilities, doc.V1Capabilities) {
		t.Fatalf("v1 capabilities mismatch: got %+v want %+v", resV1.Capabilities, doc.V1Capabilities)
	}

	v2 := map[string]any{
		"version": 2,
		"mode":    "async",
		"submit": map[string]any{
			"path": "/v2/submit/{{model}}",
			"body": map[string]any{
				"prompt":     "{{prompt}}",
				"background": "{{background}}",
				"complexity": "{{complexity}}",
			},
		},
		"poll": map[string]any{
			"task_id_path": "$.id",
			"url_template": "/v2/status/{{task_id}}",
			"status_path":  "$.status",
			"done":         []any{"DONE"},
			"failed":       []any{"ERR"},
		},
		"result": map[string]any{
			"images_path": "$.images[*]",
		},
		"edit_submit": map[string]any{
			"body_format": "multipart",
			"files": map[string]any{
				"images": "image",
				"mask":   "mask",
				"markup": "markup",
			},
		},
		"capabilities": map[string]any{
			"formats": []any{"webp", "png"},
		},
	}
	resV2, err := ResolveProviderConfig(v2)
	if err != nil {
		t.Fatalf("resolve v2: %v", err)
	}
	if resV2.Version != doc.V2ResolvedVersion {
		t.Fatalf("want v2 version %d, got %d", doc.V2ResolvedVersion, resV2.Version)
	}
	if !reflect.DeepEqual(resV2.Capabilities, doc.V2Capabilities) {
		t.Fatalf("v2 capabilities mismatch: got %+v want %+v", resV2.Capabilities, doc.V2Capabilities)
	}
}

func TestValidationEdgeCases(t *testing.T) {
	// Invalid fallback -> conservative generate-only capabilities
	caps := ProviderCapabilitiesFromRaw("{not json")
	if !caps.Generate || caps.Edit || len(caps.Formats) != 3 {
		t.Fatalf("unexpected fallback caps: %+v", caps)
	}

	// Reserved idempotency header
	_, err := ResolveProviderConfig(map[string]any{
		"version": 2,
		"mode":    "sync",
		"submit": map[string]any{
			"path":               "/gen",
			"idempotency_header": "Authorization",
			"body":               map[string]any{"prompt": "{{prompt}}"},
		},
		"result": map[string]any{"images_path": "$.data[*]"},
	})
	if err == nil {
		t.Fatal("expected error for reserved idempotency header")
	}

	// Multipart edit without files.images
	_, err = ResolveProviderConfig(map[string]any{
		"version": 2,
		"mode":    "sync",
		"submit":  map[string]any{"path": "/gen", "body": map[string]any{"prompt": "{{prompt}}"}},
		"result":  map[string]any{"images_path": "$.data[*]"},
		"edit_submit": map[string]any{
			"body_format": "multipart",
		},
	})
	if err == nil {
		t.Fatal("expected error for multipart edit missing files.images")
	}

	// Sync mode must omit poll/cancel/url_path/task_id_path
	_, err = ResolveProviderConfig(map[string]any{
		"version": 2,
		"mode":    "sync",
		"submit":  map[string]any{"path": "/gen", "body": map[string]any{"prompt": "{{prompt}}"}},
		"poll":    map[string]any{"url_path": "$.u", "status_path": "$.s", "done": []any{"OK"}},
		"result":  map[string]any{"images_path": "$.data[*]"},
	})
	if err == nil {
		t.Fatal("expected error for poll in sync mode")
	}
}
