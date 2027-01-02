package api

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/creddelivery"
	"github.com/crewship-ai/crewship/internal/encryption"
)

// Delivery-gate behaviour of the agent run resolver (/internal/agents/{id}/resolve
// and the chat resolve that shares it), matrix row A1 — the
// loadDeliveredCredentials boot path.

const gateRunPlaintext = "gate-run-plaintext-7a1f"

func seedRunCredential(t *testing.T, h *InternalHandler, wsID, agentID, id, name, envVar, credType, provider, sensitivity string, handleOnly bool, agentDelivery string) {
	t.Helper()
	enc, err := encryption.Encrypt(gateRunPlaintext)
	if err != nil {
		t.Fatal(err)
	}
	if sensitivity == "" {
		sensitivity = "STANDARD"
	}
	ho := 0
	if handleOnly {
		ho = 1
	}
	execOrFatal(t, h.db, `INSERT INTO credentials (id, workspace_id, name, encrypted_value, type, provider, status, created_by, sensitivity, handle_only, agent_delivery)
		VALUES (?, ?, ?, ?, ?, ?, 'ACTIVE', 'test-user-id', ?, ?, ?)`, id, wsID, name, enc, credType, provider, sensitivity, ho, agentDelivery)
	execOrFatal(t, h.db, `INSERT INTO agent_credentials (id, agent_id, credential_id, env_var_name, priority) VALUES (?, ?, ?, ?, 1)`,
		"ac-"+id, agentID, id, envVar)
}

func assertRunRefused(t *testing.T, code int, body, credName string) {
	t.Helper()
	if code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422; body=%s", code, body)
	}
	if !strings.Contains(body, credName) {
		t.Errorf("refusal body does not name the credential %q: %s", credName, body)
	}
	if strings.Contains(body, gateRunPlaintext) {
		t.Fatalf("refusal body carries the plaintext: %s", body)
	}
}

// SEALED is enforced with the flag OFF: the run is refused before decryption
// and the error names the credential.
func TestResolveDeliveryGate_SealedSecretRefusesRunWithFlagOff(t *testing.T) {
	h, wsID, _, agentID := covCfg2Rig(t)
	seedRunCredential(t, h, wsID, agentID, "cr-sealed", "prod-db-password", "DB_PASSWORD", "GENERIC_SECRET", "NONE", "SEALED", false, credAgentDeliveryException)
	rr := covCfg2Resolve(t, h, agentID)
	assertRunRefused(t, rr.Code, rr.Body.String(), "prod-db-password")
	rows := deliveryAuditRows(t, h.db, "cr-sealed")
	if len(rows) != 1 || rows[0]["outcome"] != "refused" || rows[0]["reason"] != creddelivery.ReasonSealedAgent {
		t.Errorf("audit = %v, want one refused/%s row", rows, creddelivery.ReasonSealedAgent)
	}
}

// Flag OFF: a plain secret with no protected path keeps today's behaviour —
// delivered — and the would-be refusal is warned about in the audit timeline.
func TestResolveDeliveryGate_PlainSecretFlagOffDeliversAndAudits(t *testing.T) {
	h, wsID, _, agentID := covCfg2Rig(t)
	seedRunCredential(t, h, wsID, agentID, "cr-plain", "gh-pat", "GH_TOKEN", "GENERIC_SECRET", "GITHUB", "", false, "")
	rr := covCfg2Resolve(t, h, agentID)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d; body=%s", rr.Code, rr.Body.String())
	}
	if v, ok := credValueFor(t, rr.Body.Bytes(), "GH_TOKEN"); !ok || v != gateRunPlaintext {
		t.Fatalf("GH_TOKEN = %q (present=%v), want the value delivered for compatibility", v, ok)
	}
	rows := deliveryAuditRows(t, h.db, "cr-plain")
	if len(rows) != 1 || rows[0]["outcome"] != "warned" || rows[0]["reason"] != creddelivery.ReasonNoProtectedPath {
		t.Errorf("audit = %v, want one warned/no_protected_path row", rows)
	}
}

// Flag ON: the same credential refuses the run, naming it, value never sent.
func TestResolveDeliveryGate_PlainSecretFlagOnRefusesRun(t *testing.T) {
	h, wsID, _, agentID := covCfg2Rig(t)
	h.SetCredentialDeliveryV2(true)
	seedRunCredential(t, h, wsID, agentID, "cr-plain", "gh-pat", "GH_TOKEN", "GENERIC_SECRET", "GITHUB", "", false, "")
	rr := covCfg2Resolve(t, h, agentID)
	assertRunRefused(t, rr.Code, rr.Body.String(), "gh-pat")
}

// Flag ON: an admin-approved exception is delivered, and audited as one.
func TestResolveDeliveryGate_AdminExceptionDeliveredWithFlagOn(t *testing.T) {
	h, wsID, _, agentID := covCfg2Rig(t)
	h.SetCredentialDeliveryV2(true)
	seedRunCredential(t, h, wsID, agentID, "cr-exc", "gh-pat", "GH_TOKEN", "GENERIC_SECRET", "GITHUB", "", false, credAgentDeliveryException)
	rr := covCfg2Resolve(t, h, agentID)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d; body=%s", rr.Code, rr.Body.String())
	}
	if v, _ := credValueFor(t, rr.Body.Bytes(), "GH_TOKEN"); v != gateRunPlaintext {
		t.Fatalf("GH_TOKEN = %q, want the exception delivered", v)
	}
	rows := deliveryAuditRows(t, h.db, "cr-exc")
	if len(rows) != 1 || rows[0]["outcome"] != "exception" || rows[0]["mode"] != string(creddelivery.ModeException) {
		t.Errorf("audit = %v, want one exception row", rows)
	}
}

