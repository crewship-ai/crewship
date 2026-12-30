package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/auth/internaltoken"
	"github.com/crewship-ai/crewship/internal/pipeline"
)

type scheduledSaveRunner struct{ calls atomic.Int32 }

func (r *scheduledSaveRunner) RunStep(context.Context, pipeline.AgentStepRequest) (pipeline.AgentStepResult, error) {
	r.calls.Add(1)
	return pipeline.AgentStepResult{}, errors.New("unexpected step during save")
}

// Record committed writes, including an update that happens to leave a row
// unchanged. Authentication can still maintain its own request metadata.
func watchRoutineWrites(t *testing.T, db *sql.DB) {
	t.Helper()
	mustExec(t, db, `CREATE TABLE observed_routine_writes (operation TEXT)`)
	for _, table := range []string{"pipelines", "pipeline_versions", "pipeline_schedules", "routine_version_approvals", "pipeline_runs", "assignments", "inbox_items"} {
		for _, op := range []string{"INSERT", "UPDATE", "DELETE"} {
			mustExec(t, db, fmt.Sprintf(`CREATE TRIGGER observe_%[1]s_%[2]s AFTER %[2]s ON %[1]s BEGIN
    INSERT INTO observed_routine_writes VALUES ('%[2]s %[1]s'); END`, table, op))
		}
	}
}

func TestStrictScheduleActingAgentRoutes(t *testing.T) {
	for _, role := range []string{"agent", "OWNER", "ADMIN"} {
		t.Run(role, func(t *testing.T) {
			r := newAgentScheduleRig(t, "strict")
			for _, id := range []string{"first", "second"} {
				seedAgentRow(t, r.db, id, r.ws, r.crew, id, id, "AGENT")
			}
			mustExec(t, r.db, `UPDATE pipelines SET author_agent_id='first' WHERE id=?`, r.r)
			schedule := r.personPlans(t, true)
			mustExec(t, r.db, `UPDATE pipeline_schedules SET target_pipeline_version=1 WHERE id=?`, schedule)
			const internal = "test-internal-scheduled-save"
			router, err := NewRouter(r.db, "this-is-a-32-char-test-secret-pad", newTestLogger(), WithInternalToken(internal))
			if err != nil {
				t.Fatal(err)
			}
			runner := &scheduledSaveRunner{}
			router.PipelinesHandler.SetRunner(runner)
			router.PipelinesHandler.SetSaveTokenSecret([]byte(testSaveTokenSecret1371))
			var req *http.Request
			user := r.user
			if role == "agent" {
				body := strings.TrimSuffix(internalSaveBody(t, r.ws, "plain", r.crew, plainRecipe), "}") + `,"author_agent_id":"second"}`
				req = httptest.NewRequest(http.MethodPost, "/api/v1/internal/pipelines/save", strings.NewReader(body))
				req.RemoteAddr = "127.0.0.1:2345"
				req.Header.Set("X-Internal-Token", internaltoken.DeriveCrewToken(internal, r.ws, r.crew))
				watchRoutineWrites(t, r.db)
			} else {
				if role == "ADMIN" {
					user = "admin"
					seedInstanceUser(t, r.db, user, "admin@example.com", r.ws, role)
				}
				proof := signSaveToken([]byte(testSaveTokenSecret1371), r.ws, definitionHashHex([]byte(plainRecipe)), user, time.Now())
				body, err := json.Marshal(userSaveRequest{Slug: "plain", Name: "plain", Definition: json.RawMessage(plainRecipe), AuthorCrewID: r.crew, AuthorAgentID: "second", SaveToken: proof})
				if err != nil {
					t.Fatal(err)
				}
				req = httptest.NewRequest(http.MethodPost, "/api/v1/workspaces/"+r.ws+"/pipelines/save", strings.NewReader(string(body)))
				req.Header.Set("Authorization", "Bearer "+mintTokenFor(t, r.db, user, "scheduledsave00000000000000"))
			}
			req.Header.Set("Content-Type", "application/json")
			rr := httptest.NewRecorder()
			router.ServeHTTP(rr, req)
			if runner.calls.Load() != 0 {
				t.Fatal("save dispatched an agent step")
			}
			var runs int
			mustScan(t, r.db, &runs, `SELECT count(*) FROM pipeline_runs`)
			if runs != 0 {
				t.Fatalf("save started %d runs", runs)
			}
			p, err := r.h.store.GetByID(t.Context(), r.r)
			if err != nil {
				t.Fatal(err)
			}
			var pin int
			mustScan(t, r.db, &pin, `SELECT target_pipeline_version FROM pipeline_schedules WHERE id=? AND target_pipeline_id=? AND enabled=1 AND deleted_at IS NULL`, schedule, r.r)
			if pin != 1 || p.AuthorCrewID != r.crew || p.DefinitionHash != definitionHashHex([]byte(plainRecipe)) {
				t.Fatal("save changed the schedule, crew or recipe")
			}
			if role == "agent" {
				var refusal struct {
					Code string `json:"code"`
				}
				if rr.Code != http.StatusConflict || json.Unmarshal(rr.Body.Bytes(), &refusal) != nil || refusal.Code != "routine_needs_review" {
					t.Fatalf("agent save: HTTP %d, code %q", rr.Code, refusal.Code)
				}
				var writes string
				mustScan(t, r.db, &writes, `SELECT COALESCE(group_concat(operation),'') FROM observed_routine_writes`)
				if writes != "" || p.AuthorAgentID != "first" {
					t.Fatalf("refused save changed routine state: %s", writes)
				}
				return
			}
			if rr.Code != http.StatusCreated || p.AuthorAgentID != "second" || p.AuthorUserID != user || p.AuthoredVia != pipeline.AuthoredViaUser {
				t.Fatalf("%s save: HTTP %d, acting agent %q, author %q via %q", role, rr.Code, p.AuthorAgentID, p.AuthorUserID, p.AuthoredVia)
			}
		})
	}
}

