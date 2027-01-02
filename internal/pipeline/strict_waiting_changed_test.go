package pipeline

import (
	"errors"
	"testing"
)

// A person changes the schedule while its occurrence waits. The later save by
// an agent must still not decide what that occurrence runs.
func TestWaitingOccurrenceAfterAPersonChangedTheSchedule(t *testing.T) {
	t.Run("called routines", testWaitingCalls)
	for name, change := range map[string]string{
		"before upgrade":           `UPDATE pipeline_schedules SET target_pipeline_version=1 WHERE id=?`,
		"control, nothing changed": `UPDATE pipeline_schedules SET updated_at=updated_at WHERE id=?`,
		"pinned by a person":       `UPDATE pipeline_schedules SET target_pipeline_version=1 WHERE id=?`,
		"another target":           `UPDATE pipeline_schedules SET target_pipeline_id='other' WHERE id=?`,
		"deleted":                  `UPDATE pipeline_schedules SET deleted_at='2026-12-28T00:00:00Z',enabled=0 WHERE id=?`,
	} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			db, store, scheduler, sched, release := cronCapacityRig(t)
			goldenSeedTransformPipeline(t, db, "other", "other", "other")
			for _, q := range []string{
				`INSERT INTO crews(id,workspace_id,name,slug,autonomy_level) VALUES('strict','` + goldenScheduleWS + `','Strict','strict','strict')`,
				`UPDATE pipelines SET author_crew_id='strict',definition_hash=(SELECT definition_hash FROM pipeline_versions WHERE pipeline_id=pipelines.id AND version=1) WHERE id='` + sched.TargetPipelineID + `'`,
				`UPDATE pipeline_schedules SET target_pipeline_version=NULL WHERE id='` + sched.ID + `'`,
			} {
				if _, err := db.Exec(q); err != nil {
					t.Fatal(err)
				}
			}
			sched, err := store.GetByID(ctx, sched.ID)
			if err != nil {
				t.Fatal(err)
			}
			target, err := scheduler.pipelines.GetByID(ctx, sched.TargetPipelineID)
			if err != nil {
				t.Fatal(err)
			}
			if name == "before upgrade" {
				// Already waiting at upgrade, without a pin or occurrence timestamp.
				if _, err := db.Exec(`INSERT INTO pending_runs(id,workspace_id,pipeline_id,pipeline_slug,run_id,triggered_via,triggered_by_id,inputs_json,fire_at,status,created_at,updated_at)
					VALUES ('legacy',?,?,?,'legacy-run','schedule',?,?,'2026-01-01T00:00:00Z','pending','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z')`,
					goldenScheduleWS, target.ID, target.Slug, sched.ID, sched.InputsJSON); err != nil {
					t.Fatal(err)
				}
			} else {
				scheduler.fireOne(ctx, sched) // waits for the busy slot
			}
			pending := NewPendingRunStore(db)
			rows, err := pending.ListPending(ctx, goldenScheduleWS, 10)
			if err != nil || len(rows) != 1 {
				t.Fatalf("waiting starts: %d, %v", len(rows), err)
			}
			if _, err := db.Exec(change, sched.ID); err != nil {
				t.Fatal(err)
			}
			in := validSaveInput(target.Slug)
			in.WorkspaceID = goldenScheduleWS
			in.Author = AuthorMeta{CrewID: "strict", Via: AuthoredViaAgent}
			in.ApprovedBy = ""
			in.DefinitionJSON = transformPipelineDef(target.Slug, "new")
			in.Agent = &ScheduleAgent{Crew: "strict", Caller: "strict"}
			if _, err := scheduler.pipelines.Save(ctx, in); err != nil {
				t.Fatalf("the save was refused: %v", err)
			}
			release()
			NewPendingRunDispatcher(pending, scheduler.executor, nil).fireOne(ctx, rows[0])
			rec, err := NewRunStore(db).Get(ctx, rows[0].RunID)
			if err != nil || rec == nil {
				t.Fatalf("nothing ran: %v", err)
			}
			if rec.PipelineVersion == nil || *rec.PipelineVersion != 1 || rec.Output != "queued-cron-result" {
				v := 0
				if rec.PipelineVersion != nil {
					v = *rec.PipelineVersion
				}
				t.Errorf("the waiting occurrence ran version %d with output %q, status %s", v, rec.Output, rec.Status)
			}
		})
	}
}

// A waiting recipe can still call another crew's routine after its schedule
// disappears. Follow the selected archive even when head no longer calls it.
func testWaitingCalls(t *testing.T) {
	for _, selection := range []string{"head", "archive"} {
		t.Run(selection, func(t *testing.T) {
			ctx := t.Context()
			db, store, scheduler, sched, release := cronCapacityRig(t)
			scheduler.fireOne(ctx, sched)
			release()
			if err := store.SoftDelete(ctx, sched.ID); err != nil {
				t.Fatal(err)
			}
			goldenSeedTransformPipeline(t, db, "helper", "helper", "original")
			goldenSeedTransformPipeline(t, db, "middle", "middle", "unused")
			mustExec(t, db, `INSERT INTO crews(id,workspace_id,name,slug,autonomy_level) VALUES('strict','ws_golden_sched','Strict','strict','strict'),('other','ws_golden_sched','Other','other','guided');
 UPDATE pipelines SET author_crew_id='strict' WHERE id='cron-capacity-pipeline';
 UPDATE pipelines SET author_crew_id='other' WHERE id='helper';
 UPDATE pipelines SET definition_json='{"steps":[{"id":"call","type":"call_pipeline","pipeline_slug":"helper"}]}' WHERE id='middle'`)
			const calls = `{"steps":[{"id":"call","type":"call_pipeline","pipeline_slug":"middle"}]}`
			if selection == "head" {
				mustExec(t, db, `UPDATE pending_runs SET pinned_version=NULL`)
				if _, err := db.Exec(`UPDATE pipelines SET definition_json=? WHERE id=?`, calls, sched.TargetPipelineID); err != nil {
					t.Fatal(err)
				}
			} else {
				if _, err := db.Exec(`UPDATE pipeline_versions SET definition_json=? WHERE pipeline_id=? AND version=1`, calls, sched.TargetPipelineID); err != nil {
					t.Fatal(err)
				}
			}
			in := validSaveInput("helper")
			in.WorkspaceID = goldenScheduleWS
			in.Author = AuthorMeta{CrewID: "other", Via: AuthoredViaAgent}
			in.ApprovedBy = ""
			in.DefinitionJSON = transformPipelineDef("helper", "new")
			in.Agent = &ScheduleAgent{Crew: "other", Caller: "other"}
			if _, err := scheduler.pipelines.Save(ctx, in); !errors.Is(err, ErrRoutinePlanned) {
				t.Fatalf("save of a transitive dependency: %v, want ErrRoutinePlanned", err)
			}
		})
	}
}
