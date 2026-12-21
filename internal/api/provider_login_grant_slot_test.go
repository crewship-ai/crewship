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

// A credential whose crew-link name cannot be folded into a variable is not
// delivered, a model API key included: giving "Real Claude key" its
// provider's variable would hand it to every agent of the crew, one paid by a
// subscription login too. The listing says so instead of showing a phantom
// variable.
func TestGrantSlot_UnfoldableNames(t *testing.T) {
	r := newGSRig(t, "CLAUDE_CODE", "ANTHROPIC")
	acrCredential(t, r.db, r.wsID, r.userID, "gs-key", "Real Claude key", "API_KEY", "ANTHROPIC")
	acrCredential(t, r.db, r.wsID, r.userID, "gs-secret", "my secret", "SECRET", "")
	linkCredToCrew(t, r.db, "gs-key", r.crewID)
	linkCredToCrew(t, r.db, "gs-secret", r.crewID)

	got := r.delivered(t)
	for _, id := range []string{"gs-key", "gs-secret"} {
		if v, ok := got[id]; ok {
			t.Fatalf("%s with no variable of its own was delivered as %q", id, v)
		}
	}
	rows := r.listing(t)
	for _, id := range []string{"gs-key", "gs-secret"} {
		if row := listed(t, rows, id); row.NotDelivered == "" {
			t.Fatalf("the listing shows an undelivered credential as delivered: %+v", row)
		}
	}
}

// An agent paid by a subscription login does not also receive a crew-linked
// API key of the same provider whose name is not a variable, and readiness
// names the login as the payer.
func TestGrantSlot_SubscriptionLoginIsNotJoinedByACrewKey(t *testing.T) {
	r := newGSRig(t, "CODEX_CLI", "OPENAI")
	loginID := r.seedCodexLogin(t, "Real ChatGPT login", 48*time.Hour)
	linkCredToCrew(t, r.db, loginID, r.crewID)
	acrCredential(t, r.db, r.wsID, r.userID, "gs-oai-key", "OpenAI team key", "API_KEY", "OPENAI")
	linkCredToCrew(t, r.db, "gs-oai-key", r.crewID)

	got := r.delivered(t)
	if got[loginID] != "CODEX_AUTH_JSON" {
		t.Fatalf("login delivered as %q", got[loginID])
	}
	if v, ok := got["gs-oai-key"]; ok {
		t.Fatalf("the crew's API key reached a subscription agent as %q", v)
	}
	if rd := r.readiness(t); rd.ModelCredential.CredentialID != loginID {
		t.Fatalf("readiness payer = %+v, want the login", rd.ModelCredential)
	}
}

