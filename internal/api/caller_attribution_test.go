package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/auth/internaltoken"
	"github.com/crewship-ai/crewship/internal/pipeline"
)

// An agent can name a person in a header. The schedule it then makes
// stays the agent's: no person is recorded for it anywhere.
func TestAgentCannotActInAPersonsName(t *testing.T) {
	rig := newCrewBoundaryRig(t)
	router, err := NewRouter(rig.db, "this-is-a-32-char-test-secret-pad", newTestLogger(),
		WithInternalToken(fenceInternalToken), WithOutputBasePath(storageDir(t)), WithStoragePath(storageDir(t)))
	if err != nil {
		t.Fatal(err)
	}
	router.PipelinesHandler.SetScheduleStore(pipeline.NewScheduleStore(rig.db))
	execOrFatal(t, rig.db, `UPDATE crews SET autonomy_level='full'`)
	var owner string
	if err := rig.db.QueryRow(`SELECT user_id FROM workspace_members LIMIT 1`).Scan(&owner); err != nil {
		t.Fatal(err)
	}
	execOrFatal(t, rig.db, `INSERT INTO pipelines (id, workspace_id, slug, name, dsl_version, definition_json, definition_hash, author_crew_id, authored_via, status, created_at, updated_at)
		VALUES ('routine', ?, 'routine', 'Routine', '1.0', '{"dsl_version":"1.0","name":"routine","steps":[{"id":"t","type":"transform","transform":{"input":"\"x\"","expression":"."}}]}', 'h', 'crew-b', 'agent_tool_call', 'active', datetime('now'), datetime('now'))`, rig.ws)

	for _, person := range []string{owner, ""} {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/internal/routines/schedules?workspace_id="+rig.ws+"&crew_id=crew-b",
			strings.NewReader(`{"name":"Nightly","target_pipeline_slug":"routine","cron_expr":"0 3 * * *","timezone":"UTC"}`))
		req.RemoteAddr = "172.18.0.5:40000"
		req.Header.Set("X-Internal-Token", internaltoken.DeriveCrewToken(fenceInternalToken, rig.ws, "crew-b"))
		req.Header.Set("X-Crewship-Run-Token", rig.runToken("crew-b", "agent-b", "run-b"))
		want := http.StatusCreated
		if person != "" {
			req.Header.Set("X-Caller-User-Id", person)
			want = http.StatusForbidden
		}
		rr := httptest.NewRecorder()
		router.ServeHTTP(rr, req)
		if rr.Code != want {
			t.Fatalf("schedule naming %q: %d %s", person, rr.Code, fenceTrim(rr.Body.String()))
		}
	}
	time.Sleep(150 * time.Millisecond) // asynchronous journal writes
	for _, q := range []string{
		`SELECT COUNT(*) FROM audit_logs WHERE user_id=?`,
		`SELECT COUNT(*) FROM pipeline_schedules WHERE creator_user_id=?`,
		`SELECT COUNT(*) FROM journal_entries WHERE actor_type='user' AND actor_id=?`,
	} {
		var n int
		if err := rig.db.QueryRow(q, owner).Scan(&n); err != nil {
			t.Errorf("%s: %v", q, err)
		} else if n != 0 {
			t.Errorf("recorded for the person %d times: %s", n, q)
		}
	}
}
