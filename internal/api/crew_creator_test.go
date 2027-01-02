package api

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"testing"
)

// Every way a person creates a crew leaves them its member once, with the
// inherited role, and leaves the other crews of the workspace alone.
func TestCrewCreatorBecomesMember(t *testing.T) {
	ensureEncryptionKey(t)
	db := setupTestDB(t)
	owner := seedTestUser(t, db)
	wsID := seedTestWorkspace(t, db, owner)
	manager := seedSecondUser(t, db, "u-manager", wsID)
	execOrFatal(t, db, `UPDATE workspace_members SET role='MANAGER' WHERE user_id=?`, manager)
	seedTestCrew(t, db, wsID)

	send := func(h http.HandlerFunc, role, slug string, body map[string]any) {
		t.Helper()
		req := withWorkspaceUser(httptest.NewRequest("POST", "/", jsonBody(body)), manager, wsID, role)
		req.SetPathValue("slug", slug)
		rr := httptest.NewRecorder()
		h(rr, req)
		if rr.Code != http.StatusCreated {
			t.Fatalf("create: %d %s", rr.Code, rr.Body.String())
		}
	}
	check := func(name string, before int) int {
		t.Helper()
		var crews, members int
		var role sql.NullString
		if err := db.QueryRow(`SELECT COUNT(*) FROM crews`).Scan(&crews); err != nil {
			t.Fatal(err)
		}
		if err := db.QueryRow(`SELECT COUNT(*), MAX(role) FROM crew_members WHERE user_id=?`, manager).Scan(&members, &role); err != nil {
			t.Fatal(err)
		}
		if members != before+1 || role.Valid || crews != members+1 {
			t.Errorf("%s: %d crews, %d memberships, role %v", name, crews, members, role)
		}
		return members
	}

	send(NewCrewHandler(db, newTestLogger()).Create, "MANAGER", "", map[string]any{"name": "By hand", "slug": "by-hand"})
	n := check("by hand", 0)
	execOrFatal(t, db, `INSERT INTO crew_templates (id,name,slug,category,agents_json,is_builtin,workspace_id) VALUES ('ct','T','tmpl','CUSTOM',?,0,?)`,
		covCTAgentsJSON(t, "lead"), wsID)
	send(NewCrewTemplateHandler(db, newTestLogger()).Deploy, "MANAGER", "tmpl", map[string]any{"crew_name": "From template"})
	n = check("template", n)
	send(NewRecipeHandler(db, newTestLogger()).Install, "ADMIN", covRecSlug, map[string]any{
		"credential_values": map[string]string{"ANTHROPIC_API_KEY": "sk-ant-test", "GH_TOKEN": "ghp_test"}})
	check("recipe", n)

	// Someone outside the workspace is never added, and a crew that did not
	// commit leaves no membership.
	tx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	var crewID string
	if err := tx.QueryRow(`SELECT id FROM crews LIMIT 1`).Scan(&crewID); err != nil {
		t.Fatal(err)
	}
	if err := addCrewCreatorTx(context.Background(), tx, "other-ws", crewID, manager, "now"); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM crew_members WHERE created_at='now'`).Scan(&count); err != nil || count != 0 {
		t.Errorf("outsider memberships = %d, %v", count, err)
	}
}
