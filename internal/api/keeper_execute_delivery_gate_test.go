package api

import (
	"log/slog"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/creddelivery"
	"github.com/crewship-ai/crewship/internal/keeper"
)

// keeperGateRig seeds a crew, an agent and one handle-only credential the
// agent holds, and returns a Keeper handler whose gatekeeper ALLOWs and whose
// boot store carries the value (so both the store and the vault fallback are
// behind the gate).
func keeperGateRig(t *testing.T, sensitivity, credType string) (h *KeeperHandler, ctr *mockContainerExec, body keeperExecuteBody, credID string) {
	t.Helper()
	db := setupTestDB(t)
	setTestEncryptionKey(t)
	userID := seedTestUser(t, db)
	wsID := seedTestWorkspace(t, db, userID)
	crewID := "kg-crew-" + wsID
	execOrFatal(t, db, `INSERT INTO crews (id, workspace_id, name, slug) VALUES (?, ?, 'KG', 'kg')`, crewID, wsID)
	agentID := "kg-agent-" + wsID
	execOrFatal(t, db, `INSERT INTO agents (id, crew_id, workspace_id, name, slug) VALUES (?, ?, ?, 'Kay', 'kay')`, agentID, crewID, wsID)
	credID = seedActiveCredentialAfterBoot(t, db, wsID, agentID, userID, "prod-db-password", credType, "DB_PASSWORD", gateRunPlaintext)
	execOrFatal(t, db, `UPDATE credentials SET sensitivity = ? WHERE id = ?`, sensitivity, credID)
	gk := &mockEvaluator{resp: keeper.GatekeeperResponse{Decision: string(keeper.DecisionAllow), Reason: "ok", RiskScore: 1}}
	ctr = &mockContainerExec{output: "done", exitCode: 0, execID: "exec-kg"}
	store := &mockSecretGetter{secrets: map[string]string{credID: gateRunPlaintext}}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	h = NewKeeperHandler(db, "internal-token", gk, logger).WithSecrets(store).WithContainer(ctr)
	body = keeperExecuteBody{
		RequestingAgentID: agentID, RequestingCrewID: crewID, WorkspaceID: wsID, CredentialID: credID,
		Intent: "check the db", Command: "psql -c 'select 1'", EnvVar: "DB_PASSWORD", ContainerID: "test-container",
	}
	return
}

// A SEALED secret never enters the agent container, not even through Keeper:
// the execute is refused before the value is read, the error names the
// credential, and nothing is executed.
func TestKeeperExecuteDeliveryGate_SealedSecretRefused(t *testing.T) {
	h, ctr, body, credID := keeperGateRig(t, "SEALED", "SECRET")
	w := doKeeperExecute(h, body)
	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403; body=%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "prod-db-password") || strings.Contains(w.Body.String(), gateRunPlaintext) {
		t.Fatalf("body = %s, want the credential named and no value", w.Body.String())
	}
	if len(ctr.lastExecEnv) != 0 {
		t.Fatalf("command executed with env %v", ctr.lastExecEnv)
	}
	rows := deliveryAuditRows(t, h.db, credID)
	if len(rows) != 1 || rows[0]["outcome"] != "refused" || rows[0]["consumer"] != string(creddelivery.ConsumerKeeper) {
		t.Errorf("audit = %v, want one KEEPER refusal", rows)
	}
}

// A STANDARD handle-only secret is exactly what Keeper exists for: delivered
// into the exec env, audited as the keeper exception.
func TestKeeperExecuteDeliveryGate_StandardHandleOnlyAllowed(t *testing.T) {
	h, ctr, body, credID := keeperGateRig(t, "STANDARD", "SECRET")
	w := doKeeperExecute(h, body)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d; body=%s", w.Code, w.Body.String())
	}
	found := false
	for _, e := range ctr.lastExecEnv {
		if e == "DB_PASSWORD="+gateRunPlaintext {
			found = true
		}
	}
	if !found {
		t.Fatalf("exec env = %v, want the value injected", ctr.lastExecEnv)
	}
	rows := deliveryAuditRows(t, h.db, credID)
	if len(rows) != 1 || rows[0]["outcome"] != "exception" || rows[0]["reason"] != creddelivery.ReasonKeeperHandleOnly {
		t.Errorf("audit = %v, want one keeper exception row", rows)
	}
}

// Security review 4, finding 5: Keeper decides a value by its shape once it is
// open. A SECRET, GENERIC_SECRET or API_KEY whose marker says nothing (never
// classified, or classified before the value changed) holding a Claude
// setup-token is the long-lived token of D6: refused without an admin
// exception under delivery_v2, nothing executed; warned and audited as such
// with the flag off.
func TestKeeperExecuteDeliveryGate_SetupTokenByShapeNeedsException(t *testing.T) {
	for _, typ := range []string{"SECRET", "GENERIC_SECRET", "API_KEY"} {
		t.Run(typ, func(t *testing.T) {
			withProcessDeliveryV2(t, true)
			h, ctr, body, credID := keeperGateRig(t, "STANDARD", typ)
			execOrFatal(t, h.db, `UPDATE credentials SET value_shape = '' WHERE id = ?`, credID)
			h.WithSecrets(&mockSecretGetter{secrets: map[string]string{credID: shapedSetupToken}})
			w := doKeeperExecute(h, body)
			if w.Code != http.StatusForbidden || strings.Contains(w.Body.String(), shapedSetupToken) {
				t.Fatalf("status = %d body=%s, want 403 without the value", w.Code, w.Body.String())
			}
			if len(ctr.lastExecEnv) != 0 {
				t.Fatalf("command executed with env %v", ctr.lastExecEnv)
			}
			found := false
			for _, r := range deliveryAuditRows(t, h.db, credID) {
				if r["reason"] == creddelivery.ReasonLongLivedTokenNoException && r["outcome"] == "refused" {
					found = true
				}
			}
			if !found {
				t.Errorf("audit = %v, want a refused %s row", deliveryAuditRows(t, h.db, credID), creddelivery.ReasonLongLivedTokenNoException)
			}
		})
	}
	t.Run("exception_allowed", func(t *testing.T) {
		withProcessDeliveryV2(t, true)
		h, ctr, body, credID := keeperGateRig(t, "STANDARD", "SECRET")
		execOrFatal(t, h.db, `UPDATE credentials SET value_shape = '', agent_delivery = 'exception' WHERE id = ?`, credID)
		h.WithSecrets(&mockSecretGetter{secrets: map[string]string{credID: shapedSetupToken}})
		if w := doKeeperExecute(h, body); w.Code != http.StatusOK {
			t.Fatalf("status = %d body=%s, want the excepted token executed", w.Code, w.Body.String())
		}
		if len(ctr.lastExecEnv) == 0 {
			t.Fatal("command not executed")
		}
	})
}