// Two grants of the same login kind competing for one slot: the listing
// reports the one delivery delivers (lower priority value first), and an
// inactive grant takes no slot from an active one.
func TestGrantSlot_ListingFollowsDeliveryOrderAndFilters(t *testing.T) {
	r := newGSRig(t, "CODEX_CLI", "OPENAI")
	first := r.seedCodexLogin(t, "login one", 48*time.Hour)
	second := r.seedCodexLogin(t, "login two", 48*time.Hour)
	execOrFatal(t, r.db, `INSERT INTO agent_credentials (id, agent_id, credential_id, env_var_name, priority) VALUES ('gs-a1', ?, ?, '.codex/auth.json', 5)`, r.agentID, second)
	execOrFatal(t, r.db, `INSERT INTO agent_credentials (id, agent_id, credential_id, env_var_name, priority) VALUES ('gs-a2', ?, ?, '.codex/auth.json', 1)`, r.agentID, first)

	got := r.delivered(t)
	if got[first] != "CODEX_AUTH_JSON" || got[second] != "" {
		t.Fatalf("delivery = %v, want the priority-1 grant on the slot", got)
	}
	rows := r.listing(t)
	if row := listed(t, rows, first); row.EnvVarName != "CODEX_AUTH_JSON" || row.NotDelivered != "" {
		t.Fatalf("priority-1 row = %+v", row)
	}
	if row := listed(t, rows, second); row.NotDelivered == "" {
		t.Fatalf("priority-5 row shown as delivered: %+v", row)
	}

	// The winning login is revoked: it leaves the slot to the other one,
	// and the listing says the revoked one is not delivered.
	execOrFatal(t, r.db, `UPDATE credentials SET status = 'REVOKED' WHERE id = ?`, first)
	got = r.delivered(t)
	if got[second] != "CODEX_AUTH_JSON" {
		t.Fatalf("after revoking: delivery = %v", got)
	}
	rows = r.listing(t)
	if row := listed(t, rows, first); row.NotDelivered == "" {
		t.Fatalf("a revoked login is listed as delivered: %+v", row)
	}
	if row := listed(t, rows, second); row.EnvVarName != "CODEX_AUTH_JSON" || row.NotDelivered != "" {
		t.Fatalf("the active login lost its slot in the listing: %+v", row)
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

// The latest check of a credential's CURRENT value decides whether readiness
// calls it rejected: a 401 says so; any new value (a rotation, a login
// refresh, a write-back) clears it; a check that never reached the provider,
// or one recorded without the value fingerprint, says nothing.
func TestReadiness_RejectedKey(t *testing.T) {
	r := newGSRig(t, "CLAUDE_CODE", "ANTHROPIC")
	acrCredential(t, r.db, r.wsID, r.userID, "gs-bad", "BAD_KEY", "API_KEY", "ANTHROPIC")
	execOrFatal(t, r.db, `INSERT INTO agent_credentials (id, agent_id, credential_id, env_var_name) VALUES ('gs-ac', ?, 'gs-bad', 'ANTHROPIC_API_KEY')`, r.agentID)
	version := func() string {
		var enc string
		if err := r.db.QueryRow(`SELECT encrypted_value FROM credentials WHERE id = 'gs-bad'`).Scan(&enc); err != nil {
			t.Fatal(err)
		}
		return credentialValueVersion(enc)
	}
	audit := func(id, meta, at string) {
		execOrFatal(t, r.db, `INSERT INTO credential_audit (id, credential_id, workspace_id, event_type, metadata_json, occurred_at)
			VALUES (?, 'gs-bad', ?, 'TEST', ?, ?)`, id, r.wsID, meta, at)
	}

	if rd := r.readiness(t); rd.ModelCredential.Rejected != "" {
		t.Fatalf("a never-checked key is reported rejected: %+v", rd.ModelCredential)
	}
	audit("a0", `{"supported":true,"valid":false,"status":401,"error":"Invalid API key"}`, "2026-12-21T09:00:00Z")
	if rd := r.readiness(t); rd.ModelCredential.Rejected != "" {
		t.Fatalf("a check without the value fingerprint is trusted: %+v", rd.ModelCredential)
	}
	audit("a1", `{"supported":true,"valid":false,"status":401,"error":"Invalid API key","value_version":"`+version()+`"}`, "2026-12-21T10:00:00Z")
	rd := r.readiness(t)
	if rd.ModelCredential.State != "ready" || rd.ModelCredential.Rejected != "Invalid API key" || rd.ModelCredential.RejectedAt == "" {
		t.Fatalf("after a 401 check: %+v", rd.ModelCredential)
	}
	// A new value written by any path (here as a refresh or write-back would,
	// with no audit event of its own) is not the value that was refused.
	seedCredentialEnc(t, r.db, r.wsID, r.userID, "gs-tmp", "TMP", "a-new-value")
	execOrFatal(t, r.db, `UPDATE credentials SET encrypted_value = (SELECT encrypted_value FROM credentials WHERE id = 'gs-tmp') WHERE id = 'gs-bad'`)
	if rd := r.readiness(t); rd.ModelCredential.Rejected != "" {
		t.Fatalf("a replaced value is still reported rejected: %+v", rd.ModelCredential)
	}
	audit("a3", `{"supported":true,"valid":false,"error":"dial tcp: i/o timeout","value_version":"`+version()+`"}`, "2026-12-21T10:10:00Z")
	if rd := r.readiness(t); rd.ModelCredential.Rejected != "" {
		t.Fatalf("a check that never reached the provider is reported as a rejection: %+v", rd.ModelCredential)
	}
}
