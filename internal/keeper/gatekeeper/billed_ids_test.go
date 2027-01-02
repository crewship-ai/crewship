package gatekeeper_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"strings"
	"testing"
)

// The agent and the crew of a request to the judge are who the call is billed
// to, by ID. A name there makes the ledger refuse the call, and an evaluator
// takes that for a judge out of reach. This reads the source, so it holds for an
// evaluator that has no test of its own yet.
func TestEvaluatorsBillByID(t *testing.T) {
	files, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	seen := 0
	for _, f := range files {
		if !strings.HasSuffix(f.Name(), ".go") || strings.HasSuffix(f.Name(), "_test.go") {
			continue
		}
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, f.Name(), nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			kv, ok := n.(*ast.KeyValueExpr)
			if !ok {
				return true
			}
			key, ok := kv.Key.(*ast.Ident)
			if !ok || key.Name != "RequestingAgentID" && key.Name != "RequestingCrewID" {
				return true
			}
			seen++
			if v, ok := kv.Value.(*ast.SelectorExpr); !ok || !strings.HasSuffix(v.Sel.Name, "ID") {
				t.Errorf("%s: %s is not given an ID", fset.Position(kv.Pos()), key.Name)
			}
			return true
		})
	}
	if seen < 8 {
		t.Errorf("found %d of the 8 known places", seen)
	}
}
