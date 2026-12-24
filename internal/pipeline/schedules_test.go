package pipeline

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/tsformat"
	_ "modernc.org/sqlite"
)

// scheduleSchemaSQL adds the pipeline_schedules table on top of
// schemaSQL. Kept inline (rather than reusing the database package)
// for the same reason store_test does it: keeps the test fast and
// dependency-free.
const scheduleSchemaSQL = `
CREATE TABLE IF NOT EXISTS pipeline_schedules (
chat_origin_id TEXT,
    id                       TEXT PRIMARY KEY,
    workspace_id             TEXT NOT NULL,
    name                     TEXT NOT NULL,
    target_pipeline_id       TEXT NOT NULL,
    target_pipeline_version  INTEGER,
    cron_expr                TEXT NOT NULL,
    timezone                 TEXT NOT NULL DEFAULT 'UTC',
    inputs_json              TEXT NOT NULL DEFAULT '{}',
    enabled                  INTEGER NOT NULL DEFAULT 1,
    last_run_at              TEXT,
    last_status              TEXT,
    last_skip_reason         TEXT NOT NULL DEFAULT '',
    last_run_id              TEXT,
    next_run_at              TEXT,
    created_at               TEXT NOT NULL DEFAULT (datetime('now','subsec')),
    updated_at               TEXT NOT NULL DEFAULT (datetime('now','subsec')),
    deleted_at               TEXT,
    wake_pipeline_id         TEXT,
    wake_inputs_json         TEXT NOT NULL DEFAULT '{}',
    wake_check_count         INTEGER NOT NULL DEFAULT 0,
    wake_fire_count          INTEGER NOT NULL DEFAULT 0,
    last_wake_at             TEXT,
    last_wake_status         TEXT,
    wake_fail_closed         INTEGER NOT NULL DEFAULT 0,
    catchup_policy           TEXT NOT NULL DEFAULT 'once',
    last_missed_count        INTEGER NOT NULL DEFAULT 0,
    spread_seconds           INTEGER NOT NULL DEFAULT 0,
    spread_offset_seconds    INTEGER NOT NULL DEFAULT 0,
    consecutive_failures     INTEGER NOT NULL DEFAULT 0,
    max_consecutive_failures INTEGER NOT NULL DEFAULT 5,
    disabled_reason          TEXT,
    activation               TEXT,
    creator_kind             TEXT,
    creator_user_id          TEXT,
    creator_member_id        TEXT,
    creator_set_at           TEXT,
    creator_setup_sha256  TEXT
);
`

// pipelineRunsTestSchemaSQL adds the pipeline_runs table (+ the two
// satellite tables RunStore writes to mid-run) on top of scheduleSchemaSQL's
// workspaces/pipelines. It is the same minimal v83 shape openRunsTestDB
// (runs_test.go) uses, factored out so any rig in this package can opt an
// executor into real persistence without hand-rolling the schema — see
// openScheduleTestDBWithRunStore below, #2283.
const pipelineRunsTestSchemaSQL = `
CREATE TABLE IF NOT EXISTS pipeline_runs (
    outcome_evidence_required INTEGER NOT NULL DEFAULT 0,
 start_phase TEXT,
invocation_source_run_id TEXT,
chat_origin_id TEXT,
    id                  TEXT PRIMARY KEY,
    workspace_id        TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    pipeline_id         TEXT NOT NULL REFERENCES pipelines(id) ON DELETE CASCADE,
    pipeline_slug       TEXT NOT NULL,
    pipeline_version    INTEGER,
    definition_hash     TEXT,
    status              TEXT NOT NULL,
    mode                TEXT NOT NULL DEFAULT 'run',
    started_at          TEXT NOT NULL,
    ended_at            TEXT,
    current_step_id     TEXT,
    step_outputs_json   TEXT NOT NULL DEFAULT '{}',
    output              TEXT,
    cost_usd            REAL NOT NULL DEFAULT 0,
    duration_ms         INTEGER NOT NULL DEFAULT 0,
    error_message       TEXT,
    failed_at_step      TEXT,
    error_fingerprint   TEXT,
    invoking_crew_id    TEXT,
    invoking_agent_id   TEXT,
    invoking_user_id    TEXT,
    invocation_authority TEXT NOT NULL DEFAULT '',
    triggered_via       TEXT NOT NULL DEFAULT 'manual',
    triggered_by_id     TEXT,
    idempotency_key     TEXT,
    inputs_json         TEXT NOT NULL DEFAULT '{}',
    concurrency_key     TEXT,
    metadata_json       TEXT NOT NULL DEFAULT '{}',
    is_replay           INTEGER NOT NULL DEFAULT 0,
    replay_of           TEXT,
    warnings_json       TEXT NOT NULL DEFAULT '[]',
    chain_depth         INTEGER NOT NULL DEFAULT 0,
    chain_origin        TEXT,
    outcome             TEXT,
    due_at              TEXT,
    created_at          TEXT NOT NULL DEFAULT (datetime('now','subsec')),
    updated_at          TEXT NOT NULL DEFAULT (datetime('now','subsec'))
);
CREATE TABLE IF NOT EXISTS pipeline_run_step_outputs (
    run_id     TEXT NOT NULL,
    step_id    TEXT NOT NULL,
    output     TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    outcome_evidence_json TEXT,
    PRIMARY KEY (run_id, step_id)
);
CREATE TABLE IF NOT EXISTS run_tags (
    run_id       TEXT NOT NULL,
    workspace_id TEXT NOT NULL,
    tag          TEXT NOT NULL,
    PRIMARY KEY (run_id, tag)
);
`

