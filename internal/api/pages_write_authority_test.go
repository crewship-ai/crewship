package api

import (
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/pages"
)

// bodyAfter runs change when the handler starts reading the body: after the
// first permission check, before the write.
type bodyAfter struct {
	change func()
	body   io.Reader
}

func (b *bodyAfter) Read(p []byte) (int, error) {
	if b.change != nil {
		b.change()
		b.change = nil
	}
	return b.body.Read(p)
}

func pageAuthorityUser(t *testing.T, db *sql.DB, ws, id, role string) {
	t.Helper()
	mustExec(t, db, `INSERT INTO users(id,email,full_name) VALUES(?,?,?)`, id, id+"@example.test", id)
	mustExec(t, db, `INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES(?,?,?,?)`, "member-"+id, ws, id, role)
}

func pageAuthorityDelete(t *testing.T, h *PageHandler, ws, user, role, slug string) *httptest.ResponseRecorder {
	t.Helper()
	r := pagesRequest(t, "DELETE", "/api/v1/pages/"+slug, ws, user, role, "")
	r.SetPathValue("slug", slug)
	w := httptest.NewRecorder()
	h.Delete(w, r)
	return w
}

func pageAuthorityCount(t *testing.T, db *sql.DB, query string, args ...any) (n int) {
	t.Helper()
	if err := db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// Someone else's page deleted through the administrator role is recorded in
// the deleting transaction; an owner's own deletion is not an administrator's.
func TestPageDeleteByAdministratorIsAudited(t *testing.T) {
	const audits = `SELECT count(*) FROM audit_logs WHERE action='artifact.workspace_admin_deleted' AND user_id=? AND entity_id=?`
	const journaled = `SELECT count(*) FROM journal_entries WHERE json_extract(payload,'$.entity_id')=?`
	for _, tc := range []struct {
		name, role       string
		private, own     bool
		code             int
		audited, journal int
	}{
		{"admin, shared", "ADMIN", false, false, 204, 1, 1},
		{"owner of the workspace, shared", "OWNER", false, false, 204, 1, 1},
		{"owner of the workspace, private", "OWNER", true, false, 204, 1, 0},
		{"admin, private", "ADMIN", true, false, 404, 0, 0},
		{"member who cannot see it", "MEMBER", false, false, 404, 0, 0},
		{"own page", "ADMIN", false, true, 204, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, _, _, ws, _ := newPagesFixture(t)
			pageAuthorityUser(t, h.db, ws, "author", "MEMBER")
			pageAuthorityUser(t, h.db, ws, "deleter", tc.role)
			owner := "author"
			if tc.own {
				owner = "deleter"
			}
			mustExec(t, h.db, `INSERT INTO pages(id,workspace_id,slug,name,owner_user_id,spec_json,private_audience) VALUES('del-page',?,'del-page','Secret title',?,'{}',?)`, ws, owner, tc.private)
			if w := pageAuthorityDelete(t, h, ws, "deleter", tc.role, "del-page"); w.Code != tc.code {
				t.Fatalf("delete %d %s, want %d", w.Code, w.Body, tc.code)
			}
			left := 1
			if tc.code == 204 {
				left = 0
			}
			if n := pageAuthorityCount(t, h.db, `SELECT count(*) FROM pages WHERE id='del-page'`); n != left {
				t.Fatalf("%d pages left, want %d", n, left)
			}
			if n := pageAuthorityCount(t, h.db, audits, "deleter", "del-page"); n != tc.audited {
				t.Fatalf("%d audit rows, want %d", n, tc.audited)
			}
			if n := pageAuthorityCount(t, h.db, journaled, "del-page"); n != tc.journal {
				t.Fatalf("%d journal rows, want %d", n, tc.journal)
			}
			if n := pageAuthorityCount(t, h.db, `SELECT count(*) FROM audit_logs WHERE metadata LIKE '%Secret title%'`); n != 0 {
				t.Fatal("the record carries the page title")
			}
			// The record of a private page stays with the workspace OWNER and
			// the page's owner after the page is gone.
			if tc.private && tc.code == 204 {
				pageAuthorityUser(t, h.db, ws, "other-admin", "ADMIN")
				list := func(user, role string) string {
					w := httptest.NewRecorder()
					NewAuditHandler(h.db, newTestLogger()).List(w, withWorkspaceUser(httptest.NewRequest("GET", "/api/v1/audit?workspace_id="+ws, nil), user, ws, role))
					return w.Body.String()
				}
				if strings.Contains(list("other-admin", "ADMIN"), "del-page") {
					t.Fatal("another administrator sees the private page's deletion")
				}
				if !strings.Contains(list("deleter", "OWNER"), "del-page") {
					t.Fatal("the workspace owner does not see the deletion")
				}
			}
		})
	}
}

