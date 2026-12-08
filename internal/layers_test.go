// Package internal_test enforces the layer rules in docs/ARCHITECTURE.md.
package internal_test

import (
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

const module = "marzgo/internal/"

// allowed lists, per layer, the Marzgo layers its production code may import.
// A layer may always import its own packages.
var allowed = map[string][]string{
	"domain":    {},
	"gen":       {},
	"service":   {"domain", "gen"},
	"adapter":   {"domain", "gen", "service"},
	"transport": {"domain", "gen", "service"},
	"app":       {"domain", "gen", "service", "adapter", "transport"},
}

// forbiddenExternal lists import prefixes a layer must not use at all.
var forbiddenExternal = map[string][]string{
	"domain": {"google.golang.org/", "github.com/"},
}

func layerOf(importPath string) string {
	return strings.SplitN(strings.TrimPrefix(importPath, module), "/", 2)[0]
}

func TestLayerImports(t *testing.T) {
	seen := make(map[string]bool)
	err := filepath.WalkDir(".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		layer := strings.SplitN(filepath.ToSlash(path), "/", 2)[0]
		rules, ok := allowed[layer]
		if !ok {
			t.Errorf("%s: package is outside every layer; add the layer to docs/ARCHITECTURE.md and this test", path)
			return nil
		}
		seen[layer] = true
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		for _, spec := range file.Imports {
			imported, _ := strconv.Unquote(spec.Path.Value)
			for _, prefix := range forbiddenExternal[layer] {
				if strings.HasPrefix(imported, prefix) {
					t.Errorf("%s: layer %s must not import %s", path, layer, imported)
				}
			}
			if !strings.HasPrefix(imported, module) {
				continue
			}
			target := layerOf(imported)
			if target != layer && !slices.Contains(rules, target) {
				t.Errorf("%s: layer %s must not import %s (layer %s)", path, layer, imported, target)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for layer := range allowed {
		if !seen[layer] {
			t.Errorf("layer %s has no Go files; update the rules", layer)
		}
	}
}

// TestCommandIsEntrypointOnly keeps cmd/ to flag parsing and a call into app.
func TestCommandIsEntrypointOnly(t *testing.T) {
	files, err := filepath.Glob("../cmd/*/*.go")
	if err != nil || len(files) == 0 {
		t.Fatalf("find commands: %v", err)
	}
	for _, path := range files {
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, spec := range file.Imports {
			imported, _ := strconv.Unquote(spec.Path.Value)
			if strings.HasPrefix(imported, module) && imported != module+"app" {
				t.Errorf("%s: commands may only import %sapp, not %s", path, module, imported)
			}
		}
	}
}