// SoftDelete leaves schedules that use the deleted routine as a wake probe.
// A concurrent agent save of identical text must not bring the probe back.
func TestStrictScheduleDeleteBetweenLookupAndSave(t *testing.T) {
	r := newAgentScheduleRig(t, "strict")
	schedule := r.personPlans(t, true)
	for i := range 50 {
		probe := r.personSaves(t, "probe", r.crew, plainRecipe)
		mustExec(t, r.db, `UPDATE pipeline_schedules SET wake_pipeline_id=? WHERE id=?`, probe.ID, schedule)
		before := r.rows(t)
		lookup := &reviewQueryHook{match: "SELECT id, created_at, deleted_at FROM pipelines", nth: 1, run: func() {}}
		// The writer uses a separate pool on the same file. Hold its first BEGIN
		// until the concurrent delete on the original connection has committed.
		connector := &privateMetadataBeginConnector{inner: &reviewHookConnector{
			inner: r.db.Driver(), dsn: reviewDBPath(t, r.db) + "?_pragma=busy_timeout(1000)&_pragma=foreign_keys(ON)&_txlock=immediate", hook: lookup,
		}}
		deleted := false
		connector.before = func() {
			if !lookup.didFire() {
				t.Fatal("writer began before the slug lookup")
			}
			done := make(chan error, 1)
			go func() { done <- r.h.store.SoftDelete(t.Context(), probe.ID) }()
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			deleted = true
		}
		writer := sql.OpenDB(connector)
		now := time.Now().UTC()
		_, err := pipeline.NewStore(writer).Save(t.Context(), pipeline.SaveInput{
			WorkspaceID: r.ws, Slug: "probe", Name: "probe", DefinitionJSON: plainRecipe, OwnerCrewID: &r.crew,
			Author:        pipeline.AuthorMeta{CrewID: r.crew, Via: pipeline.AuthoredViaAgent},
			LastTestRunAt: &now, LastTestRunPassed: true, Agent: &pipeline.ScheduleAgent{Crew: r.crew, Caller: r.crew},
		})
		writer.Close()
		if !deleted || !errors.Is(err, pipeline.ErrRoutinePlanned) {
			t.Fatalf("iteration %d: delete committed=%t, save error=%v", i, deleted, err)
		}
		var gone bool
		mustScan(t, r.db, &gone, `SELECT deleted_at IS NOT NULL FROM pipelines WHERE id=?`, probe.ID)
		if !gone || r.rows(t) != before {
			t.Fatalf("iteration %d: probe restored or schedule changed", i)
		}
	}
}
