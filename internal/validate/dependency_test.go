package validate

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
)

func TestGuardAndCostDependencyBoundaries(t *testing.T) {
	pkg, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	for name, allowed := range map[string][]string{
		"guard.go":       {"crypto/sha256", "encoding/json", "fmt", "sort", "strings", "formal-gates/internal/engine/definition"},
		"cost.go":        {"encoding/json", "strings"},
		"cost_source.go": {"formal-gates/internal/engine/definition"},
		"owner_cost.go":  {"strings"},
	} {
		file, err := parser.ParseFile(token.NewFileSet(), filepath.Join(pkg, "internal/engine/workflow", name), nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, spec := range file.Imports {
			path, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Contains(allowed, path) {
				t.Errorf("pure workflow rules in %s acquired dependency %s", name, path)
			}
		}
	}
	file, err := parser.ParseFile(token.NewFileSet(), filepath.Join(pkg, "internal/cli/guard_preview.go"), nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	ast.Inspect(file, func(node ast.Node) bool {
		call, ok := node.(*ast.CallExpr)
		if !ok {
			return true
		}
		selector, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		owner, ok := selector.X.(*ast.Ident)
		if ok && owner.Name == "workflow" && selector.Sel.Name == "Calculate" {
			calls++
		}
		return true
	})
	if calls != 1 {
		t.Fatalf("preview must delegate exactly once to production Calculate, got %d calls", calls)
	}
}
