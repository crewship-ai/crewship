package api

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/mooring"
	"github.com/crewship-ai/crewship/internal/sheetedit"
)

// Every request an editor sends, complete and valid: a person of another
// workspace is refused with it, whether they show their own session or the one
// the owner was given, and it changes nothing. The owner then sends the same
// bytes and succeeds. TestEditorSessionOfAnotherWorkspace names the routes.
func TestEditorWorkInAnotherWorkspace(t *testing.T) {
	ensureEncryptionKey(t)
	root := t.TempDir()
	db := sweepDB(t, root)
	caller, owner := fenceSeedTenant(t, db, "a"), fenceSeedTenant(t, db, "b")
	sweepSeed(t, db, root, caller)
	sweepSeed(t, db, root, owner)
	craftNativeEnableVersionHistory(t, db, true)
	r := sweepRouter(t, db, root)
	editorSessionDocuments(t, db, r, caller, owner)
	workbook := personLineBook(t, "2", "B")
	_, blank, _ := craftapps.Blank(craftapps.Sheet)
	d := r.craftNativeDocuments
	d.wordExport = func(context.Context, []byte) ([]byte, error) { return []byte("PK word"), nil }
	pins := map[string]string{}
	d.mu.Lock()
	pins["wordcraft"] = mooring.NewNativeStore(nil, d.applications["wordcraft"].Store).EnginePin()
	pins["gridcraft"] = mooring.NewNativeStore(nil, d.applications["gridcraft"].Store).EnginePin()
	d.mu.Unlock()
	for _, ten := range []*fenceTenant{caller, owner} {
		book := "bookPage-sweep-" + ten.tag
		mustExec(t, db, `INSERT INTO pages(id,workspace_id,slug,name,owner_user_id,spec_json) SELECT ?,workspace_id,?,name,owner_user_id,spec_json FROM pages WHERE id=?`, book, "book-"+ten.tag, ten.ids["craftPage"])
		mustExec(t, db, `INSERT INTO craft_native_documents(page_id,workspace_id,application_id,engine_revision,engine_sha256,editor_bundle) SELECT ?,workspace_id,application_id,engine_revision,engine_sha256,editor_bundle FROM craft_native_documents WHERE page_id=?`, book, "sheetPage-sweep-"+ten.tag)
		// Made here: its first version is the blank workbook of a new Sheet.
		for i, content := range [][]byte{blank, workbook} {
			if _, err := artifacts.NewVersionStore(db, artifacts.VersionOptions{Enabled: true, ContentType: craftapps.Sheet}).Apply(t.Context(), artifacts.VersionKey{WorkspaceID: ten.wsID, PageID: book},
				artifacts.VersionRequest{BaseVersion: int64(i), EntryPoint: "workbook.xlsx", Files: map[string]artifacts.VersionFile{"workbook.xlsx": {Content: content, MediaType: mooring.WorkbookMediaTypeXLSX}}},
				func(context.Context, *sql.Tx) (string, error) { return "user:" + ten.userID, nil }); err != nil {
				t.Fatal(err)
			}
		}
		for _, n := range []string{"1", "2"} {
			content := []byte(`{"text":"FENCEMARK-` + strings.ToUpper(ten.tag) + ` ` + n + `"}`)
			mustExec(t, db, `INSERT INTO craft_native_proposals(id,page_id,workspace_id,application_id,engine_pin,author_actor_id,request_id,base_version,summary,content_hash,content) VALUES(?,?,?,'wordcraft',?,'agent:fixture',?,1,'s',?,?)`,
				strings.Repeat(n, 31)+ten.tag, ten.ids["craftPage"], ten.wsID, pins["wordcraft"], "run:"+n, fmt.Sprintf("sha256:%x", sha256.Sum256(content)), content)
		}
	}
	d.mu.Lock()
	profile := d.profiles["gridcraft"]
	profile.Application, profile.Workbook = "gridcraft", true
	profile.Engine = &migrationTestGridCraft{workbook: migrationTestWorkbook(t, ""), reopenedJSON: []byte(`{"text":"FENCEMARK-B"}`), sha: sweepEngine}
	d.profiles["gridcraft"] = profile
	d.mu.Unlock()
	if d.human.agents == nil {
		t.Fatal("no agents, so no engine can change a Sheet")
	}
	d.human.agents.config.SheetEdit = func(CraftNativeDocumentProfile) sheetedit.Engine {
		return &lineTestEngine{next: personLineBook(t, "3", "B")}
	}

	type session struct{ token, id string }
	send := func(who *fenceTenant, ws, method, address string, s session, generation, body string) *httptest.ResponseRecorder {
		sep := "?"
		if strings.Contains(address, "?") {
			sep = "&"
		}
		req := httptest.NewRequest(method, "/api/v1/pages/"+address+sep+"workspace_id="+ws, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+who.token)
		req.Header.Set("Content-Type", "application/json")
		if s.token != "" {
			req.Header.Set("X-Craft-Session", s.token)
		}
		if generation != "" {
			req.Header.Set("X-Craft-Generation", generation)
		}
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		return rr
	}
	open := func(who *fenceTenant, page string) session {
		t.Helper()
		var got struct {
			Token string `json:"session_token"`
			ID    string `json:"session_id"`
		}
		rr := send(who, who.wsID, "POST", page+"/craft/sessions", session{}, "", `{}`)
		if rr.Code != http.StatusCreated || json.Unmarshal(rr.Body.Bytes(), &got) != nil || got.Token == "" || got.ID == "" {
			t.Fatalf("session on %s: %d %s", page, rr.Code, fenceTrim(rr.Body.String()))
		}
		return session{got.Token, got.ID}
	}
	done := map[string]bool{}
	// step sends one request as the stranger in every way, then as the owner.
	step := func(kind string, s, stranger session, generation, method, tail string, body any) map[string]any {
		t.Helper()
		raw := ""
		if body != nil {
			b, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			raw = string(b)
		}
		before := sweepSnapshot(t, db, "b")
		for _, ws := range []string{caller.wsID, owner.wsID} {
			for what, shown := range map[string]session{"their own": stranger, "the owner's": s} {
				rr := send(caller, ws, method, kind+"-b/craft/"+tail, shown, generation, raw)
				if rr.Code != http.StatusForbidden && rr.Code != http.StatusNotFound || strings.Contains(strings.ToUpper(rr.Body.String()), "FENCEMARK-B") {
					t.Errorf("%s %s of %s with %s session in %s: %d %s", method, tail, kind, what, ws, rr.Code, fenceTrim(rr.Body.String()))
				}
			}
		}
		after := sweepSnapshot(t, db, "b")
		for table, rows := range before {
			if table != "cli_tokens" && rows != after[table] {
				t.Errorf("%s %s of %s changed %s\n- %s\n+ %s", method, tail, kind, table, fenceTrim(rows), fenceTrim(after[table]))
			}
		}
		rr := send(owner, owner.wsID, method, kind+"-b/craft/"+tail, s, generation, raw)
		if rr.Code/100 != 2 {
			t.Errorf("%s %s of %s by its owner: %d %s", method, tail, kind, rr.Code, fenceTrim(rr.Body.String()))
		}
		route, _, _ := strings.Cut(tail, "?")
		if strings.HasPrefix(route, "proposals/") {
			parts := strings.Split(route, "/")
			parts[1] = "ncp_none"
			route = strings.Join(parts, "/")
		}
		done[method+" "+route] = rr.Code/100 == 2
		out := map[string]any{}
		_ = json.Unmarshal(rr.Body.Bytes(), &out)
		return out
	}
	generationOf := func(lease map[string]any) string {
		t.Helper()
		g, _ := lease["generation"].(string)
		if g == "" {
			t.Fatalf("no generation in %v", lease)
		}
		return g
	}
	head := func(page string) (version string) {
		t.Helper()
		if err := db.QueryRow(`SELECT latest_version FROM artifact_version_heads WHERE page_id=?`, page).Scan(&version); err != nil {
			t.Fatal(err)
		}
		return version
	}
	snapshot := func(app, page string, s session, generation, revision string, content []byte) map[string]any {
		return map[string]any{"workspaceId": owner.wsID, "pageId": page, "applicationId": app, "enginePin": pins[app], "sessionId": s.id, "generation": generation,
			"baseVersion": head(page), "editorRevision": revision, "contentHash": fmt.Sprintf("sha256:%x", sha256.Sum256(content)), "bytes": content}
	}

	// A Word document, from opening it to handing it over.
	page := owner.ids["craftPage"]
	s, stranger := open(owner, "craft-b"), open(caller, "craft-a")
	word := func(generation, method, tail string, body any) map[string]any {
		t.Helper()
		return step("craft", s, stranger, generation, method, tail, body)
	}
	for _, tail := range []string{"document", "document/calculation", "document/versions", "document/versions/1", "document/export.docx", "lease", "proposals", "proposals/" + strings.Repeat("1", 31) + "b"} {
		word("", "GET", tail, nil)
	}
	g := generationOf(word("", "POST", "lease", struct{}{}))
	word("", "POST", "lease/release", map[string]string{"generation": g})
	g = generationOf(word("", "POST", "lease/acquire", struct{}{}))
	word("", "POST", "lease/renew", map[string]string{"generation": g})
	saved := snapshot("wordcraft", page, s, g, "rev:save", []byte(`{"text":"FENCEMARK-B saved"}`))
	word("", "POST", "document/save", saved)
	word("", "POST", "document/reconcile", saved)
	word("", "POST", "document/import", snapshot("wordcraft", page, s, g, "rev:import", []byte(`{"text":"FENCEMARK-B imported"}`)))
	restore := snapshot("wordcraft", page, s, g, "rev:restore", nil)
	restore["targetVersion"] = "1"
	word("", "POST", "document/restore", restore)
	word("", "POST", "proposals/"+strings.Repeat("1", 31)+"b/reject", struct{}{})
	word("", "POST", "proposals/"+strings.Repeat("2", 31)+"b/accept", map[string]string{"sessionId": s.id, "generation": g})
	word("", "POST", "document/share", map[string]string{"workspaceId": owner.wsID, "pageId": page, "applicationId": "wordcraft", "enginePin": pins["wordcraft"], "sessionId": s.id, "generation": g, "baseVersion": head(page), "targetVersion": head(page)})
	word("", "POST", "sessions/reauthorize", struct{}{})
	first := s
	s = open(owner, "craft-b")
	asked := word("", "POST", "lease/request-handoff", struct{}{})
	s = first
	word("", "POST", "lease/handoff", map[string]any{"generation": g, "request_id": asked["request_id"]})

	// A Sheet: the file, its history, a change of rows and taking one back.
	page = "bookPage-sweep-b"
	s, stranger = open(owner, "book-b"), open(caller, "book-a")
	sheet := func(generation, method, tail string, body any) map[string]any {
		t.Helper()
		return step("book", s, stranger, generation, method, tail, body)
	}
	sheet("", "GET", "document/export.xlsx", nil)
	sheet("", "GET", "document/operations?from=1", nil)
	g = generationOf(sheet("", "POST", "lease/acquire", struct{}{}))
	sheet(g, "POST", "document/action", sheetActionRequest{Session: s.id, Pin: pins["gridcraft"], Base: "2", Attempt: "unique-1234", Sheet: "Sheet1", Action: "insert_rows", Range: "1"})
	sheet(g, "GET", "document/action?attemptId=unique-1234", nil)
	mustExec(t, db, `INSERT INTO craft_version_undos(workspace_id,page_id,operation_id,version,restored,skipped,created_at) VALUES(?,?,'agent-change',3,1,0,'2026-12-28T00:00:00.000Z')`, owner.wsID, page)
	sheet(g, "POST", "document/undo", map[string]string{"operation_id": "agent-change"})
	// The engine gave up on the file; the person asks for another try.
	mustExec(t, db, `INSERT INTO sheet_recalculations(page_id,workspace_id,source_sha256,state,reason,attempts,created_at,updated_at)
		SELECT h.page_id,h.workspace_id,json_extract(f.value,'$.hash'),'failed','timeout',3,'2026-12-28T00:00:00.000Z','2026-12-28T00:00:00.000Z'`+sheetVersionFrom+sheetHeadWhere+` AND h.page_id=?
		ON CONFLICT(page_id,source_sha256) DO UPDATE SET state='failed',reason='timeout'`, 0, page)
	sheet("", "POST", "document/calculation", map[string]string{"action": "retry", "version": head(page)})

	// A Sheet from before workbooks: its original file and the conversion.
	s, stranger = open(owner, "legacy-b"), open(caller, "legacy-a")
	step("legacy", s, stranger, "", "GET", "document/original-workbook", nil)
	step("legacy", s, stranger, "", "POST", "document/migrate-workbook", nil)

	// The stream needs a connection.
	server := httptest.NewServer(r)
	defer server.Close()
	stream := func(who *fenceTenant, ws, page string, s session) (int, string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, "GET", server.URL+"/api/v1/pages/"+page+"/craft/events?workspace_id="+ws, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+who.token)
		req.Header.Set("X-Craft-Session", s.token)
		res, err := server.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		return res.StatusCode, res.Header.Get("Content-Type")
	}
	s, stranger = open(owner, "craft-b"), open(caller, "craft-a")
	for _, ws := range []string{caller.wsID, owner.wsID} {
		for _, shown := range []session{stranger, s} {
			if code, kind := stream(caller, ws, "craft-b", shown); code != http.StatusForbidden && code != http.StatusNotFound {
				t.Errorf("their stream in %s: %d %s", ws, code, kind)
			}
		}
	}
	code, kind := stream(owner, owner.wsID, "craft-b", s)
	if code != http.StatusOK || !strings.HasPrefix(kind, "text/event-stream") {
		t.Errorf("own stream: %d %s", code, kind)
	}
	done["GET events"] = code == http.StatusOK

	// Closing the page. Had the stranger ended this session, the owner could
	// not end it any more.
	s, stranger = open(owner, "craft-b"), open(caller, "craft-a")
	word("", "POST", "sessions/end", nil)

	for _, route := range editorSessionRoutes {
		if !done[route] {
			t.Errorf("the owner never succeeded with %s", route)
		}
	}
}
