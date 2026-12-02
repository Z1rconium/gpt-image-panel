package providermapping

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
)

type goldenProviderMappingFile struct {
	JSONPaths []struct {
		Path        string `json:"path"`
		Valid       bool   `json:"valid"`
		Tokens      []any  `json:"tokens"`
		SelectAll   []any  `json:"select_all"`
		SelectFirst any    `json:"select_first"`
		Error       string `json:"error"`
	} `json:"json_paths"`
	SampleDoc         any            `json:"sample_doc"`
	Template          any            `json:"template"`
	TemplateVariables []string       `json:"template_variables"`
	RenderedWithDims  map[string]any `json:"rendered_with_dims"`
	RenderedAuto      map[string]any `json:"rendered_auto"`
}

func TestProviderMappingGoldenVectors(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "testdata", "golden", "provider_mapping.json"))
	if err != nil {
		t.Fatalf("read provider_mapping.json: %v", err)
	}
	var golden goldenProviderMappingFile
	if err := json.Unmarshal(raw, &golden); err != nil {
		t.Fatalf("parse provider_mapping.json: %v", err)
	}

	for _, tc := range golden.JSONPaths {
		tokens, err := ParseJSONPath(tc.Path)
		if !tc.Valid {
			if err == nil {
				t.Fatalf("ParseJSONPath(%q) expected error %q", tc.Path, tc.Error)
			}
			if tc.Error != "" && err.Error() != tc.Error {
				t.Fatalf("ParseJSONPath(%q) err=%q want %q", tc.Path, err.Error(), tc.Error)
			}
			continue
		}
		if err != nil {
			t.Fatalf("ParseJSONPath(%q) unexpected err=%v", tc.Path, err)
		}
		if len(tokens) != len(tc.Tokens) {
			t.Fatalf("ParseJSONPath(%q) token count=%d want %d", tc.Path, len(tokens), len(tc.Tokens))
		}
		gotAll, err := SelectAll(golden.SampleDoc, tc.Path)
		if err != nil {
			t.Fatalf("SelectAll(%q): %v", tc.Path, err)
		}
		if !reflect.DeepEqual(gotAll, tc.SelectAll) {
			t.Fatalf("SelectAll(%q)=%#v want %#v", tc.Path, gotAll, tc.SelectAll)
		}
		gotFirst, err := SelectFirst(golden.SampleDoc, tc.Path)
		if err != nil {
			t.Fatalf("SelectFirst(%q): %v", tc.Path, err)
		}
		if !reflect.DeepEqual(gotFirst, tc.SelectFirst) {
			t.Fatalf("SelectFirst(%q)=%#v want %#v", tc.Path, gotFirst, tc.SelectFirst)
		}
	}

	if err := ValidateTemplateShape(golden.Template); err != nil {
		t.Fatalf("ValidateTemplateShape: %v", err)
	}
	vars := ExtractTemplateVariables(golden.Template)
	if !slices.Equal(vars, golden.TemplateVariables) {
		t.Fatalf("ExtractTemplateVariables=%v want %v", vars, golden.TemplateVariables)
	}

	renderedWithDims, err := RenderTemplate(golden.Template, map[string]any{
		"model":  "m1",
		"prompt": "cat",
		"width":  float64(1024),
		"height": float64(1024),
	}, nil)
	if err != nil {
		t.Fatalf("RenderTemplate(with dims): %v", err)
	}
	if !reflect.DeepEqual(renderedWithDims, golden.RenderedWithDims) {
		t.Fatalf("renderedWithDims=%#v want %#v", renderedWithDims, golden.RenderedWithDims)
	}

	renderedAuto, err := RenderTemplate(golden.Template, map[string]any{
		"model":  "m1",
		"prompt": "cat",
		"width":  nil,
		"height": nil,
	}, nil)
	if err != nil {
		t.Fatalf("RenderTemplate(auto): %v", err)
	}
	if !reflect.DeepEqual(renderedAuto, golden.RenderedAuto) {
		t.Fatalf("renderedAuto=%#v want %#v", renderedAuto, golden.RenderedAuto)
	}
}
