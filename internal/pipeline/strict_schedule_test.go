package pipeline

import (
	"context"
	"testing"
	"time"
)

type beforePendingStart struct {
	runExecutor
	before func()
}

func (e beforePendingStart) Run(ctx context.Context, in RunInput) (*RunResult, error) {
	e.before()
	return e.runExecutor.Run(ctx, in)
}

func TestStrictScheduleKeepsAcceptedVersion(t *testing.T) {
	for _, window := range []string{"loaded", "enqueue", "waiting", "claimed"} {
		t.Run(window, func(t *testing.T) {
			ctx := t.Context()
			db, store, scheduler, sched, release := cronCapacityRig(t)
			if _, err := db.Exec(`INSERT INTO crews(id,workspace_id,name,slug,autonomy_level) VALUES('strict',?,'Strict','strict','strict')`, goldenScheduleWS); err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec(`UPDATE pipelines SET author_crew_id='strict',definition_hash=(SELECT definition_hash FROM pipeline_versions WHERE pipeline_id=pipelines.id AND version=1) WHERE id=?`, sched.TargetPipelineID); err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec(`UPDATE pipeline_schedules SET target_pipeline_version=NULL WHERE id=?`, sched.ID); err != nil {
				t.Fatal(err)
			}
			sched, err := store.GetByID(ctx, sched.ID)
			if err != nil {
				t.Fatal(err)
			}
			target, err := scheduler.pipelines.GetByID(ctx, sched.TargetPipelineID)
			if err != nil {
				t.Fatal(err)
			}
			save := func() {
				in := validSaveInput(target.Slug)
				in.WorkspaceID = goldenScheduleWS
				in.Author = AuthorMeta{CrewID: "strict", Via: AuthoredViaAgent}
				in.ApprovedBy = ""
				in.DefinitionJSON = transformPipelineDef(target.Slug, "new")
				in.Agent = &ScheduleAgent{Crew: "strict", Caller: "strict"}
				if _, err := scheduler.pipelines.Save(ctx, in); err != nil {
					t.Fatal(err)
				}
				if in.Agent.Pinned == nil || in.Agent.Pinned.Version != 1 {
					t.Fatal("expected schedule pinned to v1")
				}
			}
			var runID string
			if window == "loaded" {
				save()
				release()
				scheduler.fireOne(ctx, sched)
				updated, err := store.GetByID(ctx, sched.ID)
				if err != nil {
					t.Fatal(err)
				}
				runID = updated.LastRunID
				// An ordinary manual run still selects head independently of the schedule.
				manual, err := scheduler.executor.Run(ctx, RunInput{
					Mode: ModeRun, WorkspaceID: goldenScheduleWS, PipelineID: target.ID,
					TriggeredVia: TriggeredViaManual,
				})
				if err != nil || manual == nil || manual.Output != "new" {
					t.Fatalf("manual run must still select head: %v, %v", manual, err)
				}
			} else {
				if window == "enqueue" {
					save()
					if err := scheduler.queueScheduledOccurrence(ctx, sched, target, RunInput{IdempotencyKey: "stale", DueAt: sched.NextRunAt}, scheduler.now().Add(time.Minute), 0); err != nil {
						t.Fatal(err)
					}
				} else {
					scheduler.fireOne(ctx, sched)
				}
				release()
				pending := NewPendingRunStore(db)
				rows, err := pending.ListPending(ctx, goldenScheduleWS, 10)
				if err != nil || len(rows) != 1 {
					t.Fatalf("waiting starts: %d, %v", len(rows), err)
				}
				var executor runExecutor = scheduler.executor
				if window == "waiting" {
					save()
				}
				if window == "claimed" {
					executor = beforePendingStart{executor, save}
				}
				NewPendingRunDispatcher(pending, executor, nil).fireOne(ctx, rows[0])
				row, err := pending.Get(ctx, goldenScheduleWS, rows[0].ID)
				if err != nil {
					t.Fatal(err)
				}
				if row.PinnedVersion == nil || *row.PinnedVersion != 1 {
					t.Error("accepted occurrence lost its pin")
				}
				runID = rows[0].RunID
			}
			rec, err := NewRunStore(db).Get(ctx, runID)
			if err != nil {
				t.Fatal(err)
			}
			if rec.PipelineVersion == nil || *rec.PipelineVersion != 1 || rec.DefinitionHash != target.DefinitionHash || rec.Output != "queued-cron-result" {
				t.Errorf("want pinned v1, got version %v output %q status %s", rec.PipelineVersion, rec.Output, rec.Status)
			}
		})
	}
}
