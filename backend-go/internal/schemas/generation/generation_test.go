package generation

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/validate"
)

func TestContractsErrorsParity(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "contracts", "errors.json"))
	if err != nil {
		t.Fatalf("read contracts/errors.json: %v", err)
	}
	var doc struct {
		Schemas map[string][]struct {
			Case       string          `json:"case"`
			Detail     string          `json:"detail"`
			Input      json.RawMessage `json:"input"`
			StatusCode int             `json:"status_code"`
		} `json:"schemas"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal contracts/errors.json: %v", err)
	}

	for _, tc := range doc.Schemas["GenerateRequest"] {
		t.Run("GenerateRequest/"+tc.Case, func(t *testing.T) {
			_, err := DecodeGenerateRequest(tc.Input)
			if err == nil {
				t.Fatalf("expected error for %s, got nil", tc.Case)
			}
			var ve *validate.ValidationErrors
			if !errors.As(err, &ve) {
				t.Fatalf("expected ValidationErrors, got %T: %v", err, err)
			}
			if ve.Detail() != tc.Detail {
				t.Fatalf("detail mismatch:\n got: %q\nwant: %q", ve.Detail(), tc.Detail)
			}
		})
	}

	for _, tc := range doc.Schemas["EditRequest"] {
		t.Run("EditRequest/"+tc.Case, func(t *testing.T) {
			_, err := DecodeEditRequest(tc.Input)
			if err == nil {
				t.Fatalf("expected error for %s, got nil", tc.Case)
			}
			var ve *validate.ValidationErrors
			if !errors.As(err, &ve) {
				t.Fatalf("expected ValidationErrors, got %T: %v", err, err)
			}
			if ve.Detail() != tc.Detail {
				t.Fatalf("detail mismatch:\n got: %q\nwant: %q", ve.Detail(), tc.Detail)
			}
		})
	}
}

func TestGenerateAndEditNormalization(t *testing.T) {
	req, err := DecodeGenerateRequest([]byte(`{"prompt":"cat","background":"chroma_green","output_format":"jpeg","output_compression":80}`))
	if err != nil {
		t.Fatalf("decode generate: %v", err)
	}
	if req.OutputFormat != "png" || req.OutputCompression != nil {
		t.Fatalf("chroma_green should force png and nil compression, got %q %v", req.OutputFormat, req.OutputCompression)
	}

	gifReq, err := DecodeGenerateRequest([]byte(`{"prompt":"bounce","model":"gpt-image-2.6-flare","output_format":"gif","size":"512x512"}`))
	if err != nil {
		t.Fatalf("decode gif: %v", err)
	}
	if *gifReq.FrameCount != 9 || *gifReq.FrameDurationMs != 200 {
		t.Fatalf("unexpected gif defaults: fc=%v fd=%v", *gifReq.FrameCount, *gifReq.FrameDurationMs)
	}
	if err := gifReq.NormalizeModelOptions("/v1/images/generations"); err != nil {
		t.Fatalf("normalize 2.6 gif: %v", err)
	}

	// Null non-optional field rejected
	if _, err := DecodeGenerateRequest([]byte(`{"prompt":"hi","size":null}`)); err == nil {
		t.Fatal("expected error for size=null")
	}

	// 2.6 model complexity rejected on 2.0
	bad, err := DecodeGenerateRequest([]byte(`{"prompt":"hi","complexity":"high"}`))
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if err := bad.NormalizeModelOptions("/v1/images/generations"); err == nil || !strings.Contains(err.Error(), "2.6") {
		t.Fatalf("expected 2.6 complexity error, got %v", err)
	}
}

func TestTypedNormalizeGenerateAndEditRequests(t *testing.T) {
	gen, err := NormalizeGenerateRequest(&GenerateRequest{
		Prompt:       "  mountain dawn  ",
		Background:   "chroma_magenta",
		OutputFormat: "jpeg",
	}, "/v1/images/generations")
	if err != nil {
		t.Fatalf("NormalizeGenerateRequest: %v", err)
	}
	if gen.Size != "auto" || gen.Quality != "auto" || gen.OutputFormat != "png" || gen.N != 1 || gen.FieldsSet["model"] {
		t.Fatalf("unexpected normalized generate request: %+v fs=%v", gen, gen.FieldsSet)
	}

	if _, err := NormalizeGenerateRequest(&GenerateRequest{Prompt: "   "}, ""); err == nil {
		t.Fatal("expected error for whitespace prompt")
	}

	ed, err := NormalizeEditRequest(&EditRequest{
		GenerateRequest: GenerateRequest{Prompt: "remove shadow", Quality: "high", OutputFormat: "webp"},
	}, "/v1/images/edits")
	if err != nil {
		t.Fatalf("NormalizeEditRequest: %v", err)
	}
	if ed.OutputCompression == nil || *ed.OutputCompression != 100 || ed.Size != "auto" {
		t.Fatalf("unexpected normalized edit request: %+v", ed)
	}
	if _, err := NormalizeEditRequest(&EditRequest{
		GenerateRequest: GenerateRequest{Prompt: "bad", Background: "chroma_green"},
	}, ""); err == nil {
		t.Fatal("expected chroma error on edit request")
	}
}
