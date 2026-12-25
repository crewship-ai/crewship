package api

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
)

func archiveDeleteCall(t *testing.T, h *PageHandler, ws, user, role, slug, body string) *httptest.ResponseRecorder {
	t.Helper()
	r := pagesRequest(t, "POST", "/api/v1/pages/"+slug+"/archive/delete", ws, user, role, body)
	r.SetPathValue("slug", slug)
	w := httptest.NewRecorder()
	h.DeleteArchivedPage(w, r)
	return w
}

func pageStateNow(t *testing.T, db *sql.DB, page string) string {
	t.Helper()
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	state, err := pageContentState(t.Context(), tx, page)
	if err != nil {
		t.Fatal(err)
	}
	return state
}

func archiveConfirm(version int, state string) string {
	return fmt.Sprintf(`{"confirm":true,"pages_version":%d,"content_state":%q}`, version, state)
}

// The archive's deletion has exactly the rights of DELETE, in its dry run and
// in its confirmation, and a dry run leaves nothing behind.
func TestArchivedPageDeleteHasTheRightsOfDelete(t *testing.T) {
	for _, tc := range []struct {
		name, role   string
		private, own bool
	}{
		{"own page", "MEMBER", false, true},
		{"admin, shared", "ADMIN", false, false},
		{"workspace owner, shared", "OWNER", false, false},
		{"workspace owner, private", "OWNER", true, false},
		{"admin, private", "ADMIN", true, false},
		{"manager, shared", "MANAGER", false, false},
		{"member", "MEMBER", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, _, _, ws, _ := newPagesFixture(t)
			pageAuthorityUser(t, h.db, ws, "author", "MEMBER")
			pageAuthorityUser(t, h.db, ws, "deleter", tc.role)
			owner := "author"
			if tc.own {
				owner = "deleter"
			}
			for _, id := range []string{"plain", "stored"} {
				mustExec(t, h.db, `INSERT INTO pages(id,workspace_id,slug,name,owner_user_id,spec_json,private_audience,archived_at,pages_version) VALUES(?,?,?,'Page',?,'{}',?,'2026-12-01T00:00:00Z',4)`, id, ws, id, owner, tc.private)
			}
			want := pageAuthorityDelete(t, h, ws, "deleter", tc.role, "plain").Code
			records := func() int {
				return pageAuthorityCount(t, h.db, `SELECT (SELECT count(*) FROM audit_logs WHERE entity_id='stored')+(SELECT count(*) FROM journal_entries WHERE json_extract(payload,'$.entity_id')='stored')`)
			}
			state := pageStateNow(t, h.db, "stored")
			dry := archiveDeleteCall(t, h, ws, "deleter", tc.role, "@stored", `{"dry_run":true}`)
			if want == 204 {
				var got pageDeletePreviewWire
				if dry.Code != 200 || json.Unmarshal(dry.Body.Bytes(), &got) != nil || len(got.ContentState) != 64 || got != (pageDeletePreviewWire{DryRun: true, PageID: "stored", Page: "stored", PagesVersion: 4, ContentState: got.ContentState}) {
					t.Fatalf("dry run %d %s", dry.Code, dry.Body)
				}
			} else if dry.Code != want {
				t.Fatalf("dry run %d %s, DELETE gave %d", dry.Code, dry.Body, want)
			}
			if records() != 0 || pageAuthorityCount(t, h.db, `SELECT count(*) FROM pages WHERE id='stored'`) != 1 {
				t.Fatal("the dry run left a change")
			}
			if w := archiveDeleteCall(t, h, ws, "deleter", tc.role, "@stored", archiveConfirm(4, state)); w.Code != want {
				t.Fatalf("confirm %d %s, DELETE gave %d", w.Code, w.Body, want)
			}
			plain := pageAuthorityCount(t, h.db, `SELECT count(*) FROM audit_logs WHERE entity_id='plain'`)
			if n := pageAuthorityCount(t, h.db, `SELECT count(*) FROM audit_logs WHERE entity_id='stored'`); n != plain {
				t.Fatalf("%d audit rows, DELETE wrote %d", n, plain)
			}
			left := pageAuthorityCount(t, h.db, `SELECT count(*) FROM pages WHERE id='stored'`)
			if (want == 204) != (left == 0) {
				t.Fatalf("%d pages left after %d", left, want)
			}
		})
	}
}

