package pipeline

import (
	"database/sql"
	"errors"
	"testing"
	"time"
)

// queuedStarts are the triggers a start can wait under. A page button queues as
// a manual one, and an old row does not say what queued it.
var queuedStarts = []TriggeredVia{TriggeredViaAutomation, TriggeredViaWebhook, TriggeredViaManual, TriggeredViaIssue, TriggeredViaCallPipeline, TriggeredViaSchedule, ""}

// An agent of a strict crew saves a new version while a queued start waits.
func TestStrictQueuedStartKeepsItsVersion(t *testing.T) {
	for _, via := range queuedStarts {
		for _, tc := range []struct{ name, level, window, want string }{
			{"waiting", "strict", "waiting", "queued-cron-result"},
			{"claimed", "strict", "claimed", "queued-cron-result"},
			{"a crew that is not strict", "guided", "waiting", "new"},
		} {
			t.Run(string(via)+"/"+tc.name, func(t *testing.T) {
				ctx := t.Context()
				db, pending, scheduler, pr := strictQueuedRig(t, tc.level, via)
				save := func() {
					if err := saveAsStrictAgent(t, scheduler.pipelines, pr.PipelineSlug); err != nil {
						t.Fatal(err)
					}
				}
				var executor runExecutor = scheduler.executor
				if tc.window == "claimed" {
					executor = beforePendingStart{executor, save}
				} else {
					save()
				}
				NewPendingRunDispatcher(pending, executor, nil).fireOne(ctx, pr)
				rec, err := NewRunStore(db).Get(ctx, pr.RunID)
				if err != nil || rec == nil {
					t.Fatalf("the accepted start did not run: %v", err)
				}
				if want, _ := effectivePendingTrigger(pr); rec.Output != tc.want || rec.Status != RunStatusCompleted || rec.TriggeredVia != want {
					t.Errorf("ran %q via %s, %s %s, want %q", rec.Output, rec.TriggeredVia, rec.Status, rec.ErrorMessage, tc.want)
				}
				if pinned := rec.PipelineVersion != nil && *rec.PipelineVersion == 1; pinned != (tc.level == "strict") {
					t.Errorf("ran version %v", rec.PipelineVersion)
				}
			})
		}
	}
}

// A pin does not reach a routine that the waiting one calls, also when the start
// was pinned as it was queued.
func TestStrictQueuedStartProtectsCalledRoutine(t *testing.T) {
	const caller = `'{"steps":[{"id":"call","type":"call_pipeline","pipeline_slug":"helper"}]}'`
	for _, via := range queuedStarts {
		for _, pin := range []string{"NULL", "1"} {
			t.Run(string(via)+"/pin "+pin, func(t *testing.T) {
				db, _, scheduler, _ := strictQueuedRig(t, "strict", via)
				goldenSeedTransformPipeline(t, db, "helper", "helper", "old")
				if _, err := db.Exec(`UPDATE pipelines SET definition_json=` + caller + ` WHERE slug<>'helper';
					UPDATE pipeline_versions SET definition_json=` + caller + ` WHERE pipeline_id=(SELECT pipeline_id FROM pending_runs);
					UPDATE pending_runs SET pinned_version=` + pin); err != nil {
					t.Fatal(err)
				}
				if err := saveAsStrictAgent(t, scheduler.pipelines, "helper"); !errors.Is(err, ErrRoutinePlanned) {
					t.Fatalf("the called routine changed: %v", err)
				}
				if _, err := db.Exec(`UPDATE pending_runs SET status='cancelled'`); err != nil {
					t.Fatal(err)
				}
				if err := saveAsStrictAgent(t, scheduler.pipelines, "helper"); err != nil {
					t.Fatalf("nothing waits any more: %v", err)
				}
			})
		}
	}
}

// A start that recovery gave up on never runs, so it protects nothing.
func TestStrictStartGivenUpByRecoveryHoldsNothing(t *testing.T) {
	db, _, scheduler, pr := strictQueuedRig(t, "strict", TriggeredViaWebhook)
	goldenSeedTransformPipeline(t, db, "helper", "helper", "old")
	if _, err := db.Exec(`UPDATE pipelines SET definition_json='{"steps":[{"id":"call","type":"call_pipeline","pipeline_slug":"helper"}]}' WHERE slug<>'helper';
		UPDATE pending_runs SET status='fired', run_id=NULL`); err != nil {
		t.Fatal(err)
	}
	// Claimed, and nobody knows yet whether it started.
	if err := saveAsStrictAgent(t, scheduler.pipelines, "helper"); !errors.Is(err, ErrRoutinePlanned) {
		t.Fatalf("the called routine changed: %v", err)
	}
	if err := RecoverPendingStartsAtBoot(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	var status, reason string
	if err := db.QueryRow(`SELECT status, reason_code FROM pending_runs`).Scan(&status, &reason); err != nil || status != "fired" || reason != "recovery_unknown" {
		t.Fatalf("after recovery: %s %s %v", status, reason, err)
	}
	for _, slug := range []string{"helper", pr.PipelineSlug} {
		if err := saveAsStrictAgent(t, scheduler.pipelines, slug); err != nil {
			t.Errorf("%s: %v", slug, err)
		}
	}
	var pin sql.NullInt64
	if err := db.QueryRow(`SELECT pinned_version FROM pending_runs`).Scan(&pin); err != nil || pin.Valid {
		t.Errorf("pinned a start that never runs: %v %v", pin, err)
	}
}

// strictQueuedRig queues a start without a pin, as a rule, a webhook or a page does.
func strictQueuedRig(t *testing.T, level string, via TriggeredVia) (*sql.DB, *PendingRunStore, *PipelineScheduler, PendingRun) {
	t.Helper()
	db, store, scheduler, sched, release := cronCapacityRig(t)
	release()
	if err := store.SoftDelete(t.Context(), sched.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO crews(id,workspace_id,name,slug,autonomy_level) VALUES('strict',?,'Strict','strict',?)`, goldenScheduleWS, level); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE pipelines SET author_crew_id='strict',definition_hash=(SELECT definition_hash FROM pipeline_versions WHERE pipeline_id=pipelines.id AND version=1) WHERE id=?`, sched.TargetPipelineID); err != nil {
		t.Fatal(err)
	}
	target, err := scheduler.pipelines.GetByID(t.Context(), sched.TargetPipelineID)
	if err != nil {
		t.Fatal(err)
	}
	pending := NewPendingRunStore(db)
	pr := PendingRun{ID: "start", WorkspaceID: goldenScheduleWS, PipelineID: target.ID, PipelineSlug: target.Slug, RunID: "queued-run",
		TriggeredVia: via, InputsJSON: sched.InputsJSON, FireAt: time.Now().Add(-time.Minute)}
	if via != "" && via != TriggeredViaManual {
		pr.TriggeredByID = "source"
	}
	if _, _, err := pending.Enqueue(t.Context(), pr); err != nil {
		t.Fatal(err)
	}
	return db, pending, scheduler, pr
}

func saveAsStrictAgent(t *testing.T, store *Store, slug string) error {
	t.Helper()
	in := validSaveInput(slug)
	in.WorkspaceID, in.ApprovedBy = goldenScheduleWS, ""
	in.Author = AuthorMeta{CrewID: "strict", Via: AuthoredViaAgent}
	in.DefinitionJSON = transformPipelineDef(slug, "new")
	in.Agent = &ScheduleAgent{Crew: "strict", Caller: "strict"}
	_, err := store.Save(t.Context(), in)
	return err
}
