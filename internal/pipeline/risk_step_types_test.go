package pipeline

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

// Every step type says whether a person has to approve a routine for it. The
// types are read from the source, so one added without a decision fails here.
func TestEveryStepTypeHasAReviewDecision(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	declared := map[StepType]bool{}
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			spec, ok := n.(*ast.ValueSpec)
			if !ok {
				return true
			}
			if kind, ok := spec.Type.(*ast.Ident); !ok || kind.Name != "StepType" {
				return true
			}
			for i, value := range spec.Values {
				lit, ok := value.(*ast.BasicLit)
				if !ok {
					t.Errorf("%s: %s is not a plain string", name, spec.Names[i])
					continue
				}
				text, _ := strconv.Unquote(lit.Value)
				declared[StepType(text)] = true
				if _, ok := stepReview[StepType(text)]; !ok {
					t.Errorf("step type %q has no entry in stepReview: does a routine with it need a person's approval?", text)
				}
			}
			return true
		})
	}
	if len(declared) == 0 {
		t.Fatal("found no step types")
	}
	for kind := range stepReview {
		if !declared[kind] {
			t.Errorf("stepReview lists %q, which is not a step type", kind)
		}
	}
}

func TestAnUnknownStepTypeNeedsAReviewAndIsRefused(t *testing.T) {
	d := &DSL{Name: "r", Steps: []Step{{ID: "each", Type: StepForeach, Foreach: &ForeachStep{Steps: []Step{{ID: "x", Type: "teleport"}}}}}}
	if got, want := d.StaticRiskReasons(), []string{RiskUnknownStep + ":teleport"}; !reflect.DeepEqual(got, want) {
		t.Errorf("reasons %v, want %v", got, want)
	}
	d.Steps = []Step{{ID: "x", Type: "teleport"}}
	if err := Validate(d, nil, nil); err == nil || !strings.Contains(err.Error(), "unsupported type") {
		t.Errorf("validate: %v, want the type refused", err)
	}
}
