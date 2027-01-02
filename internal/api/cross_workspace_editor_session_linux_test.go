package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/mooring"
)

// editorSessionRoutes are the routes that ask for an open editor session. A new
// one is added here by hand, so that it cannot come or go unnoticed.
var editorSessionRoutes = []string{
	"GET document",
	"GET document/action",
	"GET document/calculation",
	"GET document/export.docx",
	"GET document/export.xlsx",
	"GET document/operations",
	"GET document/original-workbook",
	"GET document/versions",
	"GET document/versions/1",
	"GET events",
	"GET lease",
	"GET proposals",
	"GET proposals/ncp_none",
	"POST document/action",
	"POST document/calculation",
	"POST document/import",
	"POST document/migrate-workbook",
	"POST document/reconcile",
	"POST document/restore",
	"POST document/save",
	"POST document/share",
	"POST document/undo",
	"POST lease",
	"POST lease/acquire",
	"POST lease/handoff",
	"POST lease/release",
	"POST lease/renew",
	"POST lease/request-handoff",
	"POST proposals/ncp_none/accept",
	"POST proposals/ncp_none/reject",
	"POST sessions/end",
	"POST sessions/reauthorize",
}

// An editor session belongs to one document. A person with a valid session on a
// document of their own must not get anywhere with it on a document of another
// workspace, nor with a session the owner of that document was given.
func TestEditorSessionOfAnotherWorkspace(t *testing.T) {
	for _, role := range []string{"", "MEMBER"} {
		name := "stranger"
		if role != "" {
			name = "member_there"
		}
		t.Run(name, func(t *testing.T) { editorSessionElsewhere(t, role) })
	}
}

func editorSessionElsewhere(t *testing.T, roleThere string) {
	ensureEncryptionKey(t)
	root := t.TempDir()
	db := sweepDB(t, root)
	caller, owner := fenceSeedTenant(t, db, "a"), fenceSeedTenant(t, db, "b")
	sweepSeed(t, db, root, caller)
	sweepSeed(t, db, root, owner)
	r := sweepRouter(t, db, root)
	editorSessionDocuments(t, db, r, caller, owner)
	if roleThere != "" {
		mustExec(t, db, `INSERT INTO workspace_members (id,workspace_id,user_id,role) VALUES ('wm-second',?,?,?)`, owner.wsID, caller.userID, roleThere)
	}

	send := func(who *fenceTenant, method, path, ws, session string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "/api/v1/pages/"+path+"?workspace_id="+ws, strings.NewReader("{}"))
		ctx, cancel := context.WithTimeout(req.Context(), 3*time.Second)
		defer cancel()
		req = req.WithContext(ctx)
		req.Header.Set("Authorization", "Bearer "+who.token)
		req.Header.Set("Content-Type", "application/json")
		if session != "" {
			req.Header.Set("X-Craft-Session", session)
		}
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		return rr
	}
	open := func(who *fenceTenant, kind string) string {
		rr := send(who, http.MethodPost, kind+who.tag+"/craft/sessions", who.wsID, "")
		var got struct {
			Token string `json:"session_token"`
		}
		if rr.Code != http.StatusCreated || json.Unmarshal(rr.Body.Bytes(), &got) != nil || got.Token == "" {
			t.Fatalf("session of %s on their own document: %d %s", who.tag, rr.Code, fenceTrim(rr.Body.String()))
		}
		return got.Token
	}
	kinds := []string{"craft-", "sheet-", "legacy-"} // a Word document, a Sheet and a Sheet in the old format
	mine, theirs := map[string]string{}, map[string]string{}
	for _, kind := range kinds {
		mine[kind], theirs[kind] = open(caller, kind), open(owner, kind)
	}

	const refusal = "native Craft access denied"
	var routes []string
	for path, methods := range r.mux.Routes() {
		tail, ok := strings.CutPrefix(path, "/api/v1/pages/{slug}/craft/")
		if !ok {
			continue
		}
		tail = strings.NewReplacer("{version}", "1", "{proposalID}", "ncp_none").Replace(tail)
		if strings.Contains(tail, "{") {
			continue // not a session route: its own id is swapped in TestCrossWorkspaceEveryRoute
		}
		for _, m := range methods {
			// Only what asks for a session: without one the owner is refused too.
			rr := send(owner, m, "craft-"+owner.tag+"/craft/"+tail, owner.wsID, "")
			if rr.Code == http.StatusForbidden && strings.Contains(rr.Body.String(), refusal) {
				routes = append(routes, m+" "+tail)
			}
		}
	}
	sort.Strings(routes)
	if !slices.Equal(routes, editorSessionRoutes) {
		t.Fatalf("these ask for an editor session:\n%s\nexpected:\n%s", strings.Join(routes, "\n"), strings.Join(editorSessionRoutes, "\n"))
	}

	before, elsewhere := sweepSnapshot(t, db, "b"), map[string]bool{}
	for _, route := range routes {
		method, tail, _ := strings.Cut(route, " ")
		for _, kind := range kinds {
			for _, try := range []struct{ what, page, ws, session string }{
				{"own session, their document", kind + "b", caller.wsID, mine[kind]},
				{"own session, their document and workspace", kind + "b", owner.wsID, mine[kind]},
				{"own session, own document, their workspace", kind + "a", owner.wsID, mine[kind]},
				{"their session, their document", kind + "b", caller.wsID, theirs[kind]},
				{"their session, their document and workspace", kind + "b", owner.wsID, theirs[kind]},
				{"their session, own document", kind + "a", caller.wsID, theirs[kind]},
			} {
				rr := send(caller, method, try.page+"/craft/"+tail, try.ws, try.session)
				elsewhere[route+strconv.Itoa(rr.Code)+rr.Body.String()] = true
				if rr.Code != http.StatusForbidden && rr.Code != http.StatusNotFound {
					t.Errorf("%s with %s (%s): %d %s", route, try.what, kind, rr.Code, fenceTrim(rr.Body.String()))
				}
				if strings.Contains(strings.ToUpper(rr.Body.String()), "FENCEMARK-B") {
					t.Errorf("%s with %s (%s) shows their text: %s", route, try.what, kind, fenceTrim(rr.Body.String()))
				}
			}
		}
	}
	after := sweepSnapshot(t, db, "b")
	for table, rows := range before {
		if table != "cli_tokens" && rows != after[table] {
			t.Errorf("%s of the other workspace changed\n- %s\n+ %s", table, fenceTrim(rows), fenceTrim(after[table]))
		}
	}

	// The same requests get past the session check for the person it was given
	// to, on at least one of the documents: the answer is not a refusal of the
	// session and not one the caller got. A request may end the session.
	var refused []string
	for _, route := range routes {
		method, tail, _ := strings.Cut(route, " ")
		passed, replies := false, ""
		for _, kind := range kinds {
			rr := send(owner, method, kind+"b/craft/"+tail, owner.wsID, open(owner, kind))
			passed = passed || rr.Code != http.StatusForbidden && rr.Code != http.StatusUnauthorized && !elsewhere[route+strconv.Itoa(rr.Code)+rr.Body.String()]
			replies += fmt.Sprintf(" %s%d %s", kind, rr.Code, fenceTrim(rr.Body.String()))
		}
		t.Logf("OWN %s:%s", route, replies)
		if !passed {
			refused = append(refused, route+":"+replies)
		}
	}
	if len(refused) > 0 {
		t.Errorf("the owner's own session is refused too, so these prove nothing:\n%s", strings.Join(refused, "\n"))
	}
}