// Flag ON: an LLM key the sidecar proxy serves is Protected — delivered to the
// sidecar, no refusal, no audit noise.
func TestResolveDeliveryGate_SidecarLLMKeyProtectedWithFlagOn(t *testing.T) {
	h, wsID, _, agentID := covCfg2Rig(t)
	h.SetCredentialDeliveryV2(true)
	seedRunCredential(t, h, wsID, agentID, "cr-llm", "anthropic", "ANTHROPIC_API_KEY", "API_KEY", "ANTHROPIC", "SEALED", false, "")
	rr := covCfg2Resolve(t, h, agentID)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d; body=%s", rr.Code, rr.Body.String())
	}
	if v, _ := credValueFor(t, rr.Body.Bytes(), "ANTHROPIC_API_KEY"); v != gateRunPlaintext {
		t.Fatalf("ANTHROPIC_API_KEY = %q, want the sidecar key delivered", v)
	}
	if rows := deliveryAuditRows(t, h.db, "cr-llm"); len(rows) != 0 {
		t.Errorf("audit = %v, want none for a protected delivery", rows)
	}
}

// handle_only is enforced with either flag value by withholding: the entry
// travels as a handle (no value), the run is not failed.
func TestResolveDeliveryGate_HandleOnlyWithheldNotFailed(t *testing.T) {
	for _, v2 := range []bool{false, true} {
		h, wsID, _, agentID := covCfg2Rig(t)
		h.SetCredentialDeliveryV2(v2)
		seedRunCredential(t, h, wsID, agentID, "cr-handle", "deploy-key", "DEPLOY_KEY", "GENERIC_SECRET", "NONE", "", true, credAgentDeliveryException)
		rr := covCfg2Resolve(t, h, agentID)
		if rr.Code != http.StatusOK {
			t.Fatalf("v2=%v status = %d; body=%s", v2, rr.Code, rr.Body.String())
		}
		if strings.Contains(rr.Body.String(), gateRunPlaintext) {
			t.Fatalf("v2=%v handle-only plaintext in the resolve body", v2)
		}
		if _, ok := credValueFor(t, rr.Body.Bytes(), "DEPLOY_KEY"); !ok {
			t.Errorf("v2=%v handle-only entry dropped; the handle must still travel", v2)
		}
	}
}

// Secret parts: a provider login's refresh token is refused even though the
// login itself is a SEALED system exception; the access value and the other
// parts still arrive. A refused part never fails the run. A ChatGPT (Codex)
// login: the Claude setup-token has no refresh token and, SEALED, is refused
// whole (owner decision D6).
func TestResolvedEntries_LoginRefreshTokenPartWithheld(t *testing.T) {
	h, wsID, _, agentID := covCfg2Rig(t)
	enc := func(s string) string {
		v, err := encryption.Encrypt(s)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	d := deliveredCredential{
		ID: "cr-login", Name: "chatgpt-login", EnvVar: "CODEX_LOGIN", Type: "PROVIDER_LOGIN",
		Provider: "OPENAI", Sensitivity: "SEALED", EncryptedValue: enc("access-tok"), LoginMode: "subscription",
		Fields: []deliveredCredentialField{
			{Key: "refresh_token", EnvVar: "CODEX_LOGIN_REFRESH_TOKEN", EncryptedValue: enc("refresh-secret-xyz"), IsSecret: true},
			{Key: "id_token", EnvVar: "CODEX_LOGIN_ID_TOKEN", EncryptedValue: enc("id-tok"), IsSecret: true},
			{Key: "plan", EnvVar: "CODEX_LOGIN_PLAN", Value: "plus"},
		},
	}
	_ = wsID
	g := newCredDeliveryGate(nil, newTestLogger(), true, agentID, "agent_run")
	out := resolvedDeliveredCredentialEntries(context.Background(), h.logger, agentID, []deliveredCredential{d}, g)
	if err := g.err(); err != nil {
		t.Fatalf("refused part failed the run: %v", err)
	}
	if len(out) != 1 || out[0].Value != "access-tok" {
		t.Fatalf("entries = %+v, want the login's access value", out)
	}
	keys := map[string]string{}
	for _, f := range out[0].Fields {
		keys[f.Key] = f.Value
	}
	if _, ok := keys["refresh_token"]; ok {
		t.Fatalf("refresh_token part delivered to the agent: %+v", out[0].Fields)
	}
	if keys["id_token"] != "id-tok" || keys["plan"] != "plus" {
		t.Errorf("other parts = %+v, want id_token and plan", keys)
	}
}

// The gate decides BEFORE decryption: a refused row is never opened. Proven
// with ciphertext that cannot decrypt — opening it would log a decrypt error
// and drop the row silently instead of refusing the run by name.
func TestResolvedEntries_RefusedRowIsNeverDecrypted(t *testing.T) {
	h, _, _, agentID := covCfg2Rig(t)
	d := deliveredCredential{ID: "cr-x", Name: "never-open", EnvVar: "X", Type: "GENERIC_SECRET", Provider: "NONE",
		Sensitivity: "SEALED", EncryptedValue: "not-ciphertext"}
	g := newCredDeliveryGate(nil, newTestLogger(), false, agentID, "agent_run")
	out := resolvedDeliveredCredentialEntries(context.Background(), h.logger, agentID, []deliveredCredential{d}, g)
	if len(out) != 0 {
		t.Fatalf("entries = %+v, want none", out)
	}
	if err := g.err(); err == nil || !strings.Contains(err.Error(), "never-open") {
		t.Fatalf("err = %v, want a refusal naming never-open", err)
	}
}
