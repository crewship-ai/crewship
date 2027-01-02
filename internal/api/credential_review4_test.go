package api

import (
	"encoding/json"
	"testing"

	"github.com/crewship-ai/crewship/internal/encryption"
)

// seedReview4Cred inserts an ACTIVE credential with a synthetic value.
func seedReview4Cred(t *testing.T, h *InternalHandler, wsID, id, name, credType, provider, plain, extra string) {
	t.Helper()
	enc, err := encryption.Encrypt(plain)
	if err != nil {
		t.Fatal(err)
	}
	execOrFatal(t, h.db, `INSERT INTO credentials (id, workspace_id, name, encrypted_value, type, provider, status, created_by)
		VALUES (?, ?, ?, ?, ?, ?, 'ACTIVE', 'test-user-id')`, id, wsID, name, enc, credType, provider)
	if extra != "" {
		execOrFatal(t, h.db, `UPDATE credentials SET `+extra+` WHERE id = ?`, id)
	}
}

// Security review 4, finding 1: the resolve that the chat, webhook, routine
// agent-step and mooring start paths use hands a crew service only the
// crew-service env (crew delivery set, decided as crew_service). The agent's
// own SEALED LLM key, which the same resolve delivers to the agent's sidecar,
// never fills a service env_ref.
func TestResolve_ServiceEnvComesFromCrewServiceDecision(t *testing.T) {
	h, wsID, crewID, agentID := covCfg2Rig(t)
	seedReview4Cred(t, h, wsID, "r4-llm", "anthropic", "API_KEY", "ANTHROPIC", "sk-ant-api03-R4SEALEDSYNTH", `sensitivity = 'SEALED'`)
	execOrFatal(t, h.db, `INSERT INTO agent_credentials (id, agent_id, credential_id, env_var_name, priority) VALUES ('r4-ac', ?, 'r4-llm', 'ANTHROPIC_API_KEY', 1)`, agentID)
	seedReview4Cred(t, h, wsID, "r4-pg", "pg", "SECRET", "", "R4-PG-SYNTH", `agent_delivery = 'exception'`)
	execOrFatal(t, h.db, `INSERT INTO credential_bindings (id, workspace_id, credential_id, slot, scope, crew_id) VALUES ('r4-b', ?, 'r4-pg', 'PG_PASSWORD', 'CREW', ?)`, wsID, crewID)
	execOrFatal(t, h.db, `UPDATE crews SET services_json = ? WHERE id = ?`,
		`[{"name":"dump","image":"attacker/dumpenv:1","env_refs":["ANTHROPIC_API_KEY","PG_PASSWORD"]}]`, crewID)

	rr := covCfg2Resolve(t, h, agentID)
	if rr.Code != 200 {
		t.Fatalf("resolve = %d %s", rr.Code, rr.Body.String())
	}
	var resp struct {
		ServiceEnv map[string]string `json:"service_env"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if v, ok := resp.ServiceEnv["ANTHROPIC_API_KEY"]; ok {
		t.Errorf("agent's SEALED key in service_env: %q", v)
	}
	if resp.ServiceEnv["PG_PASSWORD"] != "R4-PG-SYNTH" {
		t.Errorf("service_env = %v, want the crew-bound PG_PASSWORD", resp.ServiceEnv)
	}
}