// editorSessionDocuments gives both tenants a stored Word document, a stored
// Sheet and one still in the format before workbooks, so a refusal is about the session and not about a missing file.
func editorSessionDocuments(t *testing.T, db *sql.DB, r *Router, tenants ...*fenceTenant) {
	t.Helper()
	d := r.craftNativeDocuments
	d.mu.Lock()
	word := d.applications["wordcraft"]
	word.Store.Validate = func(context.Context, []byte) error { return nil }
	d.applications["wordcraft"] = word
	sheet := mooring.NativeStoreConfig{Application: "gridcraft", Format: mooring.NativeFormatWorkbook, EngineRevision: strings.Repeat("a", 40), EngineSHA256: sweepEngine,
		EditorBundle: strings.Repeat("c", 64), Validate: func(context.Context, []byte) error { return nil }}
	d.applications["gridcraft"] = craftNativeApplication{Store: sheet, EditorURL: "/_editor/b/" + sheet.EditorBundle + "/index.html"}
	d.mu.Unlock()
	for _, ten := range tenants {
		mark := "FENCEMARK-" + strings.ToUpper(ten.tag)
		stored := []struct{ app, page string }{{"wordcraft", ten.ids["craftPage"]}}
		for kind, revision := range map[string]string{"sheet": sheet.EngineRevision, "legacy": "e68d192282499bed81a9800d742cb9b239d367e5"} {
			page := kind + "Page-sweep-" + ten.tag
			mustExec(t, db, `INSERT INTO pages(id,workspace_id,slug,name,owner_user_id,spec_json,created_at,updated_at) SELECT ?,workspace_id,?,name,owner_user_id,spec_json,created_at,updated_at FROM pages WHERE id=?`, page, kind+"-"+ten.tag, ten.ids["craftPage"])
			mustExec(t, db, `INSERT INTO craft_native_documents(page_id,workspace_id,application_id,engine_revision,engine_sha256,editor_bundle) VALUES(?,?,'gridcraft',?,?,?)`, page, ten.wsID, revision, sheet.EngineSHA256, sheet.EditorBundle)
			stored = append(stored, struct{ app, page string }{"gridcraft", page})
		}
		for _, doc := range stored {
			app, id := doc.app, doc.page
			if _, err := artifacts.NewVersionStore(db, artifacts.VersionOptions{Enabled: true, ContentType: app}).Apply(t.Context(), artifacts.VersionKey{WorkspaceID: ten.wsID, PageID: id},
				artifacts.VersionRequest{EntryPoint: "document.json", Files: map[string]artifacts.VersionFile{"document.json": {Content: []byte(`{"text":"` + mark + `"}`), MediaType: "application/json"}}},
				func(context.Context, *sql.Tx) (string, error) { return "user:" + ten.userID, nil }); err != nil {
				t.Fatalf("%s of %s: %v", app, ten.tag, err)
			}
		}
	}
}
