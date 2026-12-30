package pipeline

import (
	"context"
	"log/slog"
	"os"
	"testing"
	"time"
)

// A fire rechecks the saved plan at admission. Tests can vary the nominal
// occurrence on a copy while keeping the same stored schedule identity.
func saveTestFireSchedule(t *testing.T, scheduler *PipelineScheduler, pipelineID string) *Schedule {
	t.Helper()
	sched, err := scheduler.store.Save(t.Context(), SaveScheduleInput{
		WorkspaceID: "ws_test", Name: "Daily", TargetPipelineID: pipelineID,
		CronExpr: "0 8 * * *", Timezone: "UTC", Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	return sched
}

// TestScheduledFireIsIdempotent pins exactly-once semantics on the cron path.
// The executor already dedupes on IdempotencyKey, but the scheduler never set
// one — so a duplicate tick within the same minute, or a process restart before
// next_run_at is advanced, re-fires the SAME occurrence and produces a second
// run. Firing the same occurrence (same schedule ID + same NextRunAt) twice must
// yield exactly one run.
func TestScheduledFireIsIdempotent(t *testing.T) {
	db := openFactoryTestDB(t)
	defer db.Close()
	ctx := context.Background()

	runner := newMockRunner()
	runner.outputsBySlug["agent_lead"] = []string{"ok"}
	deps := fullExecutorDeps(t, db, runner)
	exec := NewWiredExecutor(deps)
	store := deps.Store
	p := saveResumePipeline(t, store, "cron-idem", agentStepDef)

	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	scheduler := NewPipelineScheduler(NewScheduleStore(db), store, exec, logger)

	sched := saveTestFireSchedule(t, scheduler, p.ID)
	occ := time.Date(2026, 1, 1, 8, 0, 0, 0, time.UTC)
	sched.NextRunAt = &occ
	retry := *sched
	scheduler.fireOne(ctx, sched)
	scheduler.fireOne(ctx, &retry) // same occurrence — must dedupe, not re-run

	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM pipeline_runs WHERE workspace_id = ?`, "ws_test").Scan(&n); err != nil {
		t.Fatalf("count runs: %v", err)
	}
	if n != 1 {
		t.Fatalf("run count = %d, want 1 (a re-fire of the same occurrence must dedupe)", n)
	}
}

// A DISTINCT occurrence (a later next_run_at) must NOT be deduped — the key is
// per-occurrence, not per-schedule, so the schedule keeps firing on schedule.
func TestScheduledFire_DistinctOccurrences_BothRun(t *testing.T) {
	db := openFactoryTestDB(t)
	defer db.Close()
	ctx := context.Background()

	runner := newMockRunner()
	runner.outputsBySlug["agent_lead"] = []string{"ok"}
	deps := fullExecutorDeps(t, db, runner)
	exec := NewWiredExecutor(deps)
	store := deps.Store
	p := saveResumePipeline(t, store, "cron-idem2", agentStepDef)

	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	scheduler := NewPipelineScheduler(NewScheduleStore(db), store, exec, logger)

	sched := saveTestFireSchedule(t, scheduler, p.ID)
	for _, day := range []int{1, 2} {
		occ := time.Date(2026, 1, day, 8, 0, 0, 0, time.UTC)
		fire := *sched
		fire.NextRunAt = &occ
		scheduler.fireOne(ctx, &fire)
	}

	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM pipeline_runs WHERE workspace_id = ?`, "ws_test").Scan(&n); err != nil {
		t.Fatalf("count runs: %v", err)
	}
	if n != 2 {
		t.Fatalf("run count = %d, want 2 (distinct occurrences must both fire)", n)
	}
}

// A deduped re-fire must be recorded as DEDUPED, never FAILED — otherwise the
// idempotency hit (added by this change) raises a false MANAGER failure alert.
// RED before the DEDUPED case: the second fire falls through to FAILED.
func TestScheduledFire_DedupedRecordedNotFailed(t *testing.T) {
	db := openFactoryTestDB(t)
	defer db.Close()
	ctx := context.Background()

	runner := newMockRunner()
	runner.outputsBySlug["agent_lead"] = []string{"ok"}
	deps := fullExecutorDeps(t, db, runner)
	exec := NewWiredExecutor(deps)
	store := deps.Store
	p := saveResumePipeline(t, store, "cron-idem3", agentStepDef)

	// Seed a real schedule row so recordRun persists last_status.
	if _, err := db.Exec(`INSERT INTO pipeline_schedules (id, workspace_id, name, target_pipeline_id, cron_expr)
		VALUES ('psched_dd', 'ws_test', 'idem', ?, '0 8 * * *')`, p.ID); err != nil {
		t.Fatalf("seed schedule: %v", err)
	}

	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	scheduler := NewPipelineScheduler(NewScheduleStore(db), store, exec, logger)
	occ := time.Date(2026, 1, 1, 8, 0, 0, 0, time.UTC)
	mk := func() *Schedule {
		o := occ
		return &Schedule{
			ID:               "psched_dd",
			WorkspaceID:      "ws_test",
			TargetPipelineID: p.ID,
			CronExpr:         "0 8 * * *",
			Timezone:         "UTC",
			NextRunAt:        &o,
		}
	}
	scheduler.fireOne(ctx, mk())
	scheduler.fireOne(ctx, mk()) // same occurrence → deduped

	var lastStatus string
	if err := db.QueryRow(`SELECT COALESCE(last_status,'') FROM pipeline_schedules WHERE id='psched_dd'`).Scan(&lastStatus); err != nil {
		t.Fatalf("read last_status: %v", err)
	}
	if lastStatus == "FAILED" {
		t.Fatalf("deduped re-fire recorded last_status=FAILED (false failure + MANAGER alert); want DEDUPED")
	}
	if lastStatus != "DEDUPED" {
		t.Errorf("last_status = %q, want DEDUPED", lastStatus)
	}
}
