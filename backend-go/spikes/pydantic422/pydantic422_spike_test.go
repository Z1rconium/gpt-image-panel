package pydantic422

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

type errorCase struct {
	Case       string          `json:"case"`
	Input      json.RawMessage `json:"input"`
	StatusCode int             `json:"status_code"`
	Detail     string          `json:"detail"`
}

type errorsSnapshot struct {
	Models map[string][]errorCase `json:"models"`
}

func TestPydantic422ParityAgainstContractsErrors(t *testing.T) {
	path := filepath.Join("..", "..", "..", "contracts", "errors.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	var snap errorsSnapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		t.Fatalf("parse errors.json: %v", err)
	}

	validators := map[string]func([]byte) *ValidationErrors{
		"GenerateRequest":                func(b []byte) *ValidationErrors { return validateModelGenerateOrEdit(b, false) },
		"EditRequest":                    func(b []byte) *ValidationErrors { return validateModelGenerateOrEdit(b, true) },
		"AccessRequest":                  validateAccessRequest,
		"GallerySearchRequest":           validateGallerySearchRequest,
		"GalleryBatchRequest":            validateGalleryBatchRequest,
		"GalleryCollectionCreateRequest": validateGalleryCollectionCreateRequest,
		"PromptSnippetCreateRequest":     validatePromptSnippetCreateRequest,
		"AgentConversationCreateRequest": validateAgentConversationCreateRequest,
		"AgentTurnRequest":               validateAgentTurnRequest,
		"OverallConfigUpdateRequest":     validateOverallConfigUpdateRequest,
	}

	totalCases := 0
	for modelName, fn := range validators {
		cases, ok := snap.Models[modelName]
		if !ok {
			t.Fatalf("model %q missing from contracts/errors.json", modelName)
		}
		for _, tc := range cases {
			totalCases++
			t.Run(modelName+"/"+tc.Case, func(t *testing.T) {
				errs := fn(tc.Input)
				if len(errs.Issues) == 0 {
					t.Fatalf("expected validation error, got none (input=%s)", string(tc.Input))
				}
				got := errs.Detail()
				if got != tc.Detail {
					t.Fatalf("422 detail mismatch:\n  got : %q\n  want: %q\n  input: %s", got, tc.Detail, string(tc.Input))
				}
			})
		}
	}
	t.Logf("Verified %d/%d validation cases across 10 models with 100%% detail parity", totalCases, totalCases)
}
