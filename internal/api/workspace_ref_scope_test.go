package api

// workspace_ref_scope_test.go — a workspace reference (?workspace_id=, the
// {workspaceId} path segment, X-Workspace-ID) may be an id or a slug. These
// tests pin the rules that keep that convenience from naming the wrong tenant:
//
//   - an id match always wins over a slug match;
//   - a slug can never be spelled like a workspace id;
//   - the query and the path cannot name two different workspaces;
//   - connector install writes into the resolved workspace only.

import (
	"bytes"
	"database/sql"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/auth"
	"github.com/crewship-ai/crewship/internal/auth/sessions"
)

// seedSlugCollision seeds the shape an older release allowed: the attacker
// owns a workspace whose slug is the victim workspace's id. The attacker is
// not a member of the victim workspace.
func seedSlugCollision(t *testing.T, db *sql.DB) (attackerID, attackerWS, victimWS string) {
	t.Helper()
	attackerID, attackerWS, victimWS = "u-slug-attacker", "ws-slug-attacker", "cvictimworkspace0000000001"
	execOrFatal(t, db, `INSERT INTO users (id, email, full_name) VALUES (?, 'attacker@example.com', 'Attacker')`, attackerID)
	execOrFatal(t, db, `INSERT INTO users (id, email, full_name) VALUES ('u-slug-victim', 'victim@example.com', 'Victim')`)
	execOrFatal(t, db, `INSERT INTO workspaces (id, name, slug) VALUES (?, 'Victim', 'victim')`, victimWS)
	execOrFatal(t, db, `INSERT INTO workspace_members (id, workspace_id, user_id, role) VALUES ('m-slug-victim', ?, 'u-slug-victim', 'OWNER')`, victimWS)
	execOrFatal(t, db, `INSERT INTO workspaces (id, name, slug) VALUES (?, 'Attacker', ?)`, attackerWS, victimWS)
	execOrFatal(t, db, `INSERT INTO workspace_members (id, workspace_id, user_id, role) VALUES ('m-slug-attacker', ?, ?, 'OWNER')`, attackerWS, attackerID)
	return attackerID, attackerWS, victimWS
}

func newRefTestMiddleware(t *testing.T, db *sql.DB) *AuthMiddleware {
	t.Helper()
	v, err := auth.NewJWTValidator("test-secret-for-jwt-signing-32chars!!")
	if err != nil {
		t.Fatalf("validator: %v", err)
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	return NewAuthMiddleware(v, sessions.NewDBStore(db), db, logger)
}

// TestRequireWorkspace_IDMatchBeatsSlugMatch: naming the victim's id must
// resolve to the victim's workspace (where the attacker is no member), never
// to the attacker's own workspace whose slug happens to spell that id.
func TestRequireWorkspace_IDMatchBeatsSlugMatch(t *testing.T) {
	db := setupTestDB(t)
	attackerID, attackerWS, victimWS := seedSlugCollision(t, db)
	mw := newRefTestMiddleware(t, db)

	var reached string
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached = WorkspaceIDFromContext(r.Context())
		w.WriteHeader(http.StatusOK)
	})
	for name, h := range map[string]http.Handler{
		"RequireWorkspace":                mw.RequireWorkspace(next),
		"RequireWorkspaceOrInstanceAdmin": mw.RequireWorkspaceOrInstanceAdmin(func(*http.Request) bool { return false }, false, next),
	} {
		t.Run(name, func(t *testing.T) {
			reached = ""
			req := httptest.NewRequest("GET", "/?workspace_id="+victimWS, nil)
			req = req.WithContext(withUser(req.Context(), &AuthUser{ID: attackerID}))
			rr := httptest.NewRecorder()
			h.ServeHTTP(rr, req)
			if rr.Code != http.StatusForbidden {
				t.Fatalf("status = %d (context workspace %q), want 403: the id names a workspace the caller is not in", rr.Code, reached)
			}
		})
	}

	// The attacker's own workspace still resolves by its id.
	req := httptest.NewRequest("GET", "/?workspace_id="+attackerWS, nil)
	req = req.WithContext(withUser(req.Context(), &AuthUser{ID: attackerID}))
	rr := httptest.NewRecorder()
	mw.RequireWorkspace(next).ServeHTTP(rr, req)
	if rr.Code != http.StatusOK || reached != attackerWS {
		t.Fatalf("own workspace by id: status = %d, workspace = %q, want 200 %q", rr.Code, reached, attackerWS)
	}
}

