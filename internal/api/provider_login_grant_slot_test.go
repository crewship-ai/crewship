package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// A subscription login reached a Codex agent through neither path a person
// uses: `agent create --assign-credentials` stored the grant under the login's
// file path (".codex/auth.json") and a crew link under the login's display
// name ("Real ChatGPT login"). Neither is a variable, so delivery dropped the
// login, readiness said "NO model credential" and the listing still showed the
// grant. These tests pin the three to one answer.

// gsRig is a workspace with one crew and one agent on adapter, plus the
// credential handler the login seeding goes through.
type gsRig struct {
	*plRig
	crewID, agentID string
}

func newGSRig(t *testing.T, adapter, llmProvider string) *gsRig {
	t.Helper()
	r := &gsRig{plRig: newPLRig(t), crewID: "gs-crew", agentID: "gs-agent"}
	execOrFatal(t, r.db, `INSERT INTO crews (id, workspace_id, name, slug) VALUES (?, ?, 'Real Test A', 'real-test-a')`, r.crewID, r.wsID)
	execOrFatal(t, r.db, `INSERT INTO agents (id, crew_id, workspace_id, name, slug, cli_adapter, llm_provider)
		VALUES (?, ?, ?, 'Cody', 'cody', ?, ?)`, r.agentID, r.crewID, r.wsID, adapter, llmProvider)
	return r
}

func (r *gsRig) delivered(t *testing.T) map[string]string {
	t.Helper()
	out, _, err := loadDeliveredCredentialSnapshot(context.Background(), r.db, r.agentID)
	if err != nil {
		t.Fatalf("delivery: %v", err)
	}
	m := map[string]string{}
	for _, d := range out {
		m[d.ID] = d.EnvVar
	}
	return m
}

