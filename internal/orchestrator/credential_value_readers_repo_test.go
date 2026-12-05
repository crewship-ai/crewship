package orchestrator

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// TestEveryCredentialValueReaderOutsideOrchestratorIsListed is the
// repository-wide twin of TestEveryCredentialValueReadIsGatedOrListed. That
// inventory covers this package's writers; a reader of a credential's value
// elsewhere never passes through this package's write gate, so it is invisible
// to it. Security review 4, finding 1 was exactly that: chatbridge mapped the
// agent's run credentials (PlainValue) into crew service env, outside every
// gate. Every function outside internal/orchestrator that touches a PlainValue
// field must be listed here with why it is safe; a new one fails until it is
// reviewed. The crew service env in particular must come from the server's
// crew_service decision (internal/api crewServiceEnvForRefs), never from here.
func TestEveryCredentialValueReaderOutsideOrchestratorIsListed(t *testing.T) {
	root := filepath.Join("..", "..")
	found := map[string]bool{}
	for _, dir := range []string{"internal", "cmd", "ee"} {
		base := filepath.Join(root, dir)
		err := filepath.WalkDir(base, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				if d == nil {
					return nil // optional top-level dir absent
				}
				return err
			}
			if d.IsDir() {
				if path == filepath.Join(root, "internal", "orchestrator") || d.Name() == "testdata" || d.Name() == "node_modules" {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			af, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(root, path)
			rel = filepath.ToSlash(rel)
			for _, decl := range af.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || fn.Body == nil {
					continue
				}
				ast.Inspect(fn.Body, func(n ast.Node) bool {
					if sel, ok := n.(*ast.SelectorExpr); ok && sel.Sel.Name == "PlainValue" {
						found[rel+"#"+fn.Name.Name] = true
					}
					return true
				})
			}
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", base, err)
		}
	}
	var problems []string
	for key := range found {
		if _, ok := outsideCredentialValueReaders[key]; !ok {
			problems = append(problems, "unlisted reader of a credential value outside internal/orchestrator: "+key+
				": decide it with creddelivery for the consumer it really reaches, then list it here")
		}
	}
	for key := range outsideCredentialValueReaders {
		if !found[key] {
			problems = append(problems, "stale entry "+key)
		}
	}
	sort.Strings(problems)
	for _, p := range problems {
		t.Error(p)
	}
}

var outsideCredentialValueReaders = map[string]string{
	"internal/api/agent_credential_readiness.go#resolveAgentCredentialReadiness": "readiness verdict for the UI, never returned as a value",
	"internal/api/assignments.go#loadAgentCredentials":                           "delegation hand-over, decided by gateDeliveredForHandover and rechecked after opening; the orchestrator write gate decides each write",
	"internal/api/provider_login_refresh.go#rerenderLoginCredential":             "re-renders a login the run's gate already allowed; written only through the orchestrator's login_file gate",
	"internal/api/query_handler.go#loadAgentCredentials":                         "peer-query hand-over, decided as agent_env by gateDeliveredForHandover and rechecked after opening",
	"internal/keeper/secrets/store.go#Reload":                                    "Keeper boot cache; /keeper/execute decides every use (ConsumerKeeper) before and after reading it",
	"internal/server/keeper.go#Get":                                              "adapter over the Keeper cache, same decision as above",
}
