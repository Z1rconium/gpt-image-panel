package internal_test

import (
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
)

const internalModulePrefix = "github.com/Z1rconium/gpt-image-panel/backend-go/internal/"

var allowedTargetLayers = map[string]map[string]bool{
	"config":       {"config": true},
	"core":         {"config": true, "core": true},
	"schemas":      {"config": true, "core": true, "schemas": true},
	"runtime":      {"config": true, "core": true, "runtime": true},
	"store":        {"config": true, "core": true, "schemas": true, "runtime": true, "store": true},
	"integrations": {"config": true, "core": true, "schemas": true, "runtime": true, "integrations": true},
	"services":     {"config": true, "core": true, "schemas": true, "runtime": true, "store": true, "integrations": true, "services": true},
	"app":          {"app": true, "config": true, "core": true, "schemas": true, "runtime": true, "store": true, "integrations": true, "services": true},
	"api":          {"api": true, "app": true, "config": true, "core": true, "integrations": true, "store": true, "runtime": true, "schemas": true, "services": true},
}

func layerOfImport(importPath string) string {
	if !strings.HasPrefix(importPath, internalModulePrefix) {
		return ""
	}
	rest := strings.TrimPrefix(importPath, internalModulePrefix)
	layer, _, _ := strings.Cut(rest, "/")
	if _, ok := allowedTargetLayers[layer]; ok {
		return layer
	}
	return ""
}

func TestLayerArchitectureBoundaries(t *testing.T) {
	t.Parallel()

	internalDir, err := filepath.Abs(".")
	if err != nil {
		t.Fatalf("resolve internal dir: %v", err)
	}

	fset := token.NewFileSet()
	var violations []string

	err = filepath.WalkDir(internalDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() || !strings.HasSuffix(d.Name(), ".go") || strings.HasSuffix(d.Name(), "_test.go") {
			return nil
		}
		rel, err := filepath.Rel(internalDir, path)
		if err != nil {
			return err
		}
		relSlash := filepath.ToSlash(rel)
		sourceLayer, _, hasSlash := strings.Cut(relSlash, "/")
		if !hasSlash {
			return nil
		}
		allowed, ok := allowedTargetLayers[sourceLayer]
		if !ok {
			violations = append(violations, relSlash+": unknown internal layer "+sourceLayer)
			return nil
		}

		fileAst, err := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		for _, imp := range fileAst.Imports {
			importPath := strings.Trim(imp.Path.Value, `"`)
			targetLayer := layerOfImport(importPath)
			if targetLayer == "" {
				continue
			}
			if !allowed[targetLayer] {
				violations = append(violations, relSlash+" -> "+importPath)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk internal dir: %v", err)
	}

	if len(violations) > 0 {
		t.Fatalf("layer boundary violations:\n  %s", strings.Join(violations, "\n  "))
	}
}