func (r *gsRig) listing(t *testing.T) []agentCredentialResponse {
	t.Helper()
	h := NewAgentHandler(r.db, newTestLogger())
	req := withWorkspaceUser(httptest.NewRequest("GET", "/api/v1/agents/"+r.agentID+"/credentials", nil), r.userID, r.wsID, "OWNER")
	req.SetPathValue("agentId", r.agentID)
	w := httptest.NewRecorder()
	h.ListCredentials(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("listing: %d %s", w.Code, w.Body.String())
	}
	var out []agentCredentialResponse
	if err := json.NewDecoder(w.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	return out
}

func (r *gsRig) readiness(t *testing.T) agentCredentialReadinessResponse {
	t.Helper()
	code, out, body := acrGet(t, r.db, r.wsID, r.agentID, "OWNER")
	if code != http.StatusOK {
		t.Fatalf("readiness: %d %s", code, body)
	}
	return out
}

func listed(t *testing.T, rows []agentCredentialResponse, credID string) agentCredentialResponse {
	t.Helper()
	for _, c := range rows {
		if c.CredentialID == credID {
			return c
		}
	}
	t.Fatalf("credential %s is not listed: %+v", credID, rows)
	return agentCredentialResponse{}
}

func TestGrantSlot_AutoAssignStoresAVariable(t *testing.T) {
	for _, c := range []struct{ provider, mode, want string }{
		{"OPENAI", "subscription", "CODEX_AUTH_JSON"},
		{"ANTHROPIC", "subscription", "CLAUDE_CODE_OAUTH_TOKEN"},
		{"OPENAI", "api_key", "OPENAI_API_KEY"},
	} {
		got, ok := autoAssignSlot(c.provider, "PROVIDER_LOGIN", "Real login", c.mode)
		if !ok || got != c.want {
			t.Errorf("autoAssignSlot(%s, %s) = %q %v, want %q", c.provider, c.mode, got, ok, c.want)
		}
	}
}

// A grant written before the fix holds the login's file path. It is
// delivered under the provider's slot, and readiness and the listing agree.
func TestGrantSlot_FilePathGrantOfALoginIsDelivered(t *testing.T) {
	r := newGSRig(t, "CODEX_CLI", "OPENAI")
	credID := r.seedCodexLogin(t, "Real ChatGPT login", 48*time.Hour)
	execOrFatal(t, r.db, `INSERT INTO agent_credentials (id, agent_id, credential_id, env_var_name) VALUES ('gs-ac', ?, ?, '.codex/auth.json')`, r.agentID, credID)

	if got := r.delivered(t)[credID]; got != "CODEX_AUTH_JSON" {
		t.Fatalf("delivered as %q, want CODEX_AUTH_JSON (the login was dropped or misnamed)", got)
	}
	rd := r.readiness(t)
	if rd.ModelCredential.State != "ready" || rd.ModelCredential.CredentialID != credID || rd.ModelCredential.Delivery != "login_file" {
		t.Fatalf("readiness = %+v", rd.ModelCredential)
	}
	row := listed(t, r.listing(t), credID)
	if row.EnvVarName != "CODEX_AUTH_JSON" || row.RequestedEnvVarName != ".codex/auth.json" || row.NotDelivered != "" {
		t.Fatalf("listing row = %+v", row)
	}
}

// A login linked to the crew is delivered under its provider's slot whatever
// its display name, and the listing shows that variable, not the name.
func TestGrantSlot_CrewLinkedLoginWithAnyNameIsDelivered(t *testing.T) {
	r := newGSRig(t, "CODEX_CLI", "OPENAI")
	credID := r.seedCodexLogin(t, "Real ChatGPT login", 48*time.Hour)
	linkCredToCrew(t, r.db, credID, r.crewID)

	if got := r.delivered(t)[credID]; got != "CODEX_AUTH_JSON" {
		t.Fatalf("delivered as %q, want CODEX_AUTH_JSON", got)
	}
	if rd := r.readiness(t); rd.ModelCredential.State != "ready" || rd.ModelCredential.CredentialID != credID {
		t.Fatalf("readiness = %+v", rd.ModelCredential)
	}
	row := listed(t, r.listing(t), credID)
	if row.GrantSource != "crew" || row.EnvVarName != "CODEX_AUTH_JSON" || row.NotDelivered != "" {
		t.Fatalf("listing row = %+v", row)
	}
}

// A model API key whose name cannot be folded into a variable takes its
// provider's key variable; an ordinary secret with such a name is still not
// delivered, and the listing says so instead of showing a phantom variable.
func TestGrantSlot_UnfoldableNames(t *testing.T) {
	r := newGSRig(t, "CLAUDE_CODE", "ANTHROPIC")
	acrCredential(t, r.db, r.wsID, r.userID, "gs-key", "Real Claude key", "API_KEY", "ANTHROPIC")
	acrCredential(t, r.db, r.wsID, r.userID, "gs-secret", "my secret", "SECRET", "")
	linkCredToCrew(t, r.db, "gs-key", r.crewID)
	linkCredToCrew(t, r.db, "gs-secret", r.crewID)

	got := r.delivered(t)
	if got["gs-key"] != "ANTHROPIC_API_KEY" {
		t.Fatalf("key delivered as %q, want ANTHROPIC_API_KEY", got["gs-key"])
	}
	if v, ok := got["gs-secret"]; ok {
		t.Fatalf("a secret with no derivable variable was delivered as %q", v)
	}
	rows := r.listing(t)
	if row := listed(t, rows, "gs-key"); row.EnvVarName != "ANTHROPIC_API_KEY" || row.RequestedEnvVarName != "Real Claude key" {
		t.Fatalf("key row = %+v", row)
	}
	if row := listed(t, rows, "gs-secret"); row.NotDelivered == "" {
		t.Fatalf("the listing shows an undelivered secret as delivered: %+v", row)
	}
}

// A name that is already a variable keeps working exactly as before: a login
// granted as CODEX_LOGIN is delivered as CODEX_LOGIN.
func TestGrantSlot_LegalNameIsKept(t *testing.T) {
	r := newGSRig(t, "CODEX_CLI", "OPENAI")
	credID := r.seedCodexLogin(t, "codex", 48*time.Hour)
	execOrFatal(t, r.db, `INSERT INTO agent_credentials (id, agent_id, credential_id, env_var_name) VALUES ('gs-ac', ?, ?, 'CODEX_LOGIN')`, r.agentID, credID)
	if got := r.delivered(t)[credID]; got != "CODEX_LOGIN" {
		t.Fatalf("delivered as %q, want CODEX_LOGIN", got)
	}
}

// `credential assign` names no variable for a login or a model key; the
// server derives it, and still asks for one for any other credential.
func TestGrantSlot_AssignWithoutAVariable(t *testing.T) {
	r := newGSRig(t, "CODEX_CLI", "OPENAI")
	credID := r.seedCodexLogin(t, "Real ChatGPT login", 48*time.Hour)
	acrCredential(t, r.db, r.wsID, r.userID, "gs-key", "Real Claude key", "API_KEY", "ANTHROPIC")
	acrCredential(t, r.db, r.wsID, r.userID, "gs-secret", "deploy secret", "SECRET", "")

	h := NewAgentHandler(r.db, newTestLogger())
	assign := func(credID string) (int, string) {
		req := withWorkspaceUser(httptest.NewRequest("POST", "/api/v1/agents/"+r.agentID+"/credentials",
			strings.NewReader(`{"credential_id":"`+credID+`"}`)), r.userID, r.wsID, "OWNER")
		req.SetPathValue("agentId", r.agentID)
		w := httptest.NewRecorder()
		h.AddCredential(w, req)
		return w.Code, w.Body.String()
	}
	stored := func(credID string) string {
		var v string
		if err := r.db.QueryRow(`SELECT env_var_name FROM agent_credentials WHERE agent_id = ? AND credential_id = ?`, r.agentID, credID).Scan(&v); err != nil {
			t.Fatalf("grant of %s: %v", credID, err)
		}
		return v
	}
	if code, body := assign(credID); code != http.StatusCreated {
		t.Fatalf("login: %d %s", code, body)
	}
	if v := stored(credID); v != "CODEX_AUTH_JSON" {
		t.Fatalf("login stored as %q", v)
	}
	if code, body := assign("gs-key"); code != http.StatusCreated {
		t.Fatalf("key: %d %s", code, body)
	}
	if v := stored("gs-key"); v != "ANTHROPIC_API_KEY" {
		t.Fatalf("key stored as %q", v)
	}
	code, body := assign("gs-secret")
	if code != http.StatusBadRequest || !strings.Contains(body, "env_var_name is required for this credential") {
		t.Fatalf("secret without a variable: %d %s", code, body)
	}
}

// The latest check of a credential's current value decides whether readiness
// calls it rejected: a 401 says so, a later rotation clears it, and a check
// that never reached the provider says nothing.
func TestReadiness_RejectedKey(t *testing.T) {
	r := newGSRig(t, "CLAUDE_CODE", "ANTHROPIC")
	acrCredential(t, r.db, r.wsID, r.userID, "gs-bad", "BAD_KEY", "API_KEY", "ANTHROPIC")
	execOrFatal(t, r.db, `INSERT INTO agent_credentials (id, agent_id, credential_id, env_var_name) VALUES ('gs-ac', ?, 'gs-bad', 'ANTHROPIC_API_KEY')`, r.agentID)
	audit := func(id, event, meta, at string) {
		execOrFatal(t, r.db, `INSERT INTO credential_audit (id, credential_id, workspace_id, event_type, metadata_json, occurred_at)
			VALUES (?, 'gs-bad', ?, ?, ?, ?)`, id, r.wsID, event, meta, at)
	}

	if rd := r.readiness(t); rd.ModelCredential.Rejected != "" {
		t.Fatalf("a never-checked key is reported rejected: %+v", rd.ModelCredential)
	}
	audit("a1", "TEST", `{"supported":true,"valid":false,"status":401,"error":"Invalid API key"}`, "2026-12-21T10:00:00Z")
	rd := r.readiness(t)
	if rd.ModelCredential.State != "ready" || rd.ModelCredential.Rejected != "Invalid API key" || rd.ModelCredential.RejectedAt == "" {
		t.Fatalf("after a 401 check: %+v", rd.ModelCredential)
	}
	audit("a2", "ROTATE", `{}`, "2026-12-21T10:05:00Z")
	if rd := r.readiness(t); rd.ModelCredential.Rejected != "" {
		t.Fatalf("a rotated key is still reported rejected: %+v", rd.ModelCredential)
	}
	audit("a3", "TEST", `{"supported":true,"valid":false,"error":"dial tcp: i/o timeout"}`, "2026-12-21T10:10:00Z")
	if rd := r.readiness(t); rd.ModelCredential.Rejected != "" {
		t.Fatalf("a check that never reached the provider is reported as a rejection: %+v", rd.ModelCredential)
	}
}
