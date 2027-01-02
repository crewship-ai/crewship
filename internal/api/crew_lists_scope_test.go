package api

import (
	"net/http"
	"strings"
	"testing"
)

func TestCrewListsStayWithinTheCrewItsLinksAndTheAgent(t *testing.T) {
	rig := newCrewBoundaryRig(t)
	execOrFatal(t, rig.db, `INSERT INTO crews(id,workspace_id,name,slug) VALUES('crew-c',?,'Crew c','crew-c'),('crew-d',?,'Crew d','crew-d')`, rig.ws, rig.ws)
	execOrFatal(t, rig.db, `INSERT INTO crew_connections(id,workspace_id,from_crew_id,to_crew_id,direction,status) VALUES('b-c',?,'crew-b','crew-c','unidirectional','active'),('a-b',?,'crew-a','crew-b','bidirectional','inactive')`, rig.ws, rig.ws)
	execOrFatal(t, rig.db, `INSERT INTO agents(id,workspace_id,crew_id,name,slug) VALUES('agent-b2',?,'crew-b','Second','agent-b2')`, rig.ws)
	for _, c := range []string{"own", "other", "expired", "bound", "workspace"} {
		execOrFatal(t, rig.db, `INSERT INTO credentials(id,workspace_id,name,type,provider,encrypted_value,status,scope,account_label,account_email,created_by,created_at)
			SELECT ?,?,?,'API_KEY','ANTHROPIC','enc','ACTIVE',?,'LABEL-9921','mail-9921@example.com',user_id,datetime('now') FROM workspace_members LIMIT 1`, "cred-"+c, rig.ws, "NAME_"+c, map[bool]string{true: "WORKSPACE", false: "CREW"}[c == "workspace"])
	}
	execOrFatal(t, rig.db, `INSERT INTO agent_credentials(id,agent_id,credential_id,env_var_name,priority,expires_at,created_at) VALUES('g1','agent-b','cred-own','A',0,NULL,datetime('now')),('g2','agent-b2','cred-other','B',0,NULL,datetime('now')),('g3','agent-b','cred-expired','C',0,'2020-01-01T00:00:00Z',datetime('now'))`)
	execOrFatal(t, rig.db, `INSERT INTO credential_bindings(id,workspace_id,slot,credential_id,scope,agent_id,created_at) VALUES('bind',?,'SLOT','cred-bound','AGENT','agent-b',datetime('now'))`, rig.ws)

	has := func(what, proof, path string, want, not []string) {
		t.Helper()
		rr := rig.callAs("crew-b", proof, http.MethodGet, path, "application/json", "")
		if rr.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", what, rr.Code, rr.Body)
		}
		for _, w := range want {
			if !strings.Contains(rr.Body.String(), w) {
				t.Errorf("%s misses %s: %s", what, w, fenceTrim(rr.Body.String()))
			}
		}
		for _, n := range not {
			if strings.Contains(rr.Body.String(), n) {
				t.Errorf("%s names %s: %s", what, n, fenceTrim(rr.Body.String()))
			}
		}
	}
	agent := rig.runToken("crew-b", "agent-b", "run-b")
	has("crews", agent, "/api/v1/internal/crews", []string{"crew-b", "crew-c"}, []string{"crew-a", "crew-d"})
	// A script of a routine has no agent.
	has("telemetry of a script", "", "/api/v1/internal/crews/telemetry", []string{`"slug":"crew-b"`}, []string{"crew-a", "crew-c", "crew-d"})
	has("telemetry of an agent", agent, "/api/v1/internal/crews/telemetry", []string{`"slug":"crew-b"`}, []string{"crew-a", "crew-c", "crew-d"})
	has("credentials of the agent", agent, "/api/v1/internal/credentials", []string{"NAME_own", "NAME_bound", `"id":"credential-b"`}, []string{"NAME_other", "NAME_expired", "NAME_workspace", "LABEL-9921", "mail-9921"})
	// The sidecar drops every key that is missing here, so its own question has
	// to keep the whole crew.
	has("cleanup", "", "/api/v1/internal/credentials", []string{"NAME_own", "NAME_bound", "NAME_other", "NAME_workspace"}, []string{"NAME_expired", "LABEL-9921", "mail-9921"})
}
