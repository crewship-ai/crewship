package api

import (
	"context"
	"database/sql"
	"net/http"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/encryption"
	"github.com/crewship-ai/crewship/internal/orchestrator"
)

// opencodeAgentGrant seeds the dev3 case: an OPENCODE agent on ANTHROPIC /
// claude-haiku-4-5 whose only model credential is an agent grant of an
// API_KEY delivered as ANTHROPIC_API_KEY.
func opencodeAgentGrant(t *testing.T, value string) (*sql.DB, string, string) {
	t.Helper()
	db, userID, wsID, _, agentID := acrSeed(t, "OPENCODE", "ANTHROPIC", "claude-haiku-4-5")
	acrCredential(t, db, wsID, userID, "cred-anthropic", "anthropic-key", "API_KEY", "ANTHROPIC")
	enc, err := encryption.Encrypt(value)
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}
	execOrFatal(t, db, `UPDATE credentials SET encrypted_value = ? WHERE id = 'cred-anthropic'`, enc)
	execOrFatal(t, db, `INSERT INTO agent_credentials (id, agent_id, credential_id, env_var_name, priority, created_at)
		VALUES ('ac-anthropic', ?, 'cred-anthropic', 'ANTHROPIC_API_KEY', 0, datetime('now'))`, agentID)
	return db, wsID, agentID
}

// runVerdict is what the chat bridge decides: the run's resolve projection
// (resolvedDeliveredCredentialEntries), mapped the way chatbridge's resolver
// maps it, through the same classifier.
func runVerdict(t *testing.T, db *sql.DB, agentID string) orchestrator.ModelCredentialState {
	t.Helper()
	delivered, _, err := loadDeliveredCredentials(context.Background(), db, agentID)
	if err != nil {
		t.Fatalf("load delivered: %v", err)
	}
	var creds []orchestrator.Credential
	for _, e := range resolvedDeliveredCredentialEntries(t.Context(), newTestLogger(), agentID, delivered, nil) {
		c := orchestrator.Credential{ID: e.ID, EnvVarName: e.EnvVar, PlainValue: e.Value, Priority: e.Priority, Type: e.Type,
			OAuthPrimary: e.OAuthPrimary, Provider: e.Provider, HandleOnly: e.HandleOnly, AgentIDs: e.AgentIDs, AgentGrants: e.AgentGrants}
		for _, f := range e.Fields {
			c.Fields = append(c.Fields, orchestrator.CredentialField{Key: f.Key, EnvVar: f.EnvVar, Value: f.Value, IsSecret: f.IsSecret})
		}
		creds = append(creds, c)
	}
	return orchestrator.ModelCredentialReadiness("OPENCODE", "ANTHROPIC", "claude-haiku-4-5", creds).State
}

func TestAgentCredentialReadiness_OpenCodeAgentGrantAPIKey(t *testing.T) {
	db, wsID, agentID := opencodeAgentGrant(t, "sk-ant-api03-test")
	code, out, body := acrGet(t, db, wsID, agentID, "OWNER")
	if code != http.StatusOK {
		t.Fatalf("status = %d body=%s", code, body)
	}
	mc := out.ModelCredential
	if mc.State != "ready" || mc.Source != "agent_grant" || mc.Delivery != "env" || mc.Provider != "ANTHROPIC" {
		t.Fatalf("model_credential = %+v, want ready agent_grant env ANTHROPIC", mc)
	}
	if got := runVerdict(t, db, agentID); string(got) != mc.State {
		t.Fatalf("run resolve says %q, readiness says %q", got, mc.State)
	}
	if strings.Contains(body, "sk-ant-") {
		t.Fatalf("response carries a credential value: %s", body)
	}
}

// A Claude subscription token stored as an API key is a login to the runtime
// and OpenCode cannot use it. Readiness used to judge by type alone and said
// "ready" while the bridge refused every chat send.
func TestAgentCredentialReadiness_SubscriptionTokenAsKeyMatchesRun(t *testing.T) {
	db, wsID, agentID := opencodeAgentGrant(t, "sk-ant-oat01-test")
	code, out, body := acrGet(t, db, wsID, agentID, "OWNER")
	if code != http.StatusOK {
		t.Fatalf("status = %d body=%s", code, body)
	}
	if out.ModelCredential.State != "missing" {
		t.Fatalf("state = %q, want missing (body %s)", out.ModelCredential.State, body)
	}
	if got := runVerdict(t, db, agentID); got != orchestrator.ModelCredentialMissing {
		t.Fatalf("run resolve says %q, want missing", got)
	}
	if !strings.Contains(strings.Join(out.Notes, " "), "Claude subscription token") {
		t.Errorf("missing verdict must name the cause: %v", out.Notes)
	}
	if strings.Contains(strings.Join(out.Notes, " "), "sk-ant-oat01-test") {
		t.Fatalf("response carries a credential value: %s", body)
	}
}

// A value that does not open is judged by its type, as before the value was
// read: a granted Claude Code login stays ready (the CLI acceptance test
// stores an opaque blob for exactly this).
func TestAgentCredentialReadiness_UnopenedLoginJudgedByType(t *testing.T) {
	db, userID, wsID, _, agentID := acrSeed(t, "CLAUDE_CODE", "ANTHROPIC", "claude-sonnet-4-5")
	acrCredential(t, db, wsID, userID, "cred-claude", "CLAUDE_CODE_OAUTH_TOKEN", "AI_CLI_TOKEN", "ANTHROPIC")
	execOrFatal(t, db, `UPDATE credentials SET encrypted_value = 'opaque' WHERE id = 'cred-claude'`)
	execOrFatal(t, db, `INSERT INTO agent_credentials (id, agent_id, credential_id, env_var_name, priority, created_at)
		VALUES ('ac-claude', ?, 'cred-claude', 'CLAUDE_CODE_OAUTH_TOKEN', 0, datetime('now'))`, agentID)
	_, out, _ := acrGet(t, db, wsID, agentID, "OWNER")
	if mc := out.ModelCredential; mc.State != "ready" || mc.Source != "agent_grant" || mc.Delivery != "login_env" {
		t.Fatalf("model_credential = %+v, want ready agent_grant login_env", mc)
	}
}