func TestPageDeleteWithoutItsAuditDeletesNothing(t *testing.T) {
	for _, private := range []bool{false, true} {
		h, _, _, ws, admin := newPagesFixture(t)
		pageAuthorityUser(t, h.db, ws, "author", "MEMBER")
		mustExec(t, h.db, `INSERT INTO pages(id,workspace_id,slug,name,owner_user_id,spec_json,private_audience) VALUES('del-page',?,'del-page','Page','author','{}',?)`, ws, private)
		mustExec(t, h.db, `CREATE TRIGGER deny_delete_audit BEFORE INSERT ON audit_logs WHEN NEW.action='artifact.workspace_admin_deleted' BEGIN SELECT RAISE(ABORT,'audit unavailable'); END`)
		if w := pageAuthorityDelete(t, h, ws, admin, "OWNER", "del-page"); w.Code != 500 {
			t.Fatalf("delete without an audit: %d %s", w.Code, w.Body)
		}
		if n := pageAuthorityCount(t, h.db, `SELECT count(*) FROM pages WHERE id='del-page'`); n != 1 {
			t.Fatal("the page was deleted without its audit")
		}
	}
}

// The request was admitted with a role the person has since lost.
func TestPageDeleteUsesTheRoleOfTheDeletingTransaction(t *testing.T) {
	h, _, _, ws, _ := newPagesFixture(t)
	pageAuthorityUser(t, h.db, ws, "author", "MEMBER")
	pageAuthorityUser(t, h.db, ws, "demoted", "MEMBER")
	mustExec(t, h.db, `INSERT INTO pages(id,workspace_id,slug,name,owner_user_id,spec_json) VALUES('del-page',?,'del-page','Page','author','{}')`, ws)
	if w := pageAuthorityDelete(t, h, ws, "demoted", "ADMIN", "del-page"); w.Code != 403 {
		t.Fatalf("delete %d %s", w.Code, w.Body)
	}
	if n := pageAuthorityCount(t, h.db, `SELECT count(*) FROM pages WHERE id='del-page'`); n != 1 {
		t.Fatal("deleted")
	}
}

// Access taken away while the request body is still arriving stops the write.
func TestPageWritesDecideAuthorityAgainBeforeWriting(t *testing.T) {
	for name, revoke := range map[string]string{
		"grant removed":    `DELETE FROM page_grants WHERE subject_id='editor'`,
		"member removed":   `DELETE FROM workspace_members WHERE user_id='editor'`,
		"person suspended": `UPDATE users SET suspended_at='2026-12-22T00:00:00Z' WHERE id='editor'`,
	} {
		for _, op := range []string{"update", "avatar", "rollback", "project", "unchanged"} {
			t.Run(name+"/"+op, func(t *testing.T) {
				h, _, _, ws, owner := newPagesFixture(t)
				h.SetProjectStore(&pages.ProjectStore{Directory: t.TempDir()})
				pagesCreate(t, h, ws, owner, "auth-page")
				pageAuthorityUser(t, h.db, ws, "editor", "MEMBER")
				mustExec(t, h.db, `INSERT INTO crew_members(id,crew_id,user_id) VALUES('editor-crew','crew-lookout','editor')`)
				mustExec(t, h.db, `INSERT INTO page_grants(page_id,subject_type,subject_id,level,granted_by_user_id) SELECT id,'user','editor','write',? FROM pages WHERE slug='auth-page'`, owner)
				state := func() string {
					var s string
					if err := h.db.QueryRow(`SELECT name||'|'||COALESCE(icon,'')||'|'||spec_json||'|'||(SELECT count(*) FROM page_versions v WHERE v.page_id=pages.id)||'|'||(SELECT count(*) FROM page_project_drafts d WHERE d.page_id=pages.id) FROM pages WHERE slug='auth-page'`).Scan(&s); err != nil {
						t.Fatal(err)
					}
					return s
				}
				before := state()
				source, err := json.Marshal(projectTestSource())
				if err != nil {
					t.Fatal(err)
				}
				method, body, handler := "PATCH", `{"name":"Renamed"}`, h.Update
				switch op {
				case "avatar":
					body = `{"icon":"rocket"}`
				case "rollback":
					method, body, handler = "POST", `{"to":1}`, h.Rollback
				case "project":
					method, body, handler = "PUT", `{"expected_revision":0,"project":`+string(source)+`}`, h.PutProject
				}
				change := func() { mustExec(t, h.db, revoke) }
				if op == "unchanged" {
					change = nil
				}
				r := pagesRequest(t, method, "/api/v1/pages/auth-page", ws, "editor", "MEMBER", "")
				r.Body = io.NopCloser(&bodyAfter{change: change, body: strings.NewReader(body)})
				r.SetPathValue("slug", "auth-page")
				w := httptest.NewRecorder()
				handler(w, r)
				if op == "unchanged" {
					if w.Code != http.StatusOK || state() == before {
						t.Fatalf("an editor who keeps the grant: %d %s", w.Code, w.Body)
					}
					return
				}
				if w.Code != http.StatusForbidden {
					t.Fatalf("%d %s, want 403", w.Code, w.Body)
				}
				if state() != before {
					t.Fatal("the page changed")
				}
			})
		}
	}
}