func openScheduleTestDB(t *testing.T) *sql.DB {
	t.Helper()
	db := openStoreTestDB(t)
	installSchedulePendingSchema(t, db)
	if _, err := db.ExecContext(context.Background(), scheduleSchemaSQL); err != nil {
		t.Fatalf("schedule schema: %v", err)
	}
	// pipeline_runs (+ satellites) is included unconditionally, not behind a
	// separate opt-in opener, so every rig built on this function CAN wire a
	// RunStore — see newScheduleExecutor below (#2283). A rig that never
	// calls WithRunStore just leaves the table empty; carrying the schema
	// costs nothing and removes the "which DB opener has the table" question
	// a second variant would have created.
	if _, err := db.ExecContext(context.Background(), pipelineRunsTestSchemaSQL); err != nil {
		t.Fatalf("pipeline_runs schema: %v", err)
	}
	return db
}

// newScheduleExecutor builds an Executor wired with a RunStore against db —
// the shape every production schedule/webhook trigger path actually runs
// with (cmd/crewship/cmd_start.go's NewWiredExecutor call always sets
// RunStore; internal/api/pipelines.go's newExecutor does too whenever the
// handler's runStore is set). Every rig in this package that builds an
// executor for a real fire (not just a pure-function unit like
// evalWakeProbe) should go through this rather than a bare unwired call
// — TestNewExecutorTripsRunStoreGuard (executor_runstore_guard_test.go)
// enforces that for schedules_test.go, schedules_catchup_test.go and
// schedules_wake*_test.go, the three files #2283 found never wired one.
func newScheduleExecutor(pipelines *Store, resolver *Resolver, runner AgentRunner, db *sql.DB) *Executor {
	return NewExecutor(pipelines, resolver, runner, nil).WithRunStore(NewRunStore(db))
}

// seedPipeline inserts a pipeline row directly so schedule tests
// have a real target_pipeline_id to bind to. Avoids the test-run
// gate dance the proper Save flow requires.
func seedPipeline(t *testing.T, db *sql.DB, id, slug string) {
	t.Helper()
	_, err := db.ExecContext(context.Background(),
		`INSERT INTO pipelines (id, workspace_id, slug, name, definition_json, definition_hash)
		 VALUES (?, 'ws_test', ?, ?, '{"name":"x","steps":[]}', 'hash')`,
		id, slug, slug)
	if err != nil {
		t.Fatalf("seed pipeline: %v", err)
	}
}

