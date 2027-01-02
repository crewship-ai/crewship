package pipeline

import (
	"encoding/json"
	"testing"
)

// "Run now" reads the inputs and the version of a schedule before the run is
// admitted, as the scheduler does. An edit in between must not put the later
// editor's name on what the earlier one wrote.
func TestRunNowAuthorsFollowItsInputs(t *testing.T) {
	for _, window := range []string{"control", "edited", "late pin"} {
		t.Run(window, func(t *testing.T) {
			ctx := t.Context()
			db, store, scheduler, sched, release := cronCapacityRig(t)
			release()
			exec := func(q string, args ...any) {
				t.Helper()
				if _, err := db.Exec(q, args...); err != nil {
					t.Fatal(err)
				}
			}
			exec(`INSERT INTO users(id,email) VALUES('founder','a@example.test'),('editor','b@example.test'),('later','c@example.test')`)
			exec(`INSERT INTO trigger_authors(kind,trigger_id,workspace_id,founder_user_id,editor_user_id,updated_at)
 VALUES('routine_schedule',?,?,'founder','editor','now')`, sched.ID, goldenScheduleWS)
			if window == "late pin" {
				exec(`UPDATE pipeline_schedules SET target_pipeline_version=NULL WHERE id=?`, sched.ID)
				exec(`UPDATE pipelines SET definition_json=? WHERE id=?`, transformPipelineDef("cron-capacity", "head"), sched.TargetPipelineID)
			}
			read, err := store.GetByID(ctx, sched.ID)
			if err != nil {
				t.Fatal(err)
			}
			var inputs map[string]any
			if read.InputsJSON != "" {
				if err := json.Unmarshal([]byte(read.InputsJSON), &inputs); err != nil {
					t.Fatal(err)
				}
			}
			if window == "edited" {
				exec(`UPDATE pipeline_schedules SET inputs_json='{"other":"value"}' WHERE id=?`, sched.ID)
				exec(`UPDATE trigger_authors SET editor_user_id='later' WHERE trigger_id=?`, sched.ID)
			}
			if window == "late pin" {
				exec(`UPDATE pipeline_schedules SET target_pipeline_version=1 WHERE id=?`, sched.ID)
			}
			// The same start as PipelineHandler.RunSchedule makes.
			res, err := scheduler.executor.Run(ctx, (RunInput{
				PipelineID: read.TargetPipelineID, WorkspaceID: goldenScheduleWS, Inputs: inputs,
				PinnedVersion: read.TargetPipelineVersion, Mode: ModeRun,
				TriggeredVia: TriggeredViaSchedule, TriggeredByID: read.ID, ArtifactScheduleID: read.ID,
			}).WithScheduleOrigin(read))
			if err != nil || res == nil || res.RunID == "" {
				t.Fatalf("run now = %+v, %v", res, err)
			}
			if res.Output != "queued-cron-result" {
				t.Fatalf("expected v1 inputs, got %q", res.Output)
			}
			checkCronAuthors(t, db, "routine", res.RunID, window == "control")
		})
	}
}
