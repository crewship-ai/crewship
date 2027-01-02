package api

import (
	"database/sql"
	"net/http"
	"net/http/httptest"
	"testing"
)

func deleteCredentialReq(h *CredentialHandler, e crewDeliveryEnv, credID string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("DELETE", "/api/v1/credentials/"+credID, nil)
	req.SetPathValue("credentialId", credID)
	rr := httptest.NewRecorder()
	h.Delete(rr, withWorkspaceUser(req, e.userID, e.wsID, "OWNER"))
	return rr
}

// A delete that cannot clear one of its links changes nothing at all; the
// retry completes and the slot takes a replacement.
func TestCredentialDelete_LinkCleanupFailureRollsBackEverything(t *testing.T) {
	for name, blocker := range map[string]string{
		"mcp binding": `CREATE TRIGGER block_cleanup BEFORE UPDATE ON agent_mcp_bindings BEGIN SELECT RAISE(ABORT, 'blocked'); END`,
		"assignment":  `CREATE TRIGGER block_cleanup BEFORE DELETE ON agent_credentials BEGIN SELECT RAISE(ABORT, 'blocked'); END`,
		"slot":        `CREATE TRIGGER block_cleanup BEFORE DELETE ON credential_bindings BEGIN SELECT RAISE(ABORT, 'blocked'); END`,
	} {
		t.Run(name, func(t *testing.T) {
			db := setupTestDB(t)
			e := seedCrewDeliveryEnv(t, db)
			h := NewCredentialHandler(db, quietLogger())
			bindings := newBindingHandlerForTest(t, db)
			seedCredentialEnc(t, db, e.wsID, e.userID, "del-old", "github-old", "old-secret")
			seedCredentialEnc(t, db, e.wsID, e.userID, "del-new", "github-new", "new-secret")
			assignCredToAgent(t, db, "del-old", e.agentA, "GH_TOKEN", 0)
			seedBinding(t, db, "del-slot", e.wsID, "del-old", "CREW", e.crewA, "", "GH_TOKEN")
			execOrFatal(t, db, `INSERT INTO workspace_mcp_servers (id, workspace_id, name, display_name, transport) VALUES ('del-mcp', ?, 'gh', 'gh', 'stdio')`, e.wsID)
			execOrFatal(t, db, `INSERT INTO agent_mcp_bindings (id, agent_id, mcp_server_id, mcp_server_scope, credential_id, credential_approved_by)
				VALUES ('del-amb', ?, 'del-mcp', 'workspace', 'del-old', ?)`, e.agentA, e.userID)

			const replacement = `{"credential_id":"del-new","scope":"CREW","crew_id":"cd-crew-a","slot":"GH_TOKEN"}`
			execOrFatal(t, db, blocker)
			if rr := deleteCredentialReq(h, e, "del-old"); rr.Code != http.StatusInternalServerError {
				t.Fatalf("blocked delete = %d, want 500; body=%s", rr.Code, rr.Body.String())
			}
			assertCredentialLinks(t, db, "del-old", true)
			var events int
			if err := db.QueryRow(`SELECT COUNT(*) FROM credential_audit WHERE credential_id = 'del-old' AND event_type = ?`,
				string(AuditEventRevoke)).Scan(&events); err != nil || events != 0 {
				t.Errorf("revoke events after a rolled back delete = %d (err=%v), want 0", events, err)
			}

			execOrFatal(t, db, `DROP TRIGGER block_cleanup`)
			if rr := deleteCredentialReq(h, e, "del-old"); rr.Code != http.StatusOK {
				t.Fatalf("retried delete = %d, want 200; body=%s", rr.Code, rr.Body.String())
			}
			assertCredentialLinks(t, db, "del-old", false)
			if rr := createBindingReq(t, bindings, e, replacement); rr.Code != http.StatusCreated {
				t.Fatalf("bind replacement to the freed slot = %d, want 201; body=%s", rr.Code, rr.Body.String())
			}
		})
	}
}

// assertCredentialLinks checks the credential and its three links are all
// present, or all gone with the stored value erased.
func assertCredentialLinks(t *testing.T, db *sql.DB, credID string, want bool) {
	t.Helper()
	for what, q := range map[string]string{
		"live row with value": `SELECT COUNT(*) FROM credentials WHERE id = ? AND deleted_at IS NULL AND encrypted_value != ''`,
		"stored value":        `SELECT COUNT(*) FROM credentials WHERE id = ? AND encrypted_value != ''`,
		"mcp binding":         `SELECT COUNT(*) FROM agent_mcp_bindings WHERE credential_id = ? AND credential_approved_by IS NOT NULL`,
		"assignment":          `SELECT COUNT(*) FROM agent_credentials WHERE credential_id = ?`,
		"slot":                `SELECT COUNT(*) FROM credential_bindings WHERE credential_id = ?`,
	} {
		var n int
		if err := db.QueryRow(q, credID).Scan(&n); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if (n == 1) != want {
			t.Errorf("%s: rows = %d, want present = %v", what, n, want)
		}
	}
}