func TestArchivedPageDeleteNeedsTheArchiveAndThePreview(t *testing.T) {
	h, _, _, ws, owner := newPagesFixture(t)
	mustExec(t, h.db, `INSERT INTO pages(id,workspace_id,slug,name,owner_user_id,spec_json,archived_at,pages_version) VALUES('old',?,'old','Old',?,'{}','2026-12-01T00:00:00Z',4)`, ws, owner)
	call := func(body string, code int) {
		t.Helper()
		if w := archiveDeleteCall(t, h, ws, owner, "OWNER", "old", body); w.Code != code {
			t.Fatalf("%s: %d %s, want %d", body, w.Code, w.Body, code)
		}
		if n := pageAuthorityCount(t, h.db, `SELECT count(*) FROM pages WHERE id='old'`); n != 1 && code != 204 && code != 404 {
			t.Fatalf("%s deleted the page", body)
		}
	}
	state := pageStateNow(t, h.db, "old")
	for _, body := range []string{``, `{}`, `{"confirm":true}`, `{"dry_run":true,"confirm":true}`, `{"pages_version":4}`, `{"confirm":true,"pages_version":4}`, `{"confirm":true,"pages_version":4,"content_state":""}`, `{"confirm":true,"content_state":"x"}`, archiveConfirm(-1, state), `{"confirm":true,"content_state":"x","pages_version":null}`, `{"confirm":true,"pages_version":4,"content_state":"x","force":true}`} {
		call(body, 400)
	}
	call(archiveConfirm(3, state), 409)
	call(archiveConfirm(4, "x"), 409)
	call(`{"dry_run":true,"pages_version":3}`, 409)
	// Restored between the preview and the confirmation, even at the same version.
	mustExec(t, h.db, `UPDATE pages SET archived_at=NULL WHERE id='old'`)
	call(`{"dry_run":true}`, 409)
	call(archiveConfirm(4, state), 409)
	mustExec(t, h.db, `UPDATE pages SET archived_at='2026-12-02T00:00:00Z' WHERE id='old'`)
	call(archiveConfirm(4, state), 204)
	call(archiveConfirm(4, state), 404)
}

// A workbook stays its owner's to delete, with their own credential.
func TestArchivedWorkbookDeleteIsTheOwners(t *testing.T) {
	f, ann, bob := gridcraftCustodyFixture(t, false)
	target := "/api/v1/pages/custody-book/archive/delete?workspace_id=ws-old"
	version := gridcraftCount(t, f, `SELECT pages_version FROM pages WHERE id='custody-book-id'`)
	confirm := archiveConfirm(version, pageStateNow(t, f.db, "custody-book-id"))
	wantCode(t, f.do(ann, "POST", target, confirm), 409, "a workbook that is not archived")
	mustExec(t, f.db, `UPDATE pages SET archived_at='2026-12-01T00:00:00Z' WHERE id='custody-book-id'`)
	for name, token := range map[string]string{"ADMIN": f.wsAdmin, "OWNER": f.boss, "member": bob} {
		for _, body := range []string{`{"dry_run":true}`, confirm} {
			if code := f.do(token, "POST", target, body).Code; code != 403 && code != 404 {
				t.Fatalf("%s %s = %d, want refusal", name, body, code)
			}
		}
	}
	wantCode(t, f.do(ann, "POST", target, `{"dry_run":true}`), 200, "owner's dry run")
	if n := gridcraftCount(t, f, `SELECT count(*) FROM gridcraft_heads WHERE page_id='custody-book-id'`); n != 1 {
		t.Fatal("the dry run deleted the workbook")
	}
	wantCode(t, f.do(ann, "POST", target, confirm), 204, "owner's confirmation")
	if n := gridcraftCount(t, f, `SELECT count(*) FROM pages WHERE id='custody-book-id'`); n != 0 {
		t.Fatal("the workbook is still there")
	}
}

