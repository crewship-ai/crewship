package api

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// Crew membership opens files, terminal and passwords, so below ADMIN someone
// else has to grant it.
func TestAddCrewMemberSelf(t *testing.T) {
	db := setupTestDB(t)
	owner := seedTestUser(t, db)
	ws := seedTestWorkspace(t, db, owner)
	for _, u := range []struct{ id, role string }{{"sm-admin", "ADMIN"}, {"sm-manager", "MANAGER"}, {"sm-other", "MEMBER"}} {
		execOrFatal(t, db, `INSERT INTO users(id,email) VALUES(?,?)`, u.id, u.id+"@example.com")
		execOrFatal(t, db, `INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES(?,?,?,?)`, "m-"+u.id, ws, u.id, u.role)
	}
	seedCrewRow(t, db, "sm-crew", ws, "Crew", "sm-crew")
	h := NewCrewHandler(db, newTestLogger())
	add := func(caller, role, target string) int {
		req := withWorkspaceUser(httptest.NewRequest(http.MethodPost, "/", jsonBody(map[string]any{"user_id": target})), caller, ws, role)
		req.SetPathValue("crewId", "sm-crew")
		rr := httptest.NewRecorder()
		h.AddMember(rr, req)
		return rr.Code
	}
	for _, tc := range []struct {
		name, caller, role, target string
		want                       int
	}{
		{"manager adds themselves", "sm-manager", "MANAGER", "sm-manager", http.StatusForbidden},
		// The stored role decides, not the one the request arrived with.
		{"stale admin role", "sm-manager", "ADMIN", "sm-manager", http.StatusForbidden},
		{"manager adds someone else", "sm-manager", "MANAGER", "sm-other", http.StatusCreated},
		{"admin adds themselves", "sm-admin", "ADMIN", "sm-admin", http.StatusCreated},
		{"owner adds themselves", owner, "OWNER", owner, http.StatusCreated},
		{"admin adds the manager", "sm-admin", "ADMIN", "sm-manager", http.StatusCreated},
		{"member manager again", "sm-manager", "MANAGER", "sm-manager", http.StatusConflict},
	} {
		if got := add(tc.caller, tc.role, tc.target); got != tc.want {
			t.Errorf("%s = %d, want %d", tc.name, got, tc.want)
		}
	}
}
