package api

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// A key that was deleted in the app stays deleted after a restore, and what it
// was given to is free for another one.
func TestRestoreAfterAKeyWasDeleted(t *testing.T) {
	db := setupTestDB(t)
	ws, crew, agent, key := seedKeeperFixture(t, db)
	execOrFatal(t, db, `INSERT INTO credential_crews(credential_id,crew_id) VALUES(?,?)`, key, crew)
	execOrFatal(t, db, `INSERT INTO credential_bindings(id,workspace_id,credential_id,scope,crew_id,slot) VALUES('crew-binding',?,?,'CREW',?,'PROD_SSH')`, ws, key, crew)
	var owner string
	if err := db.QueryRow(`SELECT user_id FROM workspace_members WHERE workspace_id=? AND role='OWNER'`, ws).Scan(&owner); err != nil {
		t.Fatal(err)
	}
	restoreAfter(t, db, ws, false, func() {
		req := httptest.NewRequest(http.MethodDelete, "/api/v1/credentials/"+key, nil)
		req.SetPathValue("credentialId", key)
		rec := httptest.NewRecorder()
		NewCredentialHandler(db, newTestLogger()).Delete(rec, withWorkspaceUser(req, owner, ws, "OWNER"))
		if rec.Code/100 != 2 {
			t.Fatalf("delete the key: %d %s", rec.Code, rec.Body)
		}
	})
	var bindings, grants int
	if err := db.QueryRow(`SELECT (SELECT count(*) FROM credential_bindings),(SELECT count(*) FROM agent_credentials)`).Scan(&bindings, &grants); err != nil || bindings != 0 || grants != 0 {
		t.Errorf("%d bindings and %d grants returned (%v)", bindings, grants, err)
	}
	execOrFatal(t, db, `INSERT INTO credentials(id,workspace_id,name,type,encrypted_value,created_by) VALUES('new-key',?,'prod-ssh-2','SECRET','v1:aW52YWxpZA==',?)`, ws, owner)
	execOrFatal(t, db, `INSERT INTO credential_bindings(id,workspace_id,credential_id,scope,crew_id,slot) VALUES('new-binding',?,'new-key','CREW',?,'PROD_SSH')`, ws, crew)
	execOrFatal(t, db, `INSERT INTO agent_credentials(id,agent_id,credential_id,env_var_name) VALUES('new-grant',?,'new-key','PROD_SSH')`, agent)
}
