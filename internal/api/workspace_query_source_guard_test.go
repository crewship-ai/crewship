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

// rawWorkspaceReadAllowlist records every function in this package that may
// read ?workspace_id= or X-Workspace-ID itself, keyed "file:function" (a
// package-level var keyed by its name), with the reason it is safe. A new read
// elsewhere in an allowlisted file still fails.
var rawWorkspaceReadAllowlist = map[string]string{
	"middleware.go:pathAndQueryWorkspaceAgree":                    "resolves both references to compare them; never chooses the tenant",
	"middleware.go:RequireWorkspace":                              "the middleware that resolves the value and checks membership before writing the context",
	"middleware.go:RequireWorkspaceOrInstanceAdmin":               "the middleware that resolves the value and checks membership or instance administration",
	"middleware.go:OptionalWorkspaceRole":                         "resolves the value through the caller's membership before writing the context",
	"middleware.go:internalWsCtx":                                 internalTokenBound,
	"restricted_private_custody.go:restrictedPrivateCustody":      "admission pre-check only; the store re-checks against the validated context",
	"restricted_shared_artifact.go:restrictedSharedArtifact":      "Guest admission pre-check only, joined to the caller's membership; the handler re-checks under its writer fence",
	"pages_draft_key.go:localDraftWorkspace":                      "draft-key recovery resolves membership itself under the writer fence",
	"pages_artifact_slides.go:serveArtifactSlides":                "rejects disagreement with the key's own workspace; never chooses the tenant",
	"mooring_collab_agent_paged_read.go:collaborationPageQuery":   "rejects any query other than the already-bound workspace",
	"documents_draft_authority.go:authenticateDocumentDraftAgent": "compares the header with the run principal's stored workspace; never chooses the tenant",
	"message_feedback.go:Delete":                                  "every statement also requires a membership row for the caller in that workspace",
	"audit_head.go:auditHead":                                     "auditResealAuthority checks the caller's authority over the named workspace",
	"agent_config.go:loadAgentData":                               internalTokenBound,
	"assignments.go:Get":                                          internalTokenBound,
	"chat_attachments_internal.go:authorizeRunRead":               internalTokenBound,
	"credential_grant_snapshot.go:CredentialGrants":               internalTokenBound,
	"internal.go:requireInternal":                                 internalTokenBound,
	"internal_credentials.go:ListCredentials":                     internalTokenBound,
	"internal_credentials.go:UpdateCredentialStatus":              internalTokenBound,
	"internal_credentials_mutate.go:envelope":                     internalTokenBound,
	"internal_crew_telemetry.go:WorkspaceCrewTelemetry":           internalTokenBound,
	"internal_hire.go:Hire":                                       internalTokenBound,
	"internal_notifications.go:ListChannels":                      internalTokenBound,
	"internal_routines.go:CreateSchedule":                         internalTokenBound,
	"internal_skills.go:Generate":                                 internalTokenBound,
	"internal_status.go:WorkspaceOverview":                        internalTokenBound,
	"internal_status.go:ListCrews":                                internalTokenBound,
	"internal_status.go:CreateCrew":                               internalTokenBound,
	"internal_status.go:CreateAgent":                              internalTokenBound,
	"internal_status.go:ListCrewConnections":                      internalTokenBound,
	"issue_attachments_internal.go:resolveIssue":                  internalTokenBound,
	"issues_internal.go:List":                                     internalTokenBound,
	"issues_internal.go:Get":                                      internalTokenBound,
	"issues_internal.go:ListComments":                             internalTokenBound,
	"missions_internal.go:Start":                                  internalTokenBound,
	"missions_internal.go:Get":                                    internalTokenBound,
	"run_status.go:Status":                                        internalTokenBound,
	"skills_author_handler.go:Author":                             internalTokenBound,
}

// isWorkspaceKey reports whether a string literal names the raw workspace
// reference: the query/form key or the header (any case).
func isWorkspaceKey(e ast.Expr) bool {
	lit, ok := e.(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return false
	}
	arg, err := strconv.Unquote(lit.Value)
	return err == nil && (arg == "workspace_id" || strings.EqualFold(arg, "X-Workspace-ID"))
}

