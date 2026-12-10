package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// TestNoLegacyGoIdioms enforces modern Go standard library idioms across cmd/
// and internal/ by rejecting empty interface{} types and legacy sort.Slice or
// sort.Strings calls via go/ast.
func TestNoLegacyGoIdioms(t *testing.T) {
	root := repoRoot(t)
	var violations []string
	for _, dir := range []string{"cmd", "internal"} {
		base := filepath.Join(root, dir)
		err := filepath.WalkDir(base, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || !strings.HasSuffix(d.Name(), ".go") {
				return nil
			}
			fset := token.NewFileSet()
			file, parseErr := parser.ParseFile(fset, path, nil, 0)
			if parseErr != nil {
				return fmt.Errorf("parse %s: %w", path, parseErr)
			}
			rel, relErr := filepath.Rel(root, path)
			if relErr != nil {
				rel = path
			}
			violations = append(violations, findLegacyIdioms(fset, file, filepath.ToSlash(rel))...)
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", dir, err)
		}
	}
	if len(violations) > 0 {
		t.Fatalf("legacy Go idioms found (use any, slices.Sort, or slices.SortFunc):\n%s", strings.Join(violations, "\n"))
	}
}

func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("could not locate go.mod from working directory")
		}
		dir = parent
	}
}

func findLegacyIdioms(fset *token.FileSet, file *ast.File, relPath string) []string {
	sortNames := map[string]bool{}
	for _, imp := range file.Imports {
		path, err := strconv.Unquote(imp.Path.Value)
		if err != nil || path != "sort" {
			continue
		}
		name := "sort"
		if imp.Name != nil {
			name = imp.Name.Name
		}
		if name != "_" {
			sortNames[name] = true
		}
	}

	var violations []string
	ast.Inspect(file, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.InterfaceType:
			if node.Methods == nil || len(node.Methods.List) == 0 {
				pos := fset.Position(node.Pos())
				violations = append(violations, fmt.Sprintf("%s:%d: use any instead of empty interface{}", relPath, pos.Line))
			}
		case *ast.CallExpr:
			sel, ok := node.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			pkg, ok := sel.X.(*ast.Ident)
			if !ok || !sortNames[pkg.Name] {
				return true
			}
			switch sel.Sel.Name {
			case "Slice":
				pos := fset.Position(node.Pos())
				violations = append(violations, fmt.Sprintf("%s:%d: use slices.SortFunc instead of %s.Slice", relPath, pos.Line, pkg.Name))
			case "Strings":
				pos := fset.Position(node.Pos())
				violations = append(violations, fmt.Sprintf("%s:%d: use slices.Sort instead of %s.Strings", relPath, pos.Line, pkg.Name))
			}
		}
		return true
	})
	return violations
}

func TestFindLegacyIdioms(t *testing.T) {
	tests := []struct {
		name     string
		src      string
		wantHits []string
	}{
		{
			name: "detects empty interface and legacy sort calls",
			src: `package sample

import "sort"

func f[T interface{}](v interface{}, xs []string) interface{} {
	sort.Strings(xs)
	sort.Slice(xs, func(i, j int) bool { return xs[i] < xs[j] })
	return v
}
`,
			wantHits: []string{
				"sample.go:5: use any instead of empty interface{}",
				"sample.go:6: use slices.Sort instead of sort.Strings",
				"sample.go:7: use slices.SortFunc instead of sort.Slice",
			},
		},
		{
			name: "detects aliased sort import",
			src: `package sample

import s "sort"

func f(xs []string) {
	s.Strings(xs)
}
`,
			wantHits: []string{
				"sample.go:6: use slices.Sort instead of s.Strings",
			},
		},
		{
			name: "ignores comments string literals non-empty interfaces and sort.Interface",
			src: `package sample

import (
	"slices"
	"sort"
)

// sort.Slice and interface{} in a comment must not trigger.
const doc = "sort.Strings and interface{} in a string literal must not trigger."

type closer interface {
	Close() error
}

type byLen []string

func (b byLen) Len() int           { return len(b) }
func (b byLen) Less(i, j int) bool { return len(b[i]) < len(b[j]) }
func (b byLen) Swap(i, j int)      { b[i], b[j] = b[j], b[i] }

var _ sort.Interface = byLen(nil)

func ok(v any, c closer, xs []string) {
	slices.Sort(xs)
	sort.Sort(byLen(xs))
	_ = v
	_ = c
}
`,
			wantHits: nil,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fset := token.NewFileSet()
			file, err := parser.ParseFile(fset, "sample.go", tc.src, 0)
			if err != nil {
				t.Fatalf("parse snippet: %v", err)
			}
			got := findLegacyIdioms(fset, file, "sample.go")
			if len(tc.wantHits) == 0 {
				if len(got) != 0 {
					t.Fatalf("unexpected violations: %v", got)
				}
				return
			}
			joined := strings.Join(got, "\n")
			for _, want := range tc.wantHits {
				if !strings.Contains(joined, want) {
					t.Errorf("missing expected violation %q in:\n%s", want, joined)
				}
			}
		})
	}
}
