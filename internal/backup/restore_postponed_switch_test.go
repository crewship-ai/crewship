package backup

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"reflect"
	"strings"
	"testing"
)

// Only this package's tests may use the ways of restoring that are refused.
// The switch has no exported name, so no other package and no request can set
// it, and the package itself only hands on what its caller gave.
func TestOnlyTestsReachThePostponedWays(t *testing.T) {
	for _, options := range []any{RestoreOptions{}, RestoreTargetSpec{}} {
		field, ok := reflect.TypeOf(options).FieldByName("postponed")
		if !ok || field.IsExported() || field.Tag != "" {
			t.Errorf("%T: the switch is %+v", options, field)
		}
	}
	var asked RestoreOptions
	if err := json.Unmarshal([]byte(`{"postponed":true,"Postponed":true}`), &asked); err != nil || asked.postponed {
		t.Errorf("a request set the switch: %v", err)
	}

	files, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	handedOn := 0
	for _, file := range files {
		if !strings.HasSuffix(file.Name(), ".go") || strings.HasSuffix(file.Name(), "_test.go") {
			continue
		}
		set := token.NewFileSet()
		parsed, err := parser.ParseFile(set, file.Name(), nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		check := func(value ast.Expr) {
			if from, ok := value.(*ast.SelectorExpr); ok && from.Sel.Name == "postponed" {
				handedOn++
				return
			}
			t.Errorf("%s sets the switch by itself", set.Position(value.Pos()))
		}
		ast.Inspect(parsed, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.KeyValueExpr:
				if key, ok := n.Key.(*ast.Ident); ok && key.Name == "postponed" {
					check(n.Value)
				}
			case *ast.AssignStmt:
				for i, to := range n.Lhs {
					if to, ok := to.(*ast.SelectorExpr); ok && to.Sel.Name == "postponed" {
						if len(n.Lhs) != len(n.Rhs) {
							t.Errorf("%s sets the switch from a call", set.Position(n.Pos()))
							continue
						}
						check(n.Rhs[i])
					}
				}
			case *ast.UnaryExpr:
				if to, ok := n.X.(*ast.SelectorExpr); ok && n.Op == token.AND && to.Sel.Name == "postponed" {
					t.Errorf("%s gives the switch away", set.Position(n.Pos()))
				}
			}
			return true
		})
	}
	if handedOn == 0 {
		t.Error("found no place that hands the switch on: this test looks for the wrong name")
	}
}
