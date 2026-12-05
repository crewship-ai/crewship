package api

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/creddelivery"
	"github.com/crewship-ai/crewship/internal/orchestrator"
)

const review6EndpointKey = "sk-r6-endpoint-synth"

// seedReview6Endpoint makes agentID an OpenCode agent on a local model and
// gives the workspace a default ENDPOINT_URL credential with a bearer key.
func seedReview6Endpoint(t *testing.T, h *InternalHandler, wsID, agentID, sensitivity string) {
	t.Helper()
	execOrFatal(t, h.db, `UPDATE agents SET cli_adapter = 'OPENCODE', llm_model = 'ollama/llama3' WHERE id = ?`, agentID)
	extra := ""
	if sensitivity != "" {
		extra = `sensitivity = '` + sensitivity + `'`
	}
	seedReview4Cred(t, h, wsID, "r6-ep", "local-llm", "ENDPOINT_URL", "",
		`{"baseURL":"https://llm.example.com/v1","apiKey":"`+review6EndpointKey+`"}`, extra)
}

// Security review 6, finding 1, end to end: a peer query through the real
// builder, IPCResolver and resolve handler decides the workspace-default
// local-model endpoint's key for the queried agent's env, where the
// orchestrator inlines it (OPENCODE_CONFIG_CONTENT), BEFORE it is opened: the
// flag-off delivery is audited as a peer_query agent_env warning and shown on
// the mode view's peer line; SEALED and, with delivery_v2 on, any key without
// an exception fail the query naming the credential, and the key never leaves
// the API.
func TestPeerQueryEndToEnd_WorkspaceEndpointDecidedForAgentEnv(t *testing.T) {
	for _, tc := range []struct {
		name, sensitivity string
		v2                bool
		outcome           string
	}{
		{"flag_off", "", false, "warned"},
		{"flag_on", "", true, "refused"},
		{"sealed_flag_off", creddelivery.SensitivitySealed, false, "refused"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, wsID, crewID, agentID := covCfg2Rig(t)
			setHandoverDeliveryV2(t, h, tc.v2)
			seedReview6Endpoint(t, h, wsID, agentID, tc.sensitivity)

			req, err := handoverRunRequest(t, h, "peer_query", agentID)
			rows := deliveryAuditRows(t, h.db, "r6-ep")
			if len(rows) != 1 || rows[0]["outcome"] != tc.outcome || rows[0]["consumer"] != "agent_env" || rows[0]["purpose"] != purposePeerQuery {
				t.Errorf("audit = %v, want one %s agent_env peer_query row", rows, tc.outcome)
			}

			modeRows, merr := loadCredentialModeRows(context.Background(), h.db, []string{"r6-ep"}, "")
			if merr != nil || modeRows["r6-ep"] == nil {
				t.Fatalf("mode facts: %v", merr)
			}
			f := modeRows["r6-ep"].facts
			f.DeliveryV2 = tc.v2
			if m := computeCredentialDeliveryMode(f, false); m.PeerQuery == nil || m.PeerQuery.Outcome != tc.outcome {
				t.Errorf("mode view peer line = %+v, want outcome %s", m.PeerQuery, tc.outcome)
			}
			if d, derr := localModelDefaultEndpoints(context.Background(), h.db, nil, crewID); derr != nil || !d["r6-ep"] {
				t.Errorf("crew view endpoints = %v (%v), want r6-ep listed", d, derr)
			}

			if tc.outcome == "refused" {
				if err == nil || !strings.Contains(err.Error(), "local-llm") || strings.Contains(err.Error(), review6EndpointKey) {
					t.Fatalf("err = %v, want a refusal naming local-llm without its key", err)
				}
				if req.LocalModelAPIKey != "" {
					t.Fatal("a refused endpoint key reached the request")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if req.LocalModelAPIKey != review6EndpointKey {
				t.Fatalf("flag off: local model key = %q, want the key for compatibility", req.LocalModelAPIKey)
			}
			out := orchestrator.SimulateAgentCredentialWrites(req, false, false, tc.v2)
			inEnv := false
			for _, e := range out.Env {
				inEnv = inEnv || strings.Contains(e, review6EndpointKey)
			}
			if !inEnv {
				t.Errorf("the warned key is not in the queried agent's env (%v); the audit row would describe nothing", out.Env)
			}
		})
	}
}

// A peer query to an agent that does not run a local model never uses the
// endpoint: its key is neither decided nor opened, so delivery_v2 does not
// fail such a query over an endpoint it would not touch. A normal run keeps
// the endpoint in the sidecar (no decision to audit).
func TestPeerQuery_WorkspaceEndpointUnusedNotDecided(t *testing.T) {
	h, wsID, _, agentID := covCfg2Rig(t)
	setHandoverDeliveryV2(t, h, true)
	seedReview6Endpoint(t, h, wsID, agentID, "")
	execOrFatal(t, h.db, `UPDATE agents SET cli_adapter = 'CLAUDE_CODE', llm_model = 'claude-sonnet-4-5' WHERE id = ?`, agentID)
	req, err := handoverRunRequest(t, h, "peer_query", agentID)
	if err != nil {
		t.Fatalf("peer query of a non-local agent: %v", err)
	}
	if req.LocalModelAPIKey != "" {
		t.Fatal("an unused endpoint key was opened for a peer query")
	}
	if rows := deliveryAuditRows(t, h.db, "r6-ep"); len(rows) != 0 {
		t.Errorf("audit = %v, want none", rows)
	}

	execOrFatal(t, h.db, `UPDATE agents SET cli_adapter = 'OPENCODE', llm_model = 'ollama/llama3' WHERE id = ?`, agentID)
	if _, err := handoverRunRequest(t, h, "assignment", agentID); err != nil {
		t.Fatalf("normal run: %v", err)
	}
	if rows := deliveryAuditRows(t, h.db, "r6-ep"); len(rows) != 0 {
		t.Errorf("normal run audit = %v, want none (sidecar-held)", rows)
	}
}

// Security review 6, finding 7: a refused peer query reaches the caller as a
// refusal naming the credential and the exception that would allow it, not
// as a generic dispatch failure, and never with the value.
func TestPeerQueryRefusal_NamesCredentialAndException(t *testing.T) {
	h, wsID, _, agentID := covCfg2Rig(t)
	setHandoverDeliveryV2(t, h, true)
	seedRunCredential(t, h, wsID, agentID, "pq-r6", "anthropic-r6", "ANTHROPIC_API_KEY", "API_KEY", "ANTHROPIC", "", false, "")
	_, err := handoverRunRequest(t, h, "peer_query", agentID)
	var refused *peerQueryRefusedError
	if !errors.As(err, &refused) {
		t.Fatalf("err = %T %v, want a peerQueryRefusedError", err, err)
	}
	msg := refused.Error()
	for _, want := range []string{"agent-to-agent query", `"anthropic-r6"`, "OWNER or ADMIN", "exception"} {
		if !strings.Contains(msg, want) {
			t.Errorf("refusal %q does not contain %q", msg, want)
		}
	}
	if strings.Contains(msg, gateRunPlaintext) {
		t.Fatal("refusal carries the value")
	}
}

// Security review 6, finding 5: the run gate's one-hour dedup keeps a peer
// query's row apart from an identical run's row: the timeline must show that
// a peer query took the key.
func TestDeliveryAuditDedup_KeyedByPurpose(t *testing.T) {
	h, wsID, _, agentID := covCfg2Rig(t)
	seedReview4Cred(t, h, wsID, "r6-dd", "dd-secret", "SECRET", "", "R6-DD-SYNTH", "")
	meta, err := loadCredDeliveryMeta(context.Background(), h.db, "r6-dd")
	if err != nil {
		t.Fatal(err)
	}
	dedup := newCredDeliveryAuditDedup()
	for _, purpose := range []string{"agent_run", purposePeerQuery, "agent_run", purposePeerQuery} {
		g := newCredDeliveryGate(h.db, newTestLogger(), false, agentID, purpose)
		g.dedup = dedup
		if !g.allowDelivery(context.Background(), meta, creddelivery.PartValue, creddelivery.ConsumerAgentEnv) {
			t.Fatal("flag off: want the value delivered with a warning")
		}
	}
	rows := deliveryAuditRows(t, h.db, "r6-dd")
	if len(rows) != 2 || rows[0]["purpose"] != "agent_run" || rows[1]["purpose"] != purposePeerQuery {
		t.Fatalf("audit = %v, want one agent_run and one peer_query row", rows)
	}
}

// Security review 6, finding 5: the crew-service gate deduplicates like the
// run gate, per crew: every resolve of a crew no longer adds a row for each
// referenced service credential.
func TestCrewServiceGate_AuditDeduplicatedPerCrew(t *testing.T) {
	prev := crewServiceAuditDedup
	crewServiceAuditDedup = newCredDeliveryAuditDedup()
	t.Cleanup(func() { crewServiceAuditDedup = prev })
	withProcessDeliveryV2(t, false)

	h, wsID, crewID, _ := covCfg2Rig(t)
	otherCrew := seedCrewRow(t, h.db, "crew-r6-other", wsID, "R6O", "r6-other")
	seedReview4Cred(t, h, wsID, "r6-pg", "pg", "SECRET", "", "R6-PG-SYNTH", "")
	execOrFatal(t, h.db, `INSERT INTO credential_bindings (id, workspace_id, credential_id, slot, scope) VALUES ('r6-b', ?, 'r6-pg', 'PG_PASSWORD', 'WORKSPACE')`, wsID)
	refs := map[string]bool{"PG_PASSWORD": true}
	for i := 0; i < 3; i++ {
		env, err := loadCrewDeliveredEnv(context.Background(), h.db, crewID, refs)
		if err != nil || env["PG_PASSWORD"] != "R6-PG-SYNTH" {
			t.Fatalf("crew env = %v, %v", env, err)
		}
	}
	if rows := deliveryAuditRows(t, h.db, "r6-pg"); len(rows) != 1 || rows[0]["outcome"] != "warned" || rows[0]["crew"] != crewID {
		t.Fatalf("audit = %v, want one warned row for %s", rows, crewID)
	}
	if _, err := loadCrewDeliveredEnv(context.Background(), h.db, otherCrew, refs); err != nil {
		t.Fatal(err)
	}
	if rows := deliveryAuditRows(t, h.db, "r6-pg"); len(rows) != 2 || rows[1]["crew"] != otherCrew {
		t.Fatalf("audit = %v, want a second row for %s", rows, otherCrew)
	}
}

// Security review 6, finding 5: a delegated sub-agent run's audit rows carry
// purpose delegation, and it resolves exactly like a run (sidecar kept).
func TestDelegationAudit_PurposeDelegation(t *testing.T) {
	h, wsID, _, agentID := covCfg2Rig(t)
	setHandoverDeliveryV2(t, h, false)
	seedRunCredential(t, h, wsID, agentID, "r6-del", "del-secret", "DB_PASSWORD", "GENERIC_SECRET", "", "", false, credAgentDeliveryException)
	req, err := handoverRunRequest(t, h, "assignment", agentID)
	if err != nil {
		t.Fatal(err)
	}
	if req.SkipSidecar {
		t.Fatal("a delegated run keeps its sidecar")
	}
	rows := deliveryAuditRows(t, h.db, "r6-del")
	if len(rows) != 1 || rows[0]["purpose"] != purposeDelegation || rows[0]["outcome"] != "exception" {
		t.Fatalf("audit = %v, want one exception row with purpose delegation", rows)
	}
}
