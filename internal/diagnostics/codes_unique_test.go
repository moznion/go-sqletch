package diagnostics

import (
	"go/ast"
	"go/parser"
	"go/token"
	"strconv"
	"testing"
)

// Every diagnostic code names one rule: tools and the manual key on the
// code alone, so two constants with one value would make two errors
// indistinguishable. Two branches that each take "the next free code"
// collide exactly this way; the test fails on the one that lands second.
func TestCodesAreUnique(t *testing.T) {
	f, err := parser.ParseFile(token.NewFileSet(), "diagnostics.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]string{}
	n := 0
	ast.Inspect(f, func(node ast.Node) bool {
		vs, ok := node.(*ast.ValueSpec)
		if !ok {
			return true
		}
		if id, ok := vs.Type.(*ast.Ident); !ok || id.Name != "Code" {
			return true
		}
		for i, name := range vs.Names {
			if i >= len(vs.Values) {
				continue
			}
			lit, ok := vs.Values[i].(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				continue
			}
			v, err := strconv.Unquote(lit.Value)
			if err != nil {
				t.Fatalf("%s: %v", name.Name, err)
			}
			n++
			if prev, dup := seen[v]; dup {
				t.Errorf("%s is the value of both %s and %s", v, prev, name.Name)
			}
			seen[v] = name.Name
		}
		return true
	})
	if n < 50 {
		t.Fatalf("found only %d Code constants: the test no longer reads the declarations", n)
	}
}
