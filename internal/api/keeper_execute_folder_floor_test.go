package api

import (
	"log/slog"
	"net/http"
	"testing"

	"github.com/crewship-ai/crewship/internal/keeper"
)

// A credential filed under a folder is judged at the folder's floor on both
// Keeper paths, also when its own row sits below that floor. A credential
// outside any folder keeps its own tier.
func TestKeeperExecute_UsesTheFolderFloorLikeRequest(t *testing.T) {
	for _, tc := range []struct {
		name   string
		filed  bool
		expect keeper.SecurityLevel
	}{
		{"filed under an L4 folder", true, keeper.SecurityLevelL4},
		{"not filed", false, keeper.SecurityLevelL2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := setupTestDB(t)
			wsID, crewID, agentID, credID := seedKeeperFixture(t, db)
			if tc.filed {
				execOrFatal(t, db, `INSERT INTO credential_folders (id, workspace_id, name, min_security_level, created_at, updated_at)
					VALUES ('floor-4', ?, 'Production', 4, '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`, wsID)
				execOrFatal(t, db, `UPDATE credentials SET folder_id = 'floor-4' WHERE id = ?`, credID)
			}
			gk := &capturingEvaluator{resp: keeper.GatekeeperResponse{Decision: string(keeper.DecisionDeny), Reason: "no", RiskScore: 5}}
			h := NewKeeperHandler(db, "internal-token", gk, slog.New(slog.DiscardHandler)).
				WithSecrets(&mockSecretGetter{secrets: map[string]string{credID: "hunter2"}}).
				WithContainer(&mockContainerExec{})

			w := doKeeperRequest(h, keeperRequestBody{RequestingAgentID: agentID, RequestingCrewID: crewID,
				WorkspaceID: wsID, CredentialID: credID, Intent: "list the open pull requests"})
			if w.Code != http.StatusOK || gk.seen.SecurityLevel != tc.expect {
				t.Errorf("request: status %d, judged at %d, want %d: %s", w.Code, gk.seen.SecurityLevel, tc.expect, w.Body)
			}
			gk.called = false
			w = doKeeperExecute(h, keeperExecuteBody{RequestingAgentID: agentID, RequestingCrewID: crewID,
				WorkspaceID: wsID, CredentialID: credID, Intent: "list the open pull requests",
				Command: "gh pr list", ContainerID: "c"})
			if !gk.called || gk.seen.SecurityLevel != tc.expect {
				t.Errorf("execute: status %d, judged at %d, want %d: %s", w.Code, gk.seen.SecurityLevel, tc.expect, w.Body)
			}
		})
	}
}
