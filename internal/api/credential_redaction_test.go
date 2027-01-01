package api

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/crewship-ai/crewship/internal/encryption"
	"github.com/crewship-ai/crewship/internal/orchestrator"
)

// A recovered reply is shown only when every value the run started with is known
// again. Were a kind of credential opened differently here than by the loader of
// a run, replies of its agents would always be withheld.
func TestCredentialsForRedactionMatchWhatARunGets(t *testing.T) {
	setTestEncryptionKey(t)
	db := setupTestDB(t)
	user := seedTestUser(t, db)
	ws := seedTestWorkspace(t, db, user)
	crew := seedTestCrew(t, db, ws)
	agent := "redaction-agent"
	seal := func(v string) string {
		out, err := encryption.Encrypt(v)
		require.NoError(t, err)
		return out
	}
	exec := func(q string, args ...any) {
		t.Helper()
		_, err := db.Exec(q, args...)
		require.NoError(t, err)
	}
	exec(`INSERT INTO agents(id,workspace_id,crew_id,name,slug) VALUES(?,?,?,'Redaction','redaction')`, agent, ws, crew)
	for _, c := range []struct{ id, kind, provider, value string }{
		{"plain", "SECRET", "NONE", "plain-secret-value"},
		{"key", "API_KEY", "OPENAI", "sk-openai-secret"},
		{"gateway", "API_KEY", "OPENAI_COMPAT", `{"baseURL":"https://gateway.example.com/v1","apiKey":"gateway-secret","headers":{"X-Token":"gateway-header-secret-value"}}`},
		{"token", "CLI_TOKEN", "GITHUB", "github-secret-value"},
	} {
		exec(`INSERT INTO credentials(id,workspace_id,name,encrypted_value,type,provider,created_by,created_at,updated_at) VALUES(?,?,?,?,?,?,?,datetime('now'),datetime('now'))`, c.id, ws, c.id, seal(c.value), c.kind, c.provider, user)
		exec(`INSERT INTO agent_credentials(id,agent_id,credential_id,env_var_name) VALUES(?,?,?,?)`, "grant-"+c.id, agent, c.id, "VAR_"+c.id)
	}
	// An MCP server asks for the client of this login by variable name.
	exec(`INSERT INTO credentials(id,workspace_id,name,encrypted_value,type,provider,oauth_client_id,oauth_client_secret_enc,created_by,created_at,updated_at) VALUES('login',?,'acme-login',?,'OAUTH2','NONE','acme-client-id',?,?,datetime('now'),datetime('now'))`, ws, seal("acme-access-token"), seal("acme-client-secret"), user)
	exec(`INSERT INTO agent_credentials(id,agent_id,credential_id,env_var_name) VALUES('grant-login',?,'login','ACME_TOKEN')`, agent)
	exec(`INSERT INTO credential_rotations(id,credential_id,old_value,rotated_by,rotated_at,expires_at,status) VALUES('rotation','key',?,?,datetime('now'),'2999-01-01T00:00:00Z','ACTIVE')`, seal("sk-openai-previous"), user)

	delivered, _, err := loadDeliveredCredentials(t.Context(), db, agent)
	require.NoError(t, err)
	granted := map[string]bool{}
	for _, d := range delivered {
		granted[d.ID] = true
	}
	entries := resolvedDeliveredCredentialEntries(t.Context(), newTestLogger(), agent, delivered, nil)
	entries = autoResolveMCPCredentials(t.Context(), db, newTestLogger(), mcpRefScope{workspaceID: ws, granted: granted}, entries,
		`{"mcpServers":{"acme":{"command":"acme","env":{"ID":"${ACME_CLIENT_ID}","SECRET":"${ACME_CLIENT_SECRET}"}}}}`)
	var run []orchestrator.Credential
	for _, e := range entries {
		run = append(run, orchestrator.Credential{ID: e.ID, Type: e.Type, PlainValue: e.Value, GraceToken: e.GraceToken, Headers: e.Headers})
	}
	require.Len(t, run, 7, "five credentials and the two client values")
	marks := func(c []orchestrator.Credential) []string {
		proof := orchestrator.ProveRunSecrets(orchestrator.AgentRunRequest{RunID: "run", Credentials: c})
		require.NotNil(t, proof)
		return proof.Marks
	}
	require.Len(t, marks(run), 9, "seven values, one header and one previous value")
	again, err := CredentialsForRedaction(t.Context(), db, ws, agent)
	require.NoError(t, err)
	require.Subset(t, marks(again), marks(run))

	foreign, err := CredentialsForRedaction(t.Context(), db, "another-workspace", agent)
	require.NoError(t, err)
	require.Empty(t, foreign)
}
