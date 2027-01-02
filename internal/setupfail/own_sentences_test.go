package setupfail

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// Errors Crewship writes itself on the way to a new environment. A person must
// learn the cause of each, so a new sentence needs a kind, or a line in noKind
// that says why nobody could act on it. Texts that wrap another error (%w) are
// judged by that error.
func TestEverySentenceOfTheBuildHasAKind(t *testing.T) {
	noKind := map[string]string{
		"mise: install failed": "only a mark for errors.Is; the detail stands beside it",
		// The engine or a stream broke the protocol. The log names the step.
		"writing containerEnv: exit code %d":               "a shell write failed; the step says which",
		"cache cleanup exited with code %d":                "only the cleanup; the step says which",
		"mise cache cleanup exited with code %d":           "only the cleanup; the step says which",
		"check feature archive extractor: exit code %d":    "a probe failed; the step says which",
		"exec output exceeded %d bytes":                    "a limit of Crewship itself",
		"invalid Docker exec frame":                        "a broken stream",
		"daemon reported an exec stream error":             "a broken stream",
		"build context exceeds %d bytes":                   "a limit of Crewship itself",
		"prepare toolchain inventory":                      "a file inside the image could not be written",
		"write toolchain inventory":                        "a file inside the image could not be written",
		"seal toolchain inventory":                         "a file inside the image could not be written",
		"Podman feature tag %s identifies %s, expected %s": "two builds met; the next one repeats it",
	}
	used := map[string]bool{}
	files := []string{
		"../toolchain/*.go",
		"../devcontainer/adapter_clis.go", "../devcontainer/agent_*.go", "../devcontainer/catalog_selection.go", "../devcontainer/config.go",
		"../devcontainer/dockerfile.go", "../devcontainer/feature_dependencies.go", "../devcontainer/features.go", "../devcontainer/github_mcp.go",
		"../devcontainer/image_validate.go", "../devcontainer/imagebuilder*.go", "../devcontainer/installer.go", "../devcontainer/mise.go",
		"../devcontainer/mise_input.go", "../devcontainer/mise_lock.go", "../devcontainer/mount_validate.go", "../devcontainer/privileged_policy.go",
		"../devcontainer/provisioner*.go", "../devcontainer/toolchain_capture.go", "../devcontainer/build_limits.go",
		"../dockerutil/imagepin.go",
	}
	seen := 0
	for _, pattern := range files {
		paths, err := filepath.Glob(pattern)
		if err != nil || len(paths) == 0 {
			t.Fatalf("%s: %v %v", pattern, paths, err)
		}
		for _, path := range paths {
			if strings.HasSuffix(path, "_test.go") {
				continue
			}
			set := token.NewFileSet()
			file, err := parser.ParseFile(set, path, nil, 0)
			if err != nil {
				t.Fatal(err)
			}
			ast.Inspect(file, func(n ast.Node) bool {
				text, ok := errorText(n)
				if !ok || strings.Contains(text, "%w") {
					return true
				}
				seen++
				if kindOf(text) != Unknown {
					return true
				}
				if _, ok := noKind[text]; !ok {
					t.Errorf("%s: %q would be shown as %q", set.Position(n.Pos()), text, KindText(Unknown))
				}
				used[text] = true
				return true
			})
		}
	}
	if seen < 60 {
		t.Errorf("only %d sentences were found", seen)
	}
	for text := range noKind {
		if !used[text] {
			t.Errorf("%q is not in the code any more, or has a kind", text)
		}
	}
	for _, text := range []string{
		"privileged exec refused: the container environment sets a loader variable", "the container engine did not answer",
		"no base image in devcontainer config or runtime_image",
	} {
		if kindOf(text) == Unknown {
			t.Errorf("%q has no kind", text)
		}
	}
}

// errorText is the text of an errors.New or fmt.Errorf call.
func errorText(n ast.Node) (string, bool) {
	call, ok := n.(*ast.CallExpr)
	if !ok || len(call.Args) == 0 {
		return "", false
	}
	fn, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return "", false
	}
	if pkg, ok := fn.X.(*ast.Ident); !ok || pkg.Name+"."+fn.Sel.Name != "errors.New" && pkg.Name+"."+fn.Sel.Name != "fmt.Errorf" {
		return "", false
	}
	return literal(call.Args[0])
}

func literal(e ast.Expr) (string, bool) {
	switch v := e.(type) {
	case *ast.BasicLit:
		s, err := strconv.Unquote(v.Value)
		return s, err == nil
	case *ast.BinaryExpr:
		a, okA := literal(v.X)
		b, okB := literal(v.Y)
		return a + b, okA || okB
	}
	return "", false
}
