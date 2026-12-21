package api

import (
	"context"
	"strings"
	"testing"
)

// `agent create --assign-credentials` with a crew-linked model key named
// "Claude key": the grant used to take the display name as its variable, so
// delivery dropped it, the crew link was suppressed by the grant row, and a
// later `credential assign` answered 409. The key must now reach the agent
// under its provider's variable.
func TestAutoAssign_ModelKeyGetsProviderVariable(t *testing.T) {
	db := setupTestDB(t)
	userID := seedTestUser(t, db)
	ws := seedTestWorkspace(t, db, userID)
	crew := seedTestCrew(t, db, ws)
	execOrFatal(t, db, `INSERT INTO agents (id, crew_id, workspace_id, name, slug, cli_adapter, llm_provider)
		VALUES ('ag-key', ?, ?, 'Key', 'key', 'CLAUDE_CODE', 'ANTHROPIC')`, crew, ws)
	execOrFatal(t, db, `INSERT INTO credentials (id, workspace_id, name, encrypted_value, type, provider, created_by)
		VALUES ('cr-key', ?, 'Claude key', 'enc', 'API_KEY', 'ANTHROPIC', ?)`, ws, userID)
	execOrFatal(t, db, `INSERT INTO credential_crews (credential_id, crew_id) VALUES ('cr-key', ?)`, crew)

	autoAssignCredentials(context.Background(), db, newTestLogger(), noopEmitter{}, ws, "ag-key", "2026-12-21T00:00:00Z")

	var slot string
	if err := db.QueryRow(`SELECT env_var_name FROM agent_credentials WHERE agent_id = 'ag-key' AND credential_id = 'cr-key'`).Scan(&slot); err != nil {
		t.Fatal(err)
	}
	if slot != "ANTHROPIC_API_KEY" {
		t.Fatalf("granted as %q, want ANTHROPIC_API_KEY", slot)
	}
	delivered, notices, err := loadDeliveredCredentials(context.Background(), db, "ag-key")
	if err != nil {
		t.Fatal(err)
	}
	if len(delivered) != 1 || delivered[0].ID != "cr-key" || delivered[0].EnvVar != "ANTHROPIC_API_KEY" {
		t.Fatalf("delivered = %+v, notices = %+v", delivered, notices)
	}
}

// Without the explicit assignment the crew link alone still does not give a
// key its provider's variable (credential_slot_delivery.go).
func TestCrewLinkedModelKeyAloneIsNotDelivered(t *testing.T) {
	db := setupTestDB(t)
	userID := seedTestUser(t, db)
	ws := seedTestWorkspace(t, db, userID)
	crew := seedTestCrew(t, db, ws)
	execOrFatal(t, db, `INSERT INTO agents (id, crew_id, workspace_id, name, slug, cli_adapter, llm_provider)
		VALUES ('ag-key', ?, ?, 'Key', 'key', 'CLAUDE_CODE', 'ANTHROPIC')`, crew, ws)
	execOrFatal(t, db, `INSERT INTO credentials (id, workspace_id, name, encrypted_value, type, provider, created_by)
		VALUES ('cr-key', ?, 'Claude key', 'enc', 'API_KEY', 'ANTHROPIC', ?)`, ws, userID)
	execOrFatal(t, db, `INSERT INTO credential_crews (credential_id, crew_id) VALUES ('cr-key', ?)`, crew)
	delivered, notices, err := loadDeliveredCredentials(context.Background(), db, "ag-key")
	if err != nil {
		t.Fatal(err)
	}
	if len(delivered) != 0 || len(notices) != 1 {
		t.Fatalf("delivered = %+v, notices = %+v", delivered, notices)
	}
}

// A grant stored under a name delivery cannot use (what auto-assign wrote
// before) is reported by readiness, and a second assign names it.
func TestStaleGrantIsReportedAndExplained(t *testing.T) {
	db, userID, wsID, _, agentID := acrSeed(t, "CLAUDE_CODE", "ANTHROPIC", "claude-sonnet-5")
	acrCredential(t, db, wsID, userID, "cr-stale", "Claude key", "API_KEY", "ANTHROPIC")
	execOrFatal(t, db, `INSERT INTO agent_credentials (id, agent_id, credential_id, env_var_name) VALUES ('g1', ?, 'cr-stale', 'Claude key')`, agentID)

	code, out, body := acrGet(t, db, wsID, agentID, "OWNER")
	if code != 200 || out.ModelCredential.State != "missing" || len(out.NotDelivered) != 1 {
		t.Fatalf("readiness %d: %s", code, body)
	}
	if nd := out.NotDelivered[0]; nd.CredentialID != "cr-stale" || nd.Requested != "Claude key" || nd.CredentialName != "Claude key" || nd.Reason == "" {
		t.Fatalf("not delivered = %+v", nd)
	}

	msg := existingGrantConflict(context.Background(), db, agentID, "cr-stale")
	if !strings.Contains(msg, `"Claude key"`) || !strings.Contains(msg, "not delivered") {
		t.Fatalf("conflict = %q", msg)
	}
	execOrFatal(t, db, `UPDATE agent_credentials SET env_var_name = 'ANTHROPIC_API_KEY' WHERE id = 'g1'`)
	if msg := existingGrantConflict(context.Background(), db, agentID, "cr-stale"); msg != "Credential already assigned to agent as ANTHROPIC_API_KEY" {
		t.Fatalf("conflict = %q", msg)
	}
}
