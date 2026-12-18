package api

// workspace_query_source_guard_test.go — the companion to
// TestNoHandlerReadsWorkspaceFromPath for the other two workspace sources.
//
// RequireWorkspace accepts ?workspace_id= and X-Workspace-ID as an id OR a
// slug, checks membership, and stores the resolved id in the context. A
// handler behind it that re-reads the raw value has the unresolved spelling:
// a slug, or an id that was never the one membership was checked against.
// Connector install did exactly that and wrote rows into whatever workspace
// the raw value named. The rule is the same as for the path: scope by
// WorkspaceIDFromContext.

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

const internalTokenBound = "internal-token route: requireInternal refuses a ?workspace_id that differs from the token's binding and injects it when omitted"

// rawWorkspaceReadAllowlist records every file in this package that may read
// ?workspace_id= or X-Workspace-ID itself, with the reason it is safe.
var rawWorkspaceReadAllowlist = map[string]string{
	"middleware.go":                      "the middleware that resolves the value and checks membership before writing the context",
	"restricted_private_custody.go":      "admission pre-check only; the store re-checks against the validated context",
	"restricted_shared_artifact.go":      "Guest admission pre-check only, joined to the caller's membership; the handler re-checks under its writer fence",
	"pages_draft_key.go":                 "draft-key recovery resolves membership itself under the writer fence",
	"pages_artifact_slides.go":           "rejects disagreement with the key's own workspace; never chooses the tenant",
	"mooring_collab_agent_paged_read.go": "rejects any query other than the already-bound workspace",
	"documents_draft_authority.go":       "compares the header with the run principal's stored workspace; never chooses the tenant",
	"message_feedback.go":                "every statement also requires a membership row for the caller in that workspace",
	"audit_head.go":                      "auditResealAuthority checks the caller's authority over the named workspace",
	"agent_config.go":                    internalTokenBound,
	"assignments.go":                     internalTokenBound,
	"chat_attachments_internal.go":       internalTokenBound,
	"credential_grant_snapshot.go":       internalTokenBound,
	"internal.go":                        internalTokenBound,
	"internal_credentials.go":            internalTokenBound,
	"internal_credentials_mutate.go":     internalTokenBound,
	"internal_crew_telemetry.go":         internalTokenBound,
	"internal_hire.go":                   internalTokenBound,
	"internal_notifications.go":          internalTokenBound,
	"internal_routines.go":               internalTokenBound,
	"internal_skills.go":                 internalTokenBound,
	"internal_status.go":                 internalTokenBound,
	"issue_attachments_internal.go":      internalTokenBound,
	"issues_internal.go":                 internalTokenBound,
	"missions_internal.go":               internalTokenBound,
	"run_status.go":                      internalTokenBound,
	"skills_author_handler.go":           internalTokenBound,
}

// TestNoHandlerReadsRawWorkspaceQuery fails on any X.Get("workspace_id") or
// X.Get("X-Workspace-ID") outside the allowlist. Same three-case discipline as
// the path guard: a new read fails with file:line, the listed files pass, and
// a stale entry or a broken walker fails instead of passing vacuously.
func TestNoHandlerReadsRawWorkspaceQuery(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read package dir: %v", err)
	}
	fset := token.NewFileSet()
	found := map[string]int{}
	var offenders []string
	scanned := 0
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := os.ReadFile(filepath.Clean(name))
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		file, err := parser.ParseFile(fset, name, src, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		scanned++
		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || len(call.Args) != 1 {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "Get" {
				return true
			}
			lit, ok := call.Args[0].(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			arg, err := strconv.Unquote(lit.Value)
			if err != nil || (arg != "workspace_id" && !strings.EqualFold(arg, "X-Workspace-ID")) {
				return true
			}
			found[name]++
			if _, allowed := rawWorkspaceReadAllowlist[name]; !allowed {
				offenders = append(offenders, fset.Position(call.Pos()).String())
			}
			return true
		})
	}
	if scanned < 50 {
		t.Fatalf("only %d source files scanned; the walker is broken, not the package clean", scanned)
	}
	for file, reason := range rawWorkspaceReadAllowlist {
		if found[file] == 0 {
			t.Errorf("allowlisted %s (%s) no longer reads workspace_id or X-Workspace-ID; drop or rename the entry", file, reason)
		}
	}
	for _, pos := range offenders {
		t.Errorf("%s: reads the raw workspace_id / X-Workspace-ID.\n"+
			"RequireWorkspace accepts an id or a slug and stores the resolved, membership-checked id in the context. "+
			"Use WorkspaceIDFromContext(r.Context()). If this read is genuinely safe, add the file to "+
			"rawWorkspaceReadAllowlist with the reason.", pos)
	}
}
