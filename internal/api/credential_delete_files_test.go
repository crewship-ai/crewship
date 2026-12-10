package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/provider"
)

// Deleting a credential erases the links that say which agents hold it, so the
// files to remove from running containers must be known before that happens.
func TestCredentialDelete_RemovesFilesFromRunningContainers(t *testing.T) {
	for _, source := range []string{"direct", "crew_binding", "workspace_binding", "crew_link"} {
		t.Run(source, func(t *testing.T) {
			db := setupTestDB(t)
			wsID, credID := seedFileMountCred(t, db, "SECRET")
			execOrFatal(t, db, `UPDATE credentials SET name = 'GH_TOKEN' WHERE id = ?`, credID)
			execOrFatal(t, db, `INSERT INTO credential_fields (credential_id, key, value, is_secret, ordinal) VALUES (?, 'username', 'u', 0, 0)`, credID)
			if source != "direct" {
				execOrFatal(t, db, `DELETE FROM agent_credentials WHERE id = 'ac-rec'`)
			}
			switch source {
			case "crew_binding":
				execOrFatal(t, db, `INSERT INTO credential_bindings (id, workspace_id, credential_id, scope, crew_id, slot) VALUES ('binding-rec', ?, ?, 'CREW', 'crew-rec', 'GH_TOKEN')`, wsID, credID)
			case "workspace_binding":
				execOrFatal(t, db, `INSERT INTO credential_bindings (id, workspace_id, credential_id, scope, slot) VALUES ('binding-rec', ?, ?, 'WORKSPACE', 'GH_TOKEN')`, wsID, credID)
			case "crew_link":
				execOrFatal(t, db, `INSERT INTO credential_crews (credential_id, crew_id) VALUES (?, 'crew-rec')`, credID)
			}
			var userID string
			if err := db.QueryRow(`SELECT created_by FROM credentials WHERE id = ?`, credID).Scan(&userID); err != nil {
				t.Fatal(err)
			}

			var calls []provider.ExecConfig
			h := NewCredentialHandler(db, newTestLogger())
			h.SetContainer(newRecordingCtr(&calls, nil))
			req := httptest.NewRequest("DELETE", "/api/v1/credentials/"+credID, nil)
			req.SetPathValue("credentialId", credID)
			rr := httptest.NewRecorder()
			h.Delete(rr, withWorkspaceUser(req, userID, wsID, "OWNER"))
			if rr.Code != http.StatusOK {
				t.Fatalf("delete = %d, want 200; body=%s", rr.Code, rr.Body.String())
			}
			if len(calls) != 1 {
				t.Fatalf("exec called %d times, want 1", len(calls))
			}
			script := strings.Join(calls[0].Cmd, " ")
			for _, file := range []string{"'/secrets/writer/GH_TOKEN'", "/secrets/writer/GH_TOKEN_USERNAME"} {
				if !strings.Contains(script, file) {
					t.Errorf("script does not remove %s: %s", file, script)
				}
			}
		})
	}
}
