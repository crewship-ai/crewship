package api

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/crewship-ai/crewship/internal/appengine"
)

// The owner of a private document takes back an agent's mandate on it. The
// workspace ADMIN, who may read the document, and other workspaces do not.
func TestMooringMandateRevokeRoute(t *testing.T) {
	f := gridcraftInstanceFixture(t)
	f.r.RegisterGridCraft(appengine.Options{Enabled: true}, gridcraftFixtureEngine{})
	carol := mintTokenFor(t, f.db, "carol", "mooringrevokecarol000000000")
	created := f.do(f.boss, http.MethodPost, "/api/v1/mooring/documents?workspace_id=ws-old", `{"app_id":"hello","slug":"notes","name":"Notes"}`)
	wantCode(t, created, http.StatusCreated, "create document")
	var page struct {
		ID string `json:"page_id"`
	}
	if err := json.Unmarshal(created.Body.Bytes(), &page); err != nil || page.ID == "" {
		t.Fatalf("document: %v %s", err, created.Body)
	}
	// The run and the message behind a mandate are not part of taking it back.
	mustExec(t, f.db, `PRAGMA foreign_keys=OFF`)
	for _, id := range []string{"taken-back", "kept"} {
		mustExec(t, f.db, `INSERT INTO mooring_intents(page_id,mandate_id,run_id,human_user_id,page_version,policy_version,generation,base_rev,command,fingerprint) VALUES(?,?,?,'boss',0,0,1,1,'set','fp')`, page.ID, id, "run-"+id)
	}
	mustExec(t, f.db, `PRAGMA foreign_keys=ON`)
	active := func(id string) (n int) {
		t.Helper()
		if err := f.db.QueryRow(`SELECT COUNT(*) FROM mooring_intents WHERE page_id=? AND mandate_id=? AND revoked_at IS NULL`, page.ID, id).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	// Who took back which mandate, as the workspace journal has it.
	audits := func() (list string) {
		t.Helper()
		if err := f.db.QueryRow(`SELECT COALESCE(group_concat(actor_id||' '||json_extract(payload,'$.mandate_id')),'') FROM journal_entries WHERE workspace_id='ws-old' AND entry_type=? AND json_extract(payload,'$.page_id')=?`, mooringMandateRevoked, page.ID).Scan(&list); err != nil {
			t.Fatal(err)
		}
		return list
	}
	const path = "/api/v1/pages/notes/mooring/mandates/taken-back?workspace_id="

	wantCode(t, f.do(f.wsAdmin, http.MethodDelete, path+"ws-old", ""), http.StatusNotFound, "revoke as the workspace ADMIN")
	wantCode(t, f.do(carol, http.MethodDelete, path+"ws-old", ""), http.StatusForbidden, "revoke as an outsider of the workspace")
	wantCode(t, f.do(carol, http.MethodDelete, path+"ws-new", ""), http.StatusNotFound, "revoke through another workspace")
	if active("taken-back") != 1 || audits() != "" {
		t.Fatal("a refused request changed the mandate or its audit trail")
	}
	wantCode(t, f.do(f.boss, http.MethodDelete, path+"ws-old", ""), http.StatusOK, "revoke")
	if active("taken-back") != 0 || active("kept") != 1 || audits() != "boss taken-back" {
		t.Fatalf("after revoke: taken back %d, kept %d, audits %q", active("taken-back"), active("kept"), audits())
	}
}
