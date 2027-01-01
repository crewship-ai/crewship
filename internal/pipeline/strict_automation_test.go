package pipeline

import (
	"database/sql"
	"errors"
	"testing"
	"time"
)

// An agent of a strict crew saves a new version while a start that an
// automation rule has already queued still waits.
func TestStrictAutomationKeepsAcceptedVersion(t *testing.T) {
	for _, tc := range []struct{ name, level, window, want string }{
		{"waiting", "strict", "waiting", "queued-cron-result"},
		{"claimed", "strict", "claimed", "queued-cron-result"},
		{"a crew that is not strict", "guided", "waiting", "new"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			db, pending, scheduler, pr := strictAutomationRig(t, tc.level)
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
			if rec.Output != tc.want || rec.Status != RunStatusCompleted || rec.TriggeredVia != TriggeredViaAutomation {
				t.Errorf("ran %q via %s, %s %s, want %q", rec.Output, rec.TriggeredVia, rec.Status, rec.ErrorMessage, tc.want)
			}
			if pinned := rec.PipelineVersion != nil && *rec.PipelineVersion == 1; pinned != (tc.level == "strict") {
				t.Errorf("ran version %v", rec.PipelineVersion)
			}
		})
	}
}

// A pin does not reach a routine that the waiting one calls.
func TestStrictAutomationProtectsCalledRoutine(t *testing.T) {
	db, _, scheduler, _ := strictAutomationRig(t, "strict")
	goldenSeedTransformPipeline(t, db, "helper", "helper", "old")
	if _, err := db.Exec(`UPDATE pipelines SET definition_json='{"steps":[{"id":"call","type":"call_pipeline","pipeline_slug":"helper"}]}' WHERE slug<>'helper'`); err != nil {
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
}

// strictAutomationRig queues a start the way automation.Registry does: no pin.
func strictAutomationRig(t *testing.T, level string) (*sql.DB, *PendingRunStore, *PipelineScheduler, PendingRun) {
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
	pr := PendingRun{ID: "start", WorkspaceID: goldenScheduleWS, PipelineID: target.ID, PipelineSlug: target.Slug, RunID: "automation-run",
		TriggeredVia: TriggeredViaAutomation, TriggeredByID: "rule", InputsJSON: sched.InputsJSON, FireAt: time.Now().Add(-time.Minute)}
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