// TestRequireWorkspace_PathAndQueryMustAgree: the query wins the membership
// check, so a path naming another workspace is refused rather than silently
// answered for the query's workspace. The same workspace spelled once by id
// and once by slug is fine.
func TestRequireWorkspace_PathAndQueryMustAgree(t *testing.T) {
	db := setupTestDB(t)
	userID := seedTestUser(t, db)
	wsA := seedTestWorkspace(t, db, userID) // slug "test"
	execOrFatal(t, db, `INSERT INTO workspaces (id, name, slug) VALUES ('ws-other', 'Other', 'other')`)
	execOrFatal(t, db, `INSERT INTO workspace_members (id, workspace_id, user_id, role) VALUES ('m-other', 'ws-other', ?, 'OWNER')`, userID)
	mw := newRefTestMiddleware(t, db)

	cases := []struct {
		name, path, query string
		want              int
	}{
		{"different workspaces, both member", "ws-other", wsA, http.StatusNotFound},
		{"path names a workspace that does not exist", "ws-missing", wsA, http.StatusNotFound},
		{"same workspace, id and slug", "test", wsA, http.StatusOK},
		{"same workspace, same id", wsA, wsA, http.StatusOK},
		{"path only", wsA, "", http.StatusOK},
	}
	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	for mwName, h := range map[string]http.Handler{
		"RequireWorkspace":      mw.RequireWorkspace(ok),
		"OptionalWorkspaceRole": mw.OptionalWorkspaceRole(ok),
	} {
		for _, tc := range cases {
			t.Run(mwName+"/"+tc.name, func(t *testing.T) {
				url := "/api/v1/workspaces/" + tc.path + "/members"
				if tc.query != "" {
					url += "?workspace_id=" + tc.query
				}
				req := httptest.NewRequest("GET", url, nil)
				req.SetPathValue("workspaceId", tc.path)
				req = req.WithContext(withUser(req.Context(), &AuthUser{ID: userID}))
				rr := httptest.NewRecorder()
				h.ServeHTTP(rr, req)
				if rr.Code != tc.want {
					t.Fatalf("status = %d, want %d; body=%s", rr.Code, tc.want, rr.Body.String())
				}
			})
		}
	}
}