func TestScheduleStore_Save_Create(t *testing.T) {
	db := openScheduleTestDB(t)
	defer db.Close()
	seedPipeline(t, db, "pipe_1", "daily-digest")
	store := NewScheduleStore(db)

	out, err := store.Save(context.Background(), SaveScheduleInput{
		WorkspaceID:      "ws_test",
		Name:             "Daily 8 AM",
		TargetPipelineID: "pipe_1",
		CronExpr:         "0 8 * * *",
		Timezone:         "UTC",
		Inputs:           map[string]any{"since": "yesterday"},
		Enabled:          true,
	})
	if err != nil {
		t.Fatalf("save: %v", err)
	}
	if !strings.HasPrefix(out.ID, "psched_") {
		t.Errorf("expected psched_ prefix, got %s", out.ID)
	}
	if out.NextRunAt == nil || out.NextRunAt.Before(time.Now()) {
		t.Errorf("expected next_run_at in future, got %v", out.NextRunAt)
	}
	if !out.Enabled {
		t.Errorf("expected enabled")
	}
}

func TestScheduleStore_Save_RejectsBadCron(t *testing.T) {
	db := openScheduleTestDB(t)
	defer db.Close()
	seedPipeline(t, db, "pipe_1", "x")
	store := NewScheduleStore(db)

	_, err := store.Save(context.Background(), SaveScheduleInput{
		WorkspaceID:      "ws_test",
		Name:             "broken",
		TargetPipelineID: "pipe_1",
		CronExpr:         "not-a-cron-expr",
	})
	if err == nil || !strings.Contains(err.Error(), "invalid cron") {
		t.Errorf("expected cron parse error, got %v", err)
	}
}

func TestScheduleStore_Save_RejectsBadTimezone(t *testing.T) {
	db := openScheduleTestDB(t)
	defer db.Close()
	seedPipeline(t, db, "pipe_1", "x")
	store := NewScheduleStore(db)

	_, err := store.Save(context.Background(), SaveScheduleInput{
		WorkspaceID:      "ws_test",
		Name:             "broken",
		TargetPipelineID: "pipe_1",
		CronExpr:         "0 8 * * *",
		Timezone:         "Atlantis/Lost",
	})
	if err == nil || !strings.Contains(err.Error(), "invalid timezone") {
		t.Errorf("expected timezone error, got %v", err)
	}
}