// rawWorkspaceRead reports whether n reads the raw workspace reference from a
// request: X.Get / X.Values / X.FormValue / X.PostFormValue with the key, or
// indexing a Query() result, a Form, a PostForm or a Header with it.
func rawWorkspaceRead(n ast.Node) bool {
	switch x := n.(type) {
	case *ast.CallExpr:
		sel, ok := x.Fun.(*ast.SelectorExpr)
		if !ok || len(x.Args) != 1 {
			return false
		}
		switch sel.Sel.Name {
		case "Get", "Values", "FormValue", "PostFormValue":
			return isWorkspaceKey(x.Args[0])
		}
	case *ast.IndexExpr:
		if !isWorkspaceKey(x.Index) {
			return false
		}
		switch v := x.X.(type) {
		case *ast.CallExpr:
			sel, ok := v.Fun.(*ast.SelectorExpr)
			return ok && sel.Sel.Name == "Query"
		case *ast.SelectorExpr:
			return v.Sel.Name == "Form" || v.Sel.Name == "PostForm" || v.Sel.Name == "Header"
		}
	}
	return false
}

// TestNoHandlerReadsRawWorkspaceQuery fails on any read of ?workspace_id= or
// X-Workspace-ID outside the allowlisted functions. Same three-case discipline
// as the path guard: a new read fails with file:line, the listed functions
// pass, and a stale entry or a broken walker fails instead of passing
// vacuously.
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
		for _, decl := range file.Decls {
			owner := ""
			switch d := decl.(type) {
			case *ast.FuncDecl:
				owner = d.Name.Name
			case *ast.GenDecl:
				for _, spec := range d.Specs {
					if vs, ok := spec.(*ast.ValueSpec); ok && len(vs.Names) > 0 {
						owner = vs.Names[0].Name
						break
					}
				}
			}
			key := name + ":" + owner
			ast.Inspect(decl, func(n ast.Node) bool {
				if n == nil || !rawWorkspaceRead(n) {
					return true
				}
				found[key]++
				if _, allowed := rawWorkspaceReadAllowlist[key]; !allowed {
					offenders = append(offenders, fset.Position(n.Pos()).String()+" ("+key+")")
				}
				return true
			})
		}
	}
	if scanned < 50 {
		t.Fatalf("only %d source files scanned; the walker is broken, not the package clean", scanned)
	}
	for key, reason := range rawWorkspaceReadAllowlist {
		if found[key] == 0 {
			t.Errorf("allowlisted %s (%s) no longer reads workspace_id or X-Workspace-ID; drop or rename the entry", key, reason)
		}
	}
	for _, pos := range offenders {
		t.Errorf("%s: reads the raw workspace_id / X-Workspace-ID.\n"+
			"RequireWorkspace accepts an id or a slug and stores the resolved, membership-checked id in the context. "+
			"Use WorkspaceIDFromContext(r.Context()). If this read is genuinely safe, add the function to "+
			"rawWorkspaceReadAllowlist with the reason.", pos)
	}
}

func TestRawWorkspaceReadMatchesEveryForm(t *testing.T) {
	for src, want := range map[string]bool{
		`r.URL.Query().Get("workspace_id")`:   true,
		`r.Header.Get("x-workspace-id")`:      true,
		`r.Header.Values("X-Workspace-ID")`:   true,
		`r.FormValue("workspace_id")`:         true,
		`r.PostFormValue("workspace_id")`:     true,
		`r.URL.Query()["workspace_id"]`:       true,
		`r.Form["workspace_id"]`:              true,
		`r.PostForm["workspace_id"]`:          true,
		`r.Header["X-Workspace-Id"]`:          true,
		`payload["workspace_id"]`:             false,
		`r.URL.Query().Get("agent_id")`:       false,
		`WorkspaceIDFromContext(r.Context())`: false,
	} {
		expr, err := parser.ParseExpr(src)
		if err != nil {
			t.Fatalf("parse %s: %v", src, err)
		}
		got := false
		ast.Inspect(expr, func(n ast.Node) bool {
			if n != nil && rawWorkspaceRead(n) {
				got = true
			}
			return true
		})
		if got != want {
			t.Errorf("%s: matched = %v, want %v", src, got, want)
		}
	}
}
