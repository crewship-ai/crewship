package api

import (
	"net/http"
	"testing"

	"github.com/crewship-ai/crewship/internal/pipeline"
)

// Scoped requests use the same actor and valid payload as the allowed
// control. Viewer requests exercise the handler even behind the route gate.
func TestAPIAuthorityBoundaries(t *testing.T) {
	t.Run("suspended reader", func(t *testing.T) {
		m := newRBACMatrix(t, true)
		t.Cleanup(m.f.r.Shutdown)
		read := func() (int, string) {
			out := m.do("reader", "GET", "/api/v1/pages/matrix/artifact", "")
			return out.Code, rbacMarkers(out.Body.String())
		}
		if code, markers := read(); code != 200 || markers != "2" {
			t.Fatalf("before suspension: HTTP %d, versions %q", code, markers)
		}
		mustExec(t, m.f.db, `UPDATE users SET suspended_at=CURRENT_TIMESTAMP WHERE id='reader'`)
		if code, markers := read(); code != 401 || markers != "" {
			t.Fatalf("after suspension: HTTP %d, versions %q", code, markers)
		}
	})

	t.Run("private share review", func(t *testing.T) {
		m := newRBACMatrix(t, false)
		t.Cleanup(m.f.r.Shutdown)
		m.tokens["limited"] = mintIngressScopedToken(t, m.f.db, "author", "review", "pages:read")
		const path = "/api/v1/pages/matrix/artifact/share"
		const body = `{"base_version":2,"version":2,"dry_run":true}`
		wantCode(t, m.do("limited", "POST", path, body), 403, "read-only author")
		wantCode(t, m.do("author", "POST", path, body), 200, "author")
	})

	t.Run("page grant", func(t *testing.T) {
		m := newRBACMatrix(t, true)
		t.Cleanup(m.f.r.Shutdown)
		m.tokens["limited"] = mintIngressScopedToken(t, m.f.db, "wsadmin", "grant", "pages:read")
		const path = "/api/v1/pages/matrix/grants"
		const body = `{"subject_type":"user","subject_id":"member","level":"read"}`
		wantCode(t, m.do("limited", "PUT", path, body), 403, "read-only admin")
		var grants int
		if err := m.f.db.QueryRow(`SELECT count(*) FROM page_grants WHERE page_id=? AND subject_id='member'`, m.page).Scan(&grants); err != nil || grants != 0 {
			t.Fatalf("after refusal: grants=%d, err=%v", grants, err)
		}
		wantCode(t, m.do("wsadmin", "PUT", path, body), 200, "admin")
	})

	t.Run("folder ACL", func(t *testing.T) {
		f := gridcraftInstanceFixture(t)
		t.Cleanup(f.r.Shutdown)
		seedCrewRow(t, f.db, "eng", rbacWS, "Engine", "engine")
		wantCode(t, f.do(f.boss, "POST", "/api/v1/page-folders"+rbacQ, `{"name":"Engine","owner":"crew/engine","slug":"ops"}`), 201, "create folder")
		limited := mintIngressScopedToken(t, f.db, "boss", "folder", "pages:read")
		const path = "/api/v1/page-folders/ops/acl" + rbacQ
		const body = `{"subject_type":"workspace","can_write":true}`
		wantCode(t, f.do(limited, "PUT", path, body), 403, "read-only owner")
		var entries int
		if err := f.db.QueryRow(`SELECT count(*) FROM page_folder_acl a JOIN page_folders f ON f.id=a.folder_id WHERE f.workspace_id=? AND f.slug='ops' AND a.subject_type='workspace'`, rbacWS).Scan(&entries); err != nil || entries != 0 {
			t.Fatalf("after refusal: workspace entries=%d, err=%v", entries, err)
		}
		wantCode(t, f.do(f.boss, "PUT", path, body), 200, "owner")
	})

	for _, action := range []string{"approve", "rollback"} {
		t.Run("viewer "+action, func(t *testing.T) {
			r := newVersionRig(t)
			var code int
			if action == "approve" {
				code = r.approveV1(t, "VIEWER").Code
			} else {
				code = r.call(t, r.h.Rollback, "VIEWER", `{"version":1}`).Code
			}
			if got := r.approvedBy(t); code != http.StatusForbidden || got != "" {
				t.Fatalf("viewer %s: HTTP %d, approval %q", action, code, got)
			}
		})
		t.Run("scoped "+action, func(t *testing.T) {
			r := newVersionRig(t)
			router, err := NewRouter(r.h.db, "synthetic-routine-scope-test-key-0000", newTestLogger())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(router.Shutdown)
			f := instanceFixture{t: t, db: r.h.db, r: router}
			limited := mintIngressScopedToken(t, f.db, r.owner, "limited", "pages:write")
			owner := mintIngressScopedToken(t, f.db, r.owner, "owner", "workspace:admin")
			path := "/api/v1/workspaces/" + r.ws + "/pipelines/r/" + action
			body := `{"version":1}`
			if action == "approve" {
				body = `{"version":1,"expected_definition_hash":"` + pipeline.DefinitionHash([]byte(riskyVersion)) + `"}`
			}
			wantCode(t, f.do(limited, "POST", path, body), 403, "page writer")
			if got := r.approvedBy(t); got != "" {
				t.Fatalf("unexpected approval %q", got)
			}
			wantCode(t, f.do(owner, "POST", path, body), 200, "workspace administrator")
		})
	}
}
