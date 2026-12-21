package api

import (
	"context"
	"database/sql"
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

// assignedTo lists the credential ids auto-assign granted the agent, by slot.
func assignedTo(t *testing.T, db *sql.DB, agentID string) map[string]string {
	t.Helper()
	rows, err := db.Query(`SELECT credential_id, env_var_name FROM agent_credentials WHERE agent_id = ?`, agentID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var id, slot string
		if err := rows.Scan(&id, &slot); err != nil {
			t.Fatal(err)
		}
		out[id] = slot
	}
	return out
}

// A workspace that holds a subscription login next to a metered key: the
// automatic assignment must leave the key out, or the run routes through it
// and bills it in silence (#5991). Claude Code's OAuth token and a Codex
// ChatGPT login alike.
func TestAutoAssign_KeyIsLeftOutNextToALogin(t *testing.T) {
	for _, tc := range []struct {
		name, adapter, provider, loginType, loginName, mode, wantSlot string
	}{
		{"claude oauth token", "CLAUDE_CODE", "ANTHROPIC", "AI_CLI_TOKEN", "CLAUDE_CODE_OAUTH_TOKEN", "", "CLAUDE_CODE_OAUTH_TOKEN"},
		{"codex chatgpt login", "CODEX_CLI", "OPENAI", "PROVIDER_LOGIN", "ChatGPT Plus", "subscription", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := setupTestDB(t)
			userID := seedTestUser(t, db)
			ws := seedTestWorkspace(t, db, userID)
			crew := seedTestCrew(t, db, ws)
			execOrFatal(t, db, `INSERT INTO agents (id, crew_id, workspace_id, name, slug, cli_adapter, llm_provider)
				VALUES ('ag', ?, ?, 'A', 'a', ?, ?)`, crew, ws, tc.adapter, tc.provider)
			execOrFatal(t, db, `INSERT INTO credentials (id, workspace_id, name, encrypted_value, type, provider, created_by, created_at)
				VALUES ('cr-login', ?, ?, 'enc', ?, ?, ?, '2026-01-01T00:00:01Z')`, ws, tc.loginName, tc.loginType, tc.provider, userID)
			if tc.mode != "" {
				execOrFatal(t, db, `INSERT INTO credential_fields (credential_id, key, value, is_secret, ordinal) VALUES ('cr-login', 'mode', ?, 0, 0)`, tc.mode)
			}
			execOrFatal(t, db, `INSERT INTO credentials (id, workspace_id, name, encrypted_value, type, provider, created_by, created_at)
				VALUES ('cr-key', ?, 'Metered key', 'enc', 'API_KEY', ?, ?, '2026-01-01T00:00:00Z')`, ws, tc.provider, userID)

			autoAssignCredentials(context.Background(), db, newTestLogger(), noopEmitter{}, ws, "ag", "2026-12-21T00:00:00Z")

			got := assignedTo(t, db, "ag")
			if _, ok := got["cr-key"]; ok {
				t.Fatalf("the metered key was assigned next to a login: %v", got)
			}
			slot, ok := got["cr-login"]
			if !ok || (tc.wantSlot != "" && slot != tc.wantSlot) {
				t.Fatalf("the login was not assigned: %v", got)
			}
		})
	}
}

// Two keys for one provider: only the oldest takes the variable; the other
// is not granted to shadow it.
func TestAutoAssign_OneKeyPerVariable(t *testing.T) {
	db := setupTestDB(t)
	userID := seedTestUser(t, db)
	ws := seedTestWorkspace(t, db, userID)
	crew := seedTestCrew(t, db, ws)
	execOrFatal(t, db, `INSERT INTO agents (id, crew_id, workspace_id, name, slug, cli_adapter, llm_provider)
		VALUES ('ag', ?, ?, 'A', 'a', 'CLAUDE_CODE', 'ANTHROPIC')`, crew, ws)
	execOrFatal(t, db, `INSERT INTO credentials (id, workspace_id, name, encrypted_value, type, provider, created_by, created_at)
		VALUES ('cr-old', ?, 'Old key', 'enc', 'API_KEY', 'ANTHROPIC', ?, '2026-01-01T00:00:00Z'),
		       ('cr-new', ?, 'New key', 'enc', 'API_KEY', 'ANTHROPIC', ?, '2026-02-01T00:00:00Z')`, ws, userID, ws, userID)
	autoAssignCredentials(context.Background(), db, newTestLogger(), noopEmitter{}, ws, "ag", "2026-12-21T00:00:00Z")
	got := assignedTo(t, db, "ag")
	if len(got) != 1 || got["cr-old"] != "ANTHROPIC_API_KEY" {
		t.Fatalf("assigned = %v, want only the oldest key as ANTHROPIC_API_KEY", got)
	}
}

// Readiness names a variable several credentials ask for, and which one the
// run reads.
func TestReadiness_SharedVariableIsReported(t *testing.T) {
	db, userID, wsID, _, agentID := acrSeed(t, "CLAUDE_CODE", "ANTHROPIC", "claude-sonnet-5")
	acrCredential(t, db, wsID, userID, "cr-a", "Key A", "API_KEY", "ANTHROPIC")
	acrCredential(t, db, wsID, userID, "cr-b", "Key B", "API_KEY", "ANTHROPIC")
	execOrFatal(t, db, `INSERT INTO agent_credentials (id, agent_id, credential_id, env_var_name) VALUES ('g-a', ?, 'cr-a', 'ANTHROPIC_API_KEY'), ('g-b', ?, 'cr-b', 'ANTHROPIC_API_KEY')`, agentID, agentID)
	_, out, body := acrGet(t, db, wsID, agentID, "OWNER")
	if len(out.SharedEnvVars) != 1 {
		t.Fatalf("shared = %s", body)
	}
	s := out.SharedEnvVars[0]
	if s.EnvVar != "ANTHROPIC_API_KEY" || s.Used.CredentialID != "cr-a" || len(s.Unused) != 1 || s.Unused[0].CredentialID != "cr-b" {
		t.Fatalf("shared = %+v", s)
	}
	if out.ModelCredential.CredentialID != "cr-a" {
		t.Fatalf("readiness and the shared report disagree on the credential the run reads: %+v", out.ModelCredential)
	}
}

// Below the manage role a provider credential's name is withheld; the name
// a stale grant stored as its variable is that same name and must go too.
func TestReadiness_RequestedNameFollowsNameRedaction(t *testing.T) {
	db, userID, wsID, _, agentID := acrSeed(t, "CLAUDE_CODE", "ANTHROPIC", "claude-sonnet-5")
	acrCredential(t, db, wsID, userID, "cr-stale", "Claude key", "API_KEY", "ANTHROPIC")
	execOrFatal(t, db, `INSERT INTO agent_credentials (id, agent_id, credential_id, env_var_name) VALUES ('g1', ?, 'cr-stale', 'Claude key')`, agentID)
	_, out, body := acrGet(t, db, wsID, agentID, "MEMBER")
	if len(out.NotDelivered) != 1 {
		t.Fatalf("not delivered = %s", body)
	}
	if strings.Contains(body, "Claude key") {
		t.Fatalf("the withheld name reached a member: %s", body)
	}
	if out.NotDelivered[0].Source != "agent_grant" || out.NotDelivered[0].Provider != "ANTHROPIC" {
		t.Fatalf("not delivered = %+v", out.NotDelivered[0])
	}
}
