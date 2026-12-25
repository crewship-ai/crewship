package api

import (
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

// An agent's restricted execution profile is read by whoever may edit it.
func TestGetAgentRestrictedExecutionRoute(t *testing.T) {
	f := newInstanceFixture(t) // boss: OWNER of ws-old; carol: OWNER of ws-new
	carol := mintTokenFor(t, f.db, "carol", "restrictedcarol000000000000")
	seedInstanceUser(t, f.db, "mem", "mem@ex.com", "ws-old", "MEMBER")
	seedInstanceUser(t, f.db, "man", "man@ex.com", "ws-old", "MANAGER")
	seedInstanceUser(t, f.db, "maker", "maker@ex.com", "ws-old", "MANAGER")
	member := mintTokenFor(t, f.db, "mem", "restrictedmember00000000000")
	manager := mintTokenFor(t, f.db, "man", "restrictedmanager0000000000")
	maker := mintTokenFor(t, f.db, "maker", "restrictedmaker000000000000")
	seedCrewRow(t, f.db, "crew-old", "ws-old", "Old", "old")
	seedAgentRow(t, f.db, "agent-old", "ws-old", "crew-old", "Alex", "alex", "AGENT")
	mustExec(t, f.db, `UPDATE agents SET created_by_user_id='maker', restricted_execution_profile='responses_text' WHERE id='agent-old'`)
	const path = "/api/v1/agents/agent-old/restricted-execution?workspace_id="

	wantCode(t, f.do(member, http.MethodGet, path+"ws-old", ""), http.StatusForbidden, "read as MEMBER")
	wantCode(t, f.do(manager, http.MethodGet, path+"ws-old", ""), http.StatusForbidden, "read as a MANAGER who may not edit the agent")
	wantCode(t, f.do(carol, http.MethodGet, path+"ws-old", ""), http.StatusForbidden, "read as an outsider of the workspace")
	wantCode(t, f.do(carol, http.MethodGet, path+"ws-new", ""), http.StatusNotFound, "read through another workspace")
	for name, token := range map[string]string{"OWNER": f.boss, "the MANAGER who made the agent": maker} {
		w := f.do(token, http.MethodGet, path+"ws-old", "")
		wantCode(t, w, http.StatusOK, "read as "+name)
		if got := decodeAs[restrictedAgentProfileResponse](t, w.Body.Bytes()); got.Profile != "responses_text" {
			t.Fatalf("profile read as %s = %+v", name, got)
		}
	}
}

// A crew's service states name every declared service and the state of the
// ones that run, without their configuration.
func TestCrewServiceStatesRoute(t *testing.T) {
	f := newInstanceFixture(t)
	carol := mintTokenFor(t, f.db, "carol", "servicestatescarol000000000")
	seedCrewWithServices(t, f.db, "crew-run", "ws-old", "running")
	seedCrewWithServices(t, f.db, "crew-idle", "ws-old", "idle")
	mustExec(t, f.db, `INSERT INTO service_runtime_intents(id,crew_id,service_name,desired_state,observed_state,version,last_error,updated_at) VALUES('intent-1','crew-run','redis','running','failed',4,'no image','2026-10-01T00:00:00Z')`)
	path := func(crew, ws string) string {
		return "/api/v1/crews/" + crew + "/service-states?workspace_id=" + ws
	}

	wantCode(t, f.do(carol, http.MethodGet, path("crew-run", "ws-old"), ""), http.StatusForbidden, "read as an outsider of the workspace")
	wantCode(t, f.do(carol, http.MethodGet, path("crew-run", "ws-new"), ""), http.StatusNotFound, "read through another workspace")
	for crew, want := range map[string]map[string]any{
		"crew-run":  {"name": "redis", "id": "intent-1", "desired_state": "running", "observed_state": "failed", "version": json.Number("4"), "last_error": "no image"},
		"crew-idle": {"name": "redis", "desired_state": "on_demand", "observed_state": "unmanaged", "version": json.Number("0")},
	} {
		w := f.do(f.boss, http.MethodGet, path(crew, "ws-old"), "")
		wantCode(t, w, http.StatusOK, "read "+crew)
		// Compare the wire keys independently of the handler's response type.
		var got struct {
			Services  []map[string]any `json:"services"`
			Supported *bool            `json:"supported"`
		}
		dec := json.NewDecoder(strings.NewReader(w.Body.String()))
		dec.UseNumber()
		dec.DisallowUnknownFields()
		if err := dec.Decode(&got); err != nil {
			t.Fatalf("%s: unexpected service state payload: %v", crew, err)
		}
		if len(got.Services) != 1 || got.Supported == nil || *got.Supported {
			t.Fatalf("%s: unexpected service count or runtime support", crew)
		}
		for field := range got.Services[0] {
			if _, ok := want[field]; !ok {
				t.Fatalf("%s: unexpected service field %q", crew, field)
			}
		}
		if !reflect.DeepEqual(got.Services[0], want) {
			t.Fatalf("%s: service state differs from the declared or observed state", crew)
		}
	}
}