func TestScheduleStore_Save_Update_PreservesID(t *testing.T) {
	db := openScheduleTestDB(t)
	defer db.Close()
	seedPipeline(t, db, "pipe_1", "x")
	store := NewScheduleStore(db)
	ctx := context.Background()

	created, err := store.Save(ctx, SaveScheduleInput{
		WorkspaceID:      "ws_test",
		Name:             "v1",
		TargetPipelineID: "pipe_1",
		CronExpr:         "0 8 * * *",
		Enabled:          true,
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	updated, err := store.Save(ctx, SaveScheduleInput{
		ID:               created.ID,
		WorkspaceID:      "ws_test",
		Name:             "v2 renamed",
		TargetPipelineID: "pipe_1",
		CronExpr:         "0 9 * * *",
		Enabled:          false,
	})
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if updated.ID != created.ID {
		t.Errorf("expected ID preserved, got %s vs %s", updated.ID, created.ID)
	}
	if updated.Name != "v2 renamed" {
		t.Errorf("expected name updated, got %s", updated.Name)
	}
	if updated.Enabled {
		t.Errorf("expected enabled=false after disable")
	}
	if updated.CronExpr != "0 9 * * *" {
		t.Errorf("expected cron updated")
	}
}

func TestScheduleStore_List_OrdersByNextRun(t *testing.T) {
	db := openScheduleTestDB(t)
	defer db.Close()
	seedPipeline(t, db, "pipe_1", "x")
	store := NewScheduleStore(db)
	ctx := context.Background()

	// Listing sorts persisted instants, not cadence frequency. Just before
	// midnight these two cron expressions have the same next occurrence.
	_, err := store.Save(ctx, SaveScheduleInput{
		WorkspaceID: "ws_test", Name: "daily",
		TargetPipelineID: "pipe_1", CronExpr: "0 0 * * *", Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = store.Save(ctx, SaveScheduleInput{
		WorkspaceID: "ws_test", Name: "every-minute",
		TargetPipelineID: "pipe_1", CronExpr: "* * * * *", Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := db.Exec(`UPDATE pipeline_schedules SET next_run_at = CASE name
		WHEN 'daily' THEN '2030-01-02T00:00:00Z' ELSE '2030-01-01T12:01:00Z' END
		WHERE workspace_id='ws_test'`); err != nil {
		t.Fatal(err)
	}

	got, err := store.List(ctx, "ws_test")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("expected 2, got %d", len(got))
	}
	if got[0].Name != "every-minute" {
		t.Errorf("expected every-minute first, got %s", got[0].Name)
	}
}

// TestStore_SoftDelete_CascadesToSchedules reproduces #2573: deleting a
// routine used to leave its schedules enabled and orphaned — still due,
// still listed (with an empty routine column), firing into the
// load-failure/alert path every tick until the circuit breaker tripped.
// The delete must disable and soft-delete the schedules in the SAME
// transaction, and must not touch schedules targeting other routines.
func TestStore_SoftDelete_CascadesToSchedules(t *testing.T) {
	db := openScheduleTestDB(t)
	defer db.Close()
	seedPipeline(t, db, "pipe_victim", "victim-routine")
	seedPipeline(t, db, "pipe_keep", "survivor-routine")
	schedStore := NewScheduleStore(db)
	pipeStore := NewStore(db)
	ctx := context.Background()

	victim, err := schedStore.Save(ctx, SaveScheduleInput{
		WorkspaceID: "ws_test", Name: "victim sched",
		TargetPipelineID: "pipe_victim", CronExpr: "* * * * *", Enabled: true,
	})
	if err != nil {
		t.Fatalf("save victim schedule: %v", err)
	}
	keeper, err := schedStore.Save(ctx, SaveScheduleInput{
		WorkspaceID: "ws_test", Name: "survivor sched",
		TargetPipelineID: "pipe_keep", CronExpr: "* * * * *", Enabled: true,
	})
	if err != nil {
		t.Fatalf("save survivor schedule: %v", err)
	}

	if err := pipeStore.SoftDelete(ctx, "pipe_victim"); err != nil {
		t.Fatalf("soft delete pipeline: %v", err)
	}

	if _, err := schedStore.GetByID(ctx, victim.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("victim schedule should be soft-deleted with its routine, got %v", err)
	}
	got, err := schedStore.GetByID(ctx, keeper.ID)
	if err != nil {
		t.Fatalf("survivor schedule must be untouched: %v", err)
	}
	if !got.Enabled {
		t.Error("survivor schedule must stay enabled")
	}

	listed, err := schedStore.List(ctx, "ws_test")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(listed) != 1 || listed[0].ID != keeper.ID {
		t.Errorf("list must show only the survivor schedule, got %d rows", len(listed))
	}
}

// TestScheduleStore_List_HidesLegacyOrphanedSchedules covers rows
// orphaned BEFORE the #2573 cascade existed (deployed databases): a
// schedule whose target routine was soft-deleted by the old code stays
// enabled in the table, but the list must not present it as a live plan.
func TestScheduleStore_List_HidesLegacyOrphanedSchedules(t *testing.T) {
	db := openScheduleTestDB(t)
	defer db.Close()
	seedPipeline(t, db, "pipe_orphan", "orphaned-routine")
	seedPipeline(t, db, "pipe_ok", "live-routine")
	store := NewScheduleStore(db)
	ctx := context.Background()

	orphan, err := store.Save(ctx, SaveScheduleInput{
		WorkspaceID: "ws_test", Name: "orphan sched",
		TargetPipelineID: "pipe_orphan", CronExpr: "0 8 * * *", Enabled: true,
	})
	if err != nil {
		t.Fatalf("save orphan schedule: %v", err)
	}
	live, err := store.Save(ctx, SaveScheduleInput{
		WorkspaceID: "ws_test", Name: "live sched",
		TargetPipelineID: "pipe_ok", CronExpr: "0 9 * * *", Enabled: true,
	})
	if err != nil {
		t.Fatalf("save live schedule: %v", err)
	}
	// Pre-fix deletion shape: pipeline row tombstoned, schedule untouched.
	if _, err := db.ExecContext(ctx,
		`UPDATE pipelines SET deleted_at = ? WHERE id = 'pipe_orphan'`,
		time.Now().UTC().Format(time.RFC3339)); err != nil {
		t.Fatalf("tombstone pipeline: %v", err)
	}

	listed, err := store.List(ctx, "ws_test")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(listed) != 1 || listed[0].ID != live.ID {
		t.Fatalf("list must hide the orphan, got %d rows", len(listed))
	}
	// Hidden from the list, not silently erased: the row itself remains
	// (audit trail) and is still reachable by id.
	if _, err := store.GetByID(ctx, orphan.ID); err != nil {
		t.Errorf("orphan row must remain readable by id, got %v", err)
	}
}

func TestScheduleStore_SoftDelete(t *testing.T) {
	db := openScheduleTestDB(t)
	defer db.Close()
	seedPipeline(t, db, "pipe_1", "x")
	store := NewScheduleStore(db)
	ctx := context.Background()

	created, _ := store.Save(ctx, SaveScheduleInput{
		WorkspaceID: "ws_test", Name: "x",
		TargetPipelineID: "pipe_1", CronExpr: "0 8 * * *", Enabled: true,
	})
	if err := store.SoftDelete(ctx, created.ID); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := store.GetByID(ctx, created.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("expected ErrNotFound after delete, got %v", err)
	}
	rows, _ := store.List(ctx, "ws_test")
	if len(rows) != 0 {
		t.Errorf("expected list to skip deleted, got %d", len(rows))
	}
}

func TestScheduleStore_listDueSchedules(t *testing.T) {
	db := openScheduleTestDB(t)
	defer db.Close()
	seedPipeline(t, db, "pipe_1", "x")
	store := NewScheduleStore(db)
	ctx := context.Background()

	// Manually insert a row whose next_run_at is in the past so
	// listDueSchedules picks it up. Going through Save would compute
	// next_run_at from "now", which is always in the future.
	pastID := "psched_past_test"
	pastTime := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339Nano)
	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err := db.ExecContext(ctx, `
INSERT INTO pipeline_schedules
  (id, workspace_id, name, target_pipeline_id, cron_expr, timezone, inputs_json, enabled, next_run_at, created_at, updated_at)
VALUES (?, 'ws_test', 'past-due', 'pipe_1', '0 8 * * *', 'UTC', '{}', 1, ?, ?, ?)`,
		pastID, pastTime, now, now)
	if err != nil {
		t.Fatalf("seed past schedule: %v", err)
	}
	// And one in the future — shouldn't be returned.
	_, err = store.Save(ctx, SaveScheduleInput{
		WorkspaceID: "ws_test", Name: "future",
		TargetPipelineID: "pipe_1", CronExpr: "0 0 1 1 *", Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	due, err := store.listDueSchedules(ctx)
	if err != nil {
		t.Fatalf("listDue: %v", err)
	}
	if len(due) != 1 {
		t.Fatalf("expected 1 due, got %d", len(due))
	}
	if due[0].ID != pastID {
		t.Errorf("expected past-due, got %s", due[0].ID)
	}
}

func TestScheduleStore_listDueSchedules_SkipsDisabled(t *testing.T) {
	db := openScheduleTestDB(t)
	defer db.Close()
	seedPipeline(t, db, "pipe_1", "x")
	store := NewScheduleStore(db)
	ctx := context.Background()

	pastTime := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339Nano)
	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err := db.ExecContext(ctx, `
INSERT INTO pipeline_schedules
  (id, workspace_id, name, target_pipeline_id, cron_expr, timezone, inputs_json, enabled, next_run_at, created_at, updated_at)
VALUES ('psched_disabled', 'ws_test', 'disabled', 'pipe_1', '0 8 * * *', 'UTC', '{}', 0, ?, ?, ?)`,
		pastTime, now, now)
	if err != nil {
		t.Fatalf("seed disabled: %v", err)
	}

	due, err := store.listDueSchedules(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(due) != 0 {
		t.Errorf("expected 0 due (disabled rows skipped), got %d", len(due))
	}
}

// stubAgentRunner counts RunStep calls; unlike orchestrator-based
// runs we don't need a real CLI for the scheduler test. We're
// verifying scheduler -> executor wiring, not the executor itself.
type stubAgentRunner struct {
	calls atomic.Int64
}

func (r *stubAgentRunner) RunStep(ctx context.Context, req AgentStepRequest) (AgentStepResult, error) {
	r.calls.Add(1)
	return AgentStepResult{
		Output:     "ok",
		DurationMs: 10,
		CostUSD:    0,
	}, nil
}

func TestPipelineScheduler_Tick_FiresDueSchedule(t *testing.T) {
	db := openScheduleTestDB(t)
	defer db.Close()
	seedPipeline(t, db, "pipe_1", "x")
	// Replace the seeded definition with a one-step pipeline so the
	// executor has work to do.
	_, err := db.ExecContext(context.Background(),
		`UPDATE pipelines SET definition_json = ?, last_test_run_at = ?, last_test_run_passed = 1 WHERE id = 'pipe_1'`,
		`{"name":"x","steps":[{"id":"s1","type":"agent_run","agent":"agent_lead","prompt":"hi"}]}`,
		time.Now().UTC().Format(time.RFC3339Nano),
	)
	if err != nil {
		t.Fatalf("update pipeline def: %v", err)
	}

	scheduleStore := NewScheduleStore(db)
	pipelineStore := NewStore(db)
	resolver := NewResolver(db)
	runner := &stubAgentRunner{}
	exec := newScheduleExecutor(pipelineStore, resolver, runner, db)

	// Seed a past-due schedule
	pastTime := time.Now().Add(-time.Minute).UTC().Format(time.RFC3339Nano)
	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err = db.ExecContext(context.Background(), `
INSERT INTO pipeline_schedules
  (id, workspace_id, name, target_pipeline_id, cron_expr, timezone, inputs_json, enabled, next_run_at, created_at, updated_at)
VALUES ('psched_due', 'ws_test', 'due', 'pipe_1', '0 8 * * *', 'UTC', '{}', 1, ?, ?, ?)`,
		pastTime, now, now)
	if err != nil {
		t.Fatalf("seed due: %v", err)
	}

	scheduler := NewPipelineScheduler(scheduleStore, pipelineStore, exec, nil)
	scheduler.tick(context.Background())

	if runner.calls.Load() != 1 {
		t.Errorf("expected 1 agent run from scheduler tick, got %d", runner.calls.Load())
	}

	// next_run_at should have been advanced past now
	got, err := scheduleStore.GetByID(context.Background(), "psched_due")
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if got.NextRunAt == nil || !got.NextRunAt.After(time.Now()) {
		t.Errorf("expected next_run_at advanced past now, got %v", got.NextRunAt)
	}
	if got.LastStatus != "COMPLETED" {
		t.Errorf("expected last_status COMPLETED, got %q", got.LastStatus)
	}

	// #2283: the mock runner's call count and the schedule row's own
	// last_status/last_run_id are not proof a pipeline_runs row exists —
	// they are exactly what the pre-existing suite checked while this rig
	// built its executor with no RunStore wired at all. Check the ground
	// truth table an operator/CLI would actually query.
	if got.LastRunID == "" {
		t.Fatalf("schedule row has no last_run_id to check pipeline_runs against")
	}
	var runCount int
	if err := db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM pipeline_runs WHERE id = ?`, got.LastRunID).Scan(&runCount); err != nil {
		t.Fatalf("count pipeline_runs for %s: %v", got.LastRunID, err)
	}
	if runCount != 1 {
		t.Errorf("pipeline_runs row for %s: got %d rows, want 1 — a due schedule fired but left no persisted run", got.LastRunID, runCount)
	}
}

// TestPipelineScheduler_Tick_StampsDueAtOnTheRun pins the B16 stamp
// (v20260905172327): a scheduled fire persists the occurrence it fired FOR
// as pipeline_runs.due_at — the schedule's next_run_at at the moment the
// scheduler took it, not the moment the executor started. Without it the
// occurrence survives only inside the SHA-256 idempotency key, and §19.3's
// "scheduled fire punctuality" has nothing to subtract started_at from.
func TestPipelineScheduler_Tick_StampsDueAtOnTheRun(t *testing.T) {
	db := openScheduleTestDB(t)
	defer db.Close()
	seedPipeline(t, db, "pipe_1", "x")
	_, err := db.ExecContext(context.Background(),
		`UPDATE pipelines SET definition_json = ?, last_test_run_at = ?, last_test_run_passed = 1 WHERE id = 'pipe_1'`,
		`{"name":"x","steps":[{"id":"s1","type":"agent_run","agent":"agent_lead","prompt":"hi"}]}`,
		tsformat.Format(time.Now()),
	)
	if err != nil {
		t.Fatalf("update pipeline def: %v", err)
	}

	scheduleStore := NewScheduleStore(db)
	pipelineStore := NewStore(db)
	exec := newScheduleExecutor(pipelineStore, NewResolver(db), &stubAgentRunner{}, db)

	// The occurrence: 90 s ago, on a whole second so the round-trip through
	// the fixed-width timestamp column compares exactly.
	dueAt := time.Now().UTC().Add(-90 * time.Second).Truncate(time.Second)
	now := tsformat.Format(time.Now())
	_, err = db.ExecContext(context.Background(), `
INSERT INTO pipeline_schedules
  (id, workspace_id, name, target_pipeline_id, cron_expr, timezone, inputs_json, enabled, next_run_at, created_at, updated_at)
VALUES ('psched_due', 'ws_test', 'due', 'pipe_1', '0 8 * * *', 'UTC', '{}', 1, ?, ?, ?)`,
		tsformat.Format(dueAt), now, now)
	if err != nil {
		t.Fatalf("seed due: %v", err)
	}

	NewPipelineScheduler(scheduleStore, pipelineStore, exec, nil).tick(context.Background())

	got, err := scheduleStore.GetByID(context.Background(), "psched_due")
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if got.LastRunID == "" {
		t.Fatalf("schedule row has no last_run_id to check pipeline_runs against")
	}
	run, err := NewRunStore(db).Get(context.Background(), got.LastRunID)
	if err != nil {
		t.Fatalf("load run %s: %v", got.LastRunID, err)
	}
	if run.DueAt == nil {
		t.Fatalf("run %s has no due_at: the schedule fire path did not stamp the occurrence it fired for", run.ID)
	}
	if !run.DueAt.Equal(dueAt) {
		t.Errorf("due_at = %v, want the occurrence %v (the schedule's next_run_at when it was taken)", run.DueAt, dueAt)
	}
	if run.StartedAt.Before(*run.DueAt) {
		t.Errorf("started_at %v precedes due_at %v: a fire cannot start before it was due", run.StartedAt, run.DueAt)
	}
	if late := run.StartedAt.Sub(*run.DueAt); late < 90*time.Second {
		t.Errorf("started_at - due_at = %v, want >= 90s: the delta must measure the occurrence, not the tick", late)
	}
}

func TestPipelineScheduler_Tick_DisablesScheduleOnBadCron(t *testing.T) {
	db := openScheduleTestDB(t)
	defer db.Close()
	seedPipeline(t, db, "pipe_1", "x")
	scheduleStore := NewScheduleStore(db)
	pipelineStore := NewStore(db)
	exec := newScheduleExecutor(pipelineStore, NewResolver(db), &stubAgentRunner{}, db)

	// Bypass Save's validation by inserting a bad cron directly —
	// simulates a row whose cron expr was once valid but the parser
	// stopped accepting it (e.g. after a robfig/cron upgrade).
	pastTime := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339Nano)
	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err := db.ExecContext(context.Background(), `
INSERT INTO pipeline_schedules
  (id, workspace_id, name, target_pipeline_id, cron_expr, timezone, inputs_json, enabled, next_run_at, created_at, updated_at)
VALUES ('psched_bad', 'ws_test', 'bad', 'pipe_1', 'gibberish', 'UTC', '{}', 1, ?, ?, ?)`,
		pastTime, now, now)
	if err != nil {
		t.Fatal(err)
	}

	scheduler := NewPipelineScheduler(scheduleStore, pipelineStore, exec, nil)
	scheduler.tick(context.Background())

	// Schedule must have been disabled to prevent infinite loops
	var enabled int
	if err := db.QueryRow(`SELECT enabled FROM pipeline_schedules WHERE id = 'psched_bad'`).Scan(&enabled); err != nil {
		t.Fatal(err)
	}
	if enabled != 0 {
		t.Errorf("expected bad-cron schedule disabled, still enabled")
	}
}
