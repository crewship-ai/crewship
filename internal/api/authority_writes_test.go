package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/pipeline"
)

// Each row has a fresh target. Try both refusals before consuming the base
// version or changing the grant. Only the bearer changes for the foreign
// workspace owner. Suspension keeps the original token and membership intact.
func TestWorkspaceWriteBoundaries(t *testing.T) {
	const (
		artifact   = "/api/v1/pages/matrix/artifact"
		grants     = "/api/v1/pages/matrix/grants"
		folders    = "/api/v1/page-folders"
		folderBody = `{"name":"Engine","owner":"crew/engine","slug":"ops"}`
		newVersion = `SELECT count(*) FROM artifact_versions v JOIN artifact_version_heads h USING(workspace_id,page_id)
			WHERE v.version=4 AND h.latest_version=4 AND v.restored_from=`
		approval = `SELECT count(*) FROM routine_version_approvals a JOIN pipelines p ON p.id=a.pipeline_id
			WHERE a.version=1 AND a.approved_by='test-user-id' AND `
	)
	for _, tc := range []struct {
		name, method, path, body string
		status                   int
		effect                   string
	}{
		{"save version", "POST", artifact + "/versions", rbacProjectBody(3, 4), 200, newVersion + "0"},
		{"restore version", "POST", artifact + "/restore", `{"base_version":3,"version":1}`, 200, newVersion + "1"},
		{"comment", "POST", artifact + "/comments", rbacComment(3), 201, `SELECT count(*) FROM artifact_project_comments WHERE version=3 AND text='matrix feedback'`},
		{"grant", "PUT", grants, `{"subject_type":"user","subject_id":"member","level":"read"}`, 200, `SELECT count(*) FROM page_grants WHERE subject_id='member' AND level='read'`},
		{"revoke", "DELETE", grants + "?subject_type=user&subject=editor&level=write", "", 200, `SELECT NOT EXISTS(SELECT 1 FROM page_grants WHERE subject_id='editor' AND level='write')`},
		{"create folder", "POST", folders, folderBody, 201, `SELECT count(*) FROM page_folders WHERE slug='ops' AND name='Engine'`},
		{"rename folder", "PATCH", folders + "/ops", `{"name":"Operations"}`, 200, `SELECT count(*) FROM page_folders WHERE slug='ops' AND name='Operations'`},
		{"folder ACL", "PUT", folders + "/ops/acl", `{"subject_type":"workspace","can_write":true}`, 200, `SELECT count(*) FROM page_folder_acl a JOIN page_folders f ON f.id=a.folder_id WHERE f.slug='ops' AND a.subject_type='workspace' AND a.can_write=1`},
		{"approve", "POST", "/pipelines/r/approve", `{"version":1,"expected_definition_hash":"` + pipeline.DefinitionHash([]byte(riskyVersion)) + `"}`, 200, approval + `a.decision='version' AND p.head_version=2`},
		{"rollback", "POST", "/pipelines/r/rollback", `{"version":1}`, 200, approval + `a.decision='rollback' AND p.head_version=1`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var f *instanceFixture
			var actor, token string
			path := tc.path
			switch {
			case strings.HasPrefix(path, "/pipelines/"):
				rig := newVersionRig(t)
				router, err := NewRouter(rig.h.db, "synthetic-routine-write-test-key-0000", newTestLogger())
				if err != nil {
					t.Fatal(err)
				}
				f = &instanceFixture{t: t, db: rig.h.db, r: router}
				actor = rig.owner
				token = mintTokenFor(t, f.db, actor, "routineowner0000000000000000")
				seedInstanceWorkspace(t, f.db, "ws-new", "2026-06-01 00:00:00")
				seedInstanceUser(t, f.db, "carol", "carol@ex.com", "ws-new", "OWNER")
				path = "/api/v1/workspaces/" + rig.ws + path
			case strings.HasPrefix(path, folders):
				f = gridcraftInstanceFixture(t)
				actor, token = "boss", f.boss
				seedCrewRow(t, f.db, "eng", rbacWS, "Engine", "engine")
				if path != folders {
					wantCode(t, f.do(token, "POST", folders+rbacQ, folderBody), 201, "seed folder")
				}
				path += rbacQ
			default:
				m := newRBACMatrix(t, true)
				f = m.f
				actor, token = "author", m.tokens["author"]
				if strings.Contains(path, "?") {
					path += "&workspace_id=" + rbacWS
				} else {
					path += rbacQ
				}
			}
			t.Cleanup(f.r.Shutdown)
			foreign := mintTokenFor(t, f.db, "carol", "otherowner0000000000000000")
			for _, tok := range []string{token, foreign} {
				wantCode(t, f.do(tok, "GET", "/api/v1/workspaces", ""), 200, "authenticate before write")
			}
			// Let both logins record last_used_at before measuring database changes.
			if !FlushCLITokenTouches(t.Context()) {
				t.Fatal("token touches did not drain")
			}
			if n := pageAuthorityCount(t, f.db, tc.effect); n != 0 {
				t.Fatalf("write already visible before request: %d", n)
			}

			// Hold a separate SQLite connection. Its data_version changes on any
			// commit by the router, including updates that leave row counts intact.
			f.db.SetMaxOpenConns(2)
			observer, err := f.db.Conn(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer observer.Close()
			version := func() int64 {
				t.Helper()
				var v int64
				if err := observer.QueryRowContext(t.Context(), "PRAGMA data_version").Scan(&v); err != nil {
					t.Fatal(err)
				}
				return v
			}
			refuse := func(label, credential string, want int) {
				t.Helper()
				before := version()
				rr := f.do(credential, tc.method, path, tc.body)
				if after := version(); after != before {
					t.Errorf("%s committed a change (HTTP %d, data_version %d -> %d)", label, rr.Code, before, after)
				}
				if rr.Code != want {
					t.Errorf("%s HTTP %d, want %d", label, rr.Code, want)
				} else if want == http.StatusForbidden {
					// A later role or resource denial could mask a missing membership check.
					var refusal struct {
						Code string `json:"code"`
					}
					if err := json.Unmarshal(rr.Body.Bytes(), &refusal); err != nil || refusal.Code != errCodeNotWorkspaceMember {
						t.Errorf("%s did not reject missing membership", label)
					}
				}
			}
			refuse("foreign workspace", foreign, http.StatusForbidden)
			mustExec(t, f.db, `UPDATE users SET suspended_at=CURRENT_TIMESTAMP WHERE id=?`, actor)
			refuse("suspended", token, http.StatusUnauthorized)
			mustExec(t, f.db, `UPDATE users SET suspended_at=NULL WHERE id=?`, actor)
			before := version()
			wantCode(t, f.do(token, tc.method, path, tc.body), tc.status, "allowed "+tc.name)
			if version() == before || pageAuthorityCount(t, f.db, tc.effect) != 1 {
				t.Fatal("allowed write did not persist its expected effect")
			}
		})
	}
}