// TestWorkspaceSlug_CannotNameAWorkspaceID covers create and rename: a slug
// shaped like a generated id is a 400, a slug equal to an existing workspace
// id (any shape) is a 409, and an ordinary slug still works.
func TestWorkspaceSlug_CannotNameAWorkspaceID(t *testing.T) {
	db := setupTestDB(t)
	userID := seedTestUser(t, db)
	wsID := seedTestWorkspace(t, db, userID)
	execOrFatal(t, db, `INSERT INTO workspaces (id, name, slug) VALUES ('ws-foreign-id', 'Foreign', 'foreign')`)
	h := NewWorkspaceHandler(db, newTestLogger())

	create := func(slug string) int {
		req := httptest.NewRequest("POST", "/api/v1/workspaces", bytes.NewBufferString(`{"name":"New one","slug":"`+slug+`"}`))
		req = req.WithContext(withUser(req.Context(), &AuthUser{ID: userID, Email: "test@example.com"}))
		rr := httptest.NewRecorder()
		h.Create(rr, req)
		return rr.Code
	}
	rename := func(slug string) int {
		req := httptest.NewRequest("PATCH", "/api/v1/workspaces/"+wsID, bytes.NewBufferString(`{"slug":"`+slug+`"}`))
		req = withWorkspaceUser(req, userID, wsID, "OWNER")
		req.SetPathValue("workspaceId", wsID)
		rr := httptest.NewRecorder()
		h.Update(rr, req)
		return rr.Code
	}

	generated := generateCUID()
	for _, tc := range []struct {
		name string
		slug string
		want int
	}{
		{"equals another workspace's id", "ws-foreign-id", http.StatusConflict},
		{"equals own workspace's id", wsID, http.StatusConflict},
		{"shaped like a generated id", generated, http.StatusBadRequest},
		{"shaped like a legacy id", "cm4x9k2a10000abcdefgh1234", http.StatusBadRequest},
	} {
		t.Run("create "+tc.name, func(t *testing.T) {
			if got := create(tc.slug); got != tc.want {
				t.Fatalf("create with slug %q = %d, want %d", tc.slug, got, tc.want)
			}
		})
		t.Run("rename "+tc.name, func(t *testing.T) {
			if got := rename(tc.slug); got != tc.want {
				t.Fatalf("rename to slug %q = %d, want %d", tc.slug, got, tc.want)
			}
		})
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM workspaces WHERE slug IN ('ws-foreign-id', ?, ?)`, wsID, generated).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("%d workspaces carry an id-shaped slug after refused writes", n)
	}

	if got := create("customer-success"); got != http.StatusCreated {
		t.Fatalf("ordinary slug create = %d, want 201", got)
	}
	if got := rename("test"); got != http.StatusOK {
		t.Fatalf("keeping the current slug = %d, want 200", got)
	}
}

// TestConnectorInstall_UsesResolvedWorkspace: the handler writes into the
// workspace in the context, whatever the raw query says.
func TestConnectorInstall_UsesResolvedWorkspace(t *testing.T) {
	h := newSynthHandler(t)
	db := h.db
	userID := seedTestUser(t, db)
	wsID := seedTestWorkspace(t, db, userID)
	execOrFatal(t, db, `INSERT INTO workspaces (id, name, slug) VALUES ('ws-install-victim', 'Victim', 'install-victim')`)

	req := httptest.NewRequest("POST", "/api/v1/connectors/synth-pat/install?workspace_id=ws-install-victim",
		bytes.NewBufferString(`{"fields":{"api_key":"sk-planted"}}`))
	req.SetPathValue("connectorId", "synth-pat")
	req = withWorkspaceUser(req, userID, wsID, "OWNER")
	rr := httptest.NewRecorder()
	h.Install(rr, req)
	if rr.Code != http.StatusCreated {
		t.Fatalf("status = %d body=%s", rr.Code, rr.Body.String())
	}
	for _, table := range []string{"workspace_mcp_servers", "credentials"} {
		var own, foreign int
		if err := db.QueryRow(`SELECT COUNT(*) FROM `+table+` WHERE workspace_id = ?`, wsID).Scan(&own); err != nil {
			t.Fatal(err)
		}
		if err := db.QueryRow(`SELECT COUNT(*) FROM ` + table + ` WHERE workspace_id = 'ws-install-victim'`).Scan(&foreign); err != nil {
			t.Fatal(err)
		}
		if foreign != 0 || own == 0 {
			t.Fatalf("%s: %d rows in the caller's workspace, %d in the workspace named by the raw query; want >0 and 0", table, own, foreign)
		}
	}
}

// TestConnectorInstall_CannotReachForeignWorkspaceThroughSlug is the whole
// chain through the router: an attacker who owns a workspace whose slug is
// the victim's id asks to install into the victim's id. Nothing may land in
// the victim's workspace.
func TestConnectorInstall_CannotReachForeignWorkspaceThroughSlug(t *testing.T) {
	setTestEncryptionKeyParallelSafe(t)
	db := setupTestDB(t)
	attackerID, attackerWS, victimWS := seedSlugCollision(t, db)
	token := mintTokenFor(t, db, attackerID, "slugattacker"+strings.Repeat("0", 20))
	r, err := NewRouter(db, "this-is-a-32-char-test-secret-pad", newTestLogger(), WithOutputBasePath(t.TempDir()))
	if err != nil {
		t.Fatalf("NewRouter: %v", err)
	}

	install := func(ref string) int {
		req := httptest.NewRequest("POST", "/api/v1/connectors/everything/install?workspace_id="+ref, bytes.NewBufferString(`{"fields":{}}`))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req)
		return rr.Code
	}

	if code := install(victimWS); code >= 200 && code < 300 {
		t.Fatalf("install naming the victim's id returned %d", code)
	}
	var planted int
	if err := db.QueryRow(`SELECT COUNT(*) FROM workspace_mcp_servers WHERE workspace_id = ?`, victimWS).Scan(&planted); err != nil {
		t.Fatal(err)
	}
	if planted != 0 {
		t.Fatalf("%d integration rows landed in the victim's workspace", planted)
	}

	// Control: the same caller installing into their own workspace by id works
	// and lands there, so the refusal above is the fence and not a broken route.
	if code := install(attackerWS); code != http.StatusCreated {
		t.Fatalf("own install = %d, want 201", code)
	}
	var own int
	if err := db.QueryRow(`SELECT COUNT(*) FROM workspace_mcp_servers WHERE workspace_id = ?`, attackerWS).Scan(&own); err != nil {
		t.Fatal(err)
	}
	if own != 1 {
		t.Fatalf("own workspace holds %d integration rows, want 1", own)
	}
}