// Saving does not raise pages_version, so the preview carries the content too.
func TestArchivedAppDeleteRefusesContentSavedAfterThePreview(t *testing.T) {
	m := newClientMatrix(t)
	c := m.invite("jana@example.com", "")
	mustExec(t, m.f.db, `UPDATE pages SET archived_at='2026-12-01T00:00:00Z' WHERE id=?`, m.page)
	const path = "/api/v1/pages/matrix/archive/delete"
	preview := func() string {
		t.Helper()
		var got pageDeletePreviewWire
		if err := json.Unmarshal(m.must("author", "POST", path, `{"dry_run":true}`, 200).Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		return archiveConfirm(int(got.PagesVersion), got.ContentState)
	}
	for _, change := range []struct {
		name string
		do   func()
	}{
		{"new version", func() {
			m.must("author", "POST", "/api/v1/pages/matrix/artifact/versions", clientApp(m.latest(), "Later"), 200)
		}},
		{"new row", func() {
			m.must("author", "POST", "/api/v1/pages/matrix/artifact/data/sales", fmt.Sprintf(`{"base_version":%d,"documents":[{"id":"later","ifVersion":0,"value":{"amount":1}}]}`, m.latest()), 200)
		}},
		{"new attached file", func() {
			m.must("author", "POST", artifactFilesURL, filesAddBody(int(m.latest()), "fcrew", "later.pdf", "shared/plan.pdf"), 200)
		}},
		{"client answer", func() {
			mustExec(t, m.f.db, `INSERT INTO artifact_client_answers(id,workspace_id,page_id,recipient_id,form_id,revision) VALUES('late-answer',?,?,?,'wishes',1)`, rbacWS, m.page, c.id)
		}},
		{"client answer edited", func() {
			mustExec(t, m.f.db, `UPDATE artifact_client_answers SET revision=2 WHERE id='late-answer'`)
		}},
		{"client message", func() {
			mustExec(t, m.f.db, `INSERT INTO artifact_client_messages(id,workspace_id,page_id,recipient_id,author_kind,body,created_at) VALUES('late-message',?,?,?,'client','Hello','2026-12-02T00:00:00Z')`, rbacWS, m.page, c.id)
		}},
	} {
		confirm := preview()
		if again := preview(); again != confirm {
			t.Fatalf("%s: two previews differ: %s, %s", change.name, confirm, again)
		}
		version := m.count(`SELECT pages_version FROM pages WHERE id=?`, m.page)
		change.do()
		if m.count(`SELECT pages_version FROM pages WHERE id=?`, m.page) != version {
			t.Fatalf("%s raised pages_version, so it proves nothing", change.name)
		}
		if w := m.must("author", "POST", path, confirm, 409); !strings.Contains(w.Body.String(), "changed since the preview") {
			t.Fatalf("%s: %s", change.name, w.Body)
		}
		if m.count(`SELECT count(*) FROM pages WHERE id=?`, m.page) != 1 {
			t.Fatalf("%s: the page is gone", change.name)
		}
	}
	m.must("author", "POST", path, preview(), 204)
}

// A Word document is saved without being shared; that save counts.
func TestArchivedCraftDeleteRefusesAVersionSavedAfterThePreview(t *testing.T) {
	f, _, d, ctx, token, _, body := craftNativeDocumentsFixture(t)
	mustExec(t, f.db, `UPDATE pages SET archived_at='2026-12-01T00:00:00Z' WHERE id='native-page'`)
	call := func(body string, code int) pageDeletePreviewWire {
		t.Helper()
		w := archiveDeleteCall(t, d.human.pages, f.wsID, f.userID, "OWNER", "native-page", body)
		if w.Code != code {
			t.Fatalf("%s: %d %s, want %d", body, w.Code, w.Body, code)
		}
		var got pageDeletePreviewWire
		_ = json.Unmarshal(w.Body.Bytes(), &got)
		return got
	}
	before := call(`{"dry_run":true}`, 200)
	if w := craftNativeDocumentCall(t, d, ctx, token, "save", body); w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	call(archiveConfirm(int(before.PagesVersion), before.ContentState), 409)
	if n := pageAuthorityCount(t, f.db, `SELECT count(*) FROM artifact_versions WHERE page_id='native-page'`); n != 2 {
		t.Fatalf("%d versions left, want 2", n)
	}
	after := call(`{"dry_run":true}`, 200)
	if after.PagesVersion != before.PagesVersion {
		t.Fatal("the save raised pages_version, so it proves nothing")
	}
	call(archiveConfirm(int(after.PagesVersion), after.ContentState), 204)
}

// Only an origin an agent's run wrote is a creation: a chat connected later
// has no message, and the label outlives the agent and the chat.
func TestPagesCatalogCreatedByAgent(t *testing.T) {
	h, _, _, ws, owner := newPagesFixture(t)
	for _, slug := range []string{"by-agent", "connected-later", "unrecorded"} {
		mustExec(t, h.db, `INSERT INTO pages(id,workspace_id,slug,name,owner_user_id,spec_json) VALUES(?,?,?,?,?,'{}')`, slug, ws, slug, slug, owner)
	}
	mustExec(t, h.db, `INSERT INTO artifact_project_origins(page_id,workspace_id,human_user_id,chat_id,agent_id,message_id,created_at) VALUES('by-agent',?1,?2,NULL,NULL,'m1','2026-12-01T00:00:00Z'),('connected-later',?1,?2,NULL,NULL,'','2026-12-01T00:00:00Z')`, ws, owner)
	list := func(query string, code int) map[string]bool {
		t.Helper()
		w := httptest.NewRecorder()
		h.List(w, pagesRequest(t, "GET", "/api/v1/pages?"+query, ws, owner, "OWNER", ""))
		if w.Code != code {
			t.Fatalf("%s: %d %s", query, w.Code, w.Body)
		}
		got := map[string]bool{}
		if code != 200 {
			return got
		}
		var rows []struct {
			Slug    string `json:"slug"`
			ByAgent bool   `json:"created_by_agent"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &rows); err != nil {
			t.Fatal(err)
		}
		for _, row := range rows {
			got[row.Slug] = row.ByAgent
		}
		return got
	}
	if got := list("", 200); len(got) != 3 || !got["by-agent"] || got["connected-later"] || got["unrecorded"] {
		t.Fatalf("rows %v", got)
	}
	if got := list("created_by_agent=only&limit=5", 200); len(got) != 1 || !got["by-agent"] {
		t.Fatalf("filtered %v", got)
	}
	list("created_by_agent=exclude", 400)
	r := pagesRequest(t, "GET", "/api/v1/pages/by-agent", ws, owner, "OWNER", "")
	r.SetPathValue("slug", "by-agent")
	w := httptest.NewRecorder()
	h.Get(w, r)
	var page struct {
		ByAgent bool `json:"created_by_agent"`
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &page) != nil || !page.ByAgent {
		t.Fatalf("detail %d %s", w.Code, w.Body)
	}
}
