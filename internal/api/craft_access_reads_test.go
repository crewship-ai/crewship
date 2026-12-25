package api

import (
	"go/ast"
	"go/parser"
	"go/token"
	"testing"
)

// A direct SQL literal would still pass the authorization tests but bypass
// statement reuse. Check the actual call sites as well as pool registration.
func TestCraftFixedAccessReads(t *testing.T) {
	sites := map[string]string{
		"../chataudience/receipt.go":      "TrustedReceiptQuery",
		"pages_artifact_run_authority.go": "liveArtifactPrincipalQuery",
		"craft_native_agent_created.go":   "createdDocumentsQuery",
		"original_human_credential.go":    "originalSessionQuery",
		"pages_private_audience.go":       "privatePageReaderQuery",
		"crew_shared_documents.go":        "crewDocumentAccessQuery",
		"pages_human_membership.go":       "contentHumanRoleQuery",
		"pages_artifact_policy.go":        "artifactCreationPolicyQuery",
	}
	parse := func(path string) *ast.File {
		f, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		return f
	}
	manager := parse("craft_native_agent.go")
	for path, name := range sites {
		registered, used := false, false
		ast.Inspect(manager, func(n ast.Node) bool {
			if id, ok := n.(*ast.Ident); ok && id.Name == name {
				registered = true
			}
			return true
		})
		ast.Inspect(parse(path), func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if ok && (sel.Sel.Name == "Row" || sel.Sel.Name == "Rows") {
				if id, ok := sel.X.(*ast.Ident); ok && id.Name == name {
					used = true
				}
			}
			return true
		})
		if !registered || !used {
			t.Errorf("%s in %s: registered=%t used=%t", name, path, registered, used)
		}
	}
}
