package pipeline

import (
	"database/sql"
	"testing"
)

func TestScheduleAuthorsFollowAcceptedInputs(t *testing.T) {
	for _, window := range []string{"direct", "queued", "unlinked", "legacy unlinked", "unknown", "founder", "editor", "inputs", "target", "version"} {
		t.Run(window, func(t *testing.T) {
			ctx := t.Context()
			unlinked := window == "unlinked" || window == "legacy unlinked"
			db, store, scheduler, sched, release := cronCapacityRig(t)
			exec := func(q string, args ...any) {
				t.Helper()
				if _, err := db.Exec(q, args...); err != nil {
					t.Fatal(err)
				}
			}
			exec(`INSERT INTO users(id,email) VALUES('founder','a@example.test'),('editor','b@example.test'),('later','c@example.test')`)
			if window != "unknown" {
				exec(`INSERT INTO trigger_authors(kind,trigger_id,workspace_id,founder_user_id,editor_user_id,updated_at)
 VALUES('routine_schedule',?,?,'founder','editor','now')`, sched.ID, goldenScheduleWS)
			}
			due, err := store.listDueSchedules(ctx)
			if err != nil || len(due) != 1 {
				t.Fatalf("due schedules = %d, %v", len(due), err)
			}
			sched = due[0]
			edit := func() {
				exec(`UPDATE pipeline_schedules SET inputs_json='{"message":"later"}' WHERE id=?`, sched.ID)
				exec(`INSERT OR REPLACE INTO trigger_authors(kind,trigger_id,workspace_id,founder_user_id,editor_user_id,updated_at)
 VALUES('routine_schedule',?,?,'later','later','now')`, sched.ID, goldenScheduleWS)
			}
			switch window {
			case "founder":
				exec(`UPDATE trigger_authors SET founder_user_id='later' WHERE trigger_id=?`, sched.ID)
			case "editor":
				exec(`UPDATE trigger_authors SET editor_user_id='later' WHERE trigger_id=?`, sched.ID)
			case "inputs":
				exec(`UPDATE pipeline_schedules SET inputs_json='{}' WHERE id=?`, sched.ID)
			case "target":
				goldenSeedTransformPipeline(t, db, "other", "other", "other")
				exec(`UPDATE pipeline_schedules SET target_pipeline_id='other' WHERE id=?`, sched.ID)
			case "version":
				exec(`UPDATE pipeline_schedules SET target_pipeline_version=NULL WHERE id=?`, sched.ID)
			case "unlinked", "legacy unlinked":
				// Edit after acceptance to check the copy used when linking fails.
			default:
				edit()
			}
			if window != "queued" && !unlinked {
				release()
			}
			scheduler.fireOne(ctx, sched)
			check := func(kind, id string) {
				t.Helper()
				var founder, editor sql.NullString
				if err := db.QueryRow(`SELECT founder_user_id,editor_user_id FROM run_trigger_authors WHERE run_kind=? AND run_ref=?`, kind, id).Scan(&founder, &editor); err != nil && err != sql.ErrNoRows {
					t.Fatal(err)
				}
				if !unlinked {
					if founder.Valid || editor.Valid {
						t.Errorf("%s inferred unknown authors from a later edit", kind)
					}
				} else if founder.String != "founder" || editor.String != "editor" {
					t.Errorf("%s got %q and %q, want founder and editor", kind, founder.String, editor.String)
				}
			}
			if window == "queued" || unlinked {
				release()
				if window == "legacy unlinked" {
					exec(`UPDATE pending_runs SET due_at=NULL`)
				}
				if unlinked {
					edit()
				}
				pending := NewPendingRunStore(db)
				rows, err := pending.ListPending(ctx, goldenScheduleWS, 10)
				if err != nil || len(rows) != 1 {
					t.Fatalf("pending = %d, %v", len(rows), err)
				}
				check("pending", rows[0].ID)
				exec(`CREATE TRIGGER reject_link BEFORE UPDATE OF fired_run_id ON pending_runs
 WHEN NEW.fired_run_id <> '' BEGIN SELECT RAISE(ABORT,'link unavailable'); END`)
				NewPendingRunDispatcher(pending, scheduler.executor, nil).fireOne(ctx, rows[0])
				got, err := pending.Get(ctx, goldenScheduleWS, rows[0].ID)
				if err != nil || got.FiredRunID != "" {
					t.Fatalf("expected failed link, %v", err)
				}
			}
			var id, output string
			if err := db.QueryRow(`SELECT id,output FROM pipeline_runs WHERE pipeline_id=?`, sched.TargetPipelineID).Scan(&id, &output); err != nil {
				t.Fatal(err)
			}
			if output != "queued-cron-result" {
				t.Fatalf("executed output = %q", output)
			}
			check("routine", id)
		})
	}
}
