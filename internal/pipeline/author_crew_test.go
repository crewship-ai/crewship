package pipeline

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// A routine stored before a save checked its author crew, or restored from a
// backup, must not do anything in a crew of another workspace.
func TestStoredRoutineOfAnotherWorkspacesCrewDoesNotRun(t *testing.T) {
	store, resolver, cleanup := openExecutorTestDB(t)
	defer cleanup()
	if _, err := store.db.Exec(`INSERT INTO crews (id, workspace_id) VALUES ('crew_x', 'ws_other')`); err != nil {
		t.Fatal(err)
	}
	const (
		script = `{"dsl_version":"1.0","name":"s","steps":[{"id":"s","type":"script","script":{"path":"scripts/x.sh"}}]}`
		file   = `{"dsl_version":"1.0","name":"f","steps":[{"id":"f","type":"transform","transform":{"input":"{\"artifacts\":[{\"kind\":\"file\",\"path\":\"/crew/shared/plan.txt\"}]}","expression":"."}}]}`
		calls  = `{"dsl_version":"1.0","name":"c","steps":[{"id":"c","type":"call_pipeline","pipeline_slug":"SLUG"}]}`
	)
	foreignScript := fakePipeline(t, "foreign-script", script, "crew_x", "", store)
	foreignFile := fakePipeline(t, "foreign-file", file, "crew_x", "", store)
	callsForeign := fakePipeline(t, "calls-foreign", strings.Replace(calls, "SLUG", "foreign-script", 1), "crew_a", "", store)
	ownScript := fakePipeline(t, "own-script", script, "crew_a", "", store)
	callsOwn := fakePipeline(t, "calls-own", strings.Replace(calls, "SLUG", "own-script", 1), "crew_a", "", store)

	run := func(p *Pipeline) (*RunResult, *fakeScriptRunner, error) {
		runner := &fakeScriptRunner{result: ScriptRunResult{Stdout: "ran"}}
		res, err := NewExecutor(store, resolver, nil, nil).WithScriptRunner(runner).Run(context.Background(), RunInput{PipelineID: p.ID, WorkspaceID: "ws_test", Mode: ModeRun})
		return res, runner, err
	}
	for _, p := range []*Pipeline{foreignScript, foreignFile} {
		_, runner, err := run(p)
		if !errors.Is(err, ErrAuthorCrewUnknown) || runner.last.Path != "" {
			t.Errorf("%s: err = %v, script %q", p.Slug, err, runner.last.Path)
		}
	}
	res, runner, err := run(callsForeign)
	if err != nil || res.Status == "COMPLETED" || !strings.Contains(res.ErrorMessage, ErrAuthorCrewUnknown.Error()) || runner.last.Path != "" {
		t.Errorf("called: res = %+v, err = %v, script %q", res, err, runner.last.Path)
	}
	for _, p := range []*Pipeline{ownScript, callsOwn} {
		if res, runner, err := run(p); err != nil || res.Status != "COMPLETED" || runner.last.AuthorCrewID != "crew_a" {
			t.Errorf("%s: res = %+v, err = %v, crew %q", p.Slug, res, err, runner.last.AuthorCrewID)
		}
	}

	_, _, _, err = NewExecutor(store, resolver, nil, nil).RunDeterministicStep(context.Background(),
		Step{ID: "t", Type: StepTransform, Transform: &TransformStep{Input: "{}", Expression: "."}}, RenderContext{},
		RunInput{WorkspaceID: "ws_test", AuthorCrewID: "crew_x"}, "")
	if !errors.Is(err, ErrAuthorCrewUnknown) {
		t.Errorf("single step: %v", err)
	}
}

// A schedule of such a routine tells the managers and then stops.
func TestScheduleOfAnotherWorkspacesCrewAlertsAndStops(t *testing.T) {
	r := newCircuitBreakerRig(t)
	if _, err := r.db.Exec(`INSERT INTO crews (id, workspace_id) VALUES ('crew_x', 'ws_other')`); err != nil {
		t.Fatal(err)
	}
	seedPipelineDef(t, r.db, "pipe_x", "other-crew", `{"dsl_version":"1.0","name":"o","steps":[{"id":"t","type":"transform","transform":{"input":"{}","expression":"."}}]}`)
	if _, err := r.db.Exec(`UPDATE pipelines SET author_crew_id = 'crew_x' WHERE id = 'pipe_x'`); err != nil {
		t.Fatal(err)
	}
	sched := r.saveScheduleWithMax(t, "pipe_x", 2)
	for day := 1; day <= 2; day++ {
		due, err := r.store.GetByID(context.Background(), sched.ID)
		if err != nil {
			t.Fatal(err)
		}
		occurrence := time.Date(2026, 1, day, 8, 0, 0, 0, time.UTC)
		due.NextRunAt = &occurrence
		r.scheduler.fireOne(context.Background(), due)
	}
	got, err := r.store.GetByID(context.Background(), sched.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.LastStatus != "FAILED" || got.Enabled || got.DisabledReason != "circuit_breaker" {
		t.Errorf("schedule = %s, enabled %v, %q", got.LastStatus, got.Enabled, got.DisabledReason)
	}
	// Starts that never became a run share one card; the stop has its own.
	for _, kind := range []string{"failed_run", "schedule_circuit_breaker_tripped"} {
		if n := countInboxAlerts(t, r, kind); n != 1 {
			t.Errorf("%s alerts = %d, want 1", kind, n)
		}
	}
	var said, runs int
	if err := r.db.QueryRow(`SELECT (SELECT COUNT(*) FROM inbox_items WHERE body_md LIKE '%author crew is not in this workspace%'), (SELECT COUNT(*) FROM pipeline_runs)`).Scan(&said, &runs); err != nil {
		t.Fatal(err)
	}
	if said == 0 || runs != 0 {
		t.Errorf("alerts naming the reason = %d, run rows = %d", said, runs)
	}
}

// A run cancelled while its crew is checked ends as cancelled and starts no
// step, hooks included; one that ran out of its caller's time is an error. A
// crew known to be foreign stays refused either way.
func TestAuthorCrewCheckKeepsTheCallersContext(t *testing.T) {
	store, resolver, cleanup := openExecutorTestDB(t)
	defer cleanup()
	scripts := &fakeScriptRunner{}
	exec := NewExecutor(store, resolver, newMockRunner(), nil).WithScriptRunner(scripts)
	step := Step{ID: "s", Type: StepScript, Script: &ScriptStep{Path: "scripts/x.sh"}}
	dsl := &DSL{DSLVersion: "1.0", Name: "r", Steps: []Step{step}, Hooks: &RoutineHooks{BeforeAll: &step, OnFailure: &step, AfterAll: &step}}
	in := RunInput{WorkspaceID: "ws_test", AuthorCrewID: "crew_a", Mode: ModeRun}

	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	res, err := exec.RunDefinition(cancelled, dsl, in)
	if err != nil || res.Status != "CANCELLED" {
		t.Errorf("cancelled run: %+v, %v", res, err)
	}
	late, stop := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer stop()
	if _, err := exec.RunDefinition(late, dsl, in); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("run past its caller's deadline: %v", err)
	}
	if _, _, _, err := exec.RunDeterministicStep(cancelled, step, RenderContext{}, in, "run"); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled single step: %v", err)
	}
	if scripts.last.Path != "" {
		t.Errorf("the script ran: %+v", scripts.last)
	}
}
