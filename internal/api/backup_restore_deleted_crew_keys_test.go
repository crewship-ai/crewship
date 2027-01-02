package api

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// Deleting a crew keeps what the crew was given, so a backup made before stays
// usable. The grants of its agents are taken away and do not come back.
func TestRestoreAfterACrewWithKeysWasDeleted(t *testing.T) {
	for name, forget := range map[string]bool{"with the record of the deletion": false, "after the record was cleaned up": true} {
		t.Run(name, func(t *testing.T) {
			db := setupTestDB(t)
			ws, crew, agent, key := seedKeeperFixture(t, db)
			execOrFatal(t, db, `INSERT INTO credential_crews(credential_id,crew_id) VALUES(?,?)`, key, crew)
			execOrFatal(t, db, `INSERT INTO credential_bindings(id,workspace_id,credential_id,scope,crew_id,slot) VALUES('crew-binding',?,?,'CREW',?,'PROD_SSH')`, ws, key, crew)
			var owner string
			if err := db.QueryRow(`SELECT user_id FROM workspace_members WHERE workspace_id=? AND role='OWNER'`, ws).Scan(&owner); err != nil {
				t.Fatal(err)
			}
			given := func(when string) {
				t.Helper()
				var links, bindings, grants int
				if err := db.QueryRow(`SELECT (SELECT count(*) FROM credential_crews WHERE crew_id=?1),(SELECT count(*) FROM credential_bindings WHERE crew_id=?1),(SELECT count(*) FROM agent_credentials WHERE agent_id=?2)`, crew, agent).Scan(&links, &bindings, &grants); err != nil {
					t.Fatal(err)
				}
				if links != 1 || bindings != 1 || grants != 0 {
					t.Errorf("%s: the crew has %d links and %d bindings, its agent %d grants", when, links, bindings, grants)
				}
			}
			restoreAfter(t, db, ws, false, func() {
				rec := httptest.NewRecorder()
				NewCrewHandler(db, newTestLogger()).Delete(rec, crewDeleteReq(owner, ws, crew))
				if rec.Code != http.StatusOK {
					t.Fatalf("delete the crew: %d %s", rec.Code, rec.Body)
				}
				if forget {
					execOrFatal(t, db, `DELETE FROM credential_audit`)
				}
				given("deleted")
			})
			given("restored")
		})
	}
}
