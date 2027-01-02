package pipeline

import (
	"database/sql"
	"testing"
)

// A version chosen after inputs were read cannot be attributed solely to
// the earlier editor. Without proof of both contributors, deny approval.
func TestScheduleEditorIsWhoChoseTheVersion(t *testing.T) {
	for _, window := range []string{"control", "direct", "queued"} {
		t.Run(window, func(t *testing.T) {
			ctx := t.Context()
			db, store, scheduler, sched, release := cronCapacityRig(t)
			exec := func(q string, args ...any) {
				t.Helper()
				if _, err := db.Exec(q, args...); err != nil {
					t.Fatal(err)
				}
			}
			exec(`INSERT INTO users(id,email) VALUES('founder','a@example.test'),('editor','b@example.test'),('later','c@example.test')`)
			exec(`INSERT INTO trigger_authors(kind,trigger_id,workspace_id,founder_user_id,editor_user_id,updated_at)
 VALUES('routine_schedule',?,?,'founder','editor','now')`, sched.ID, goldenScheduleWS)
			exec(`UPDATE pipeline_schedules SET target_pipeline_version=NULL WHERE id=?`, sched.ID)
			exec(`UPDATE pipelines SET definition_json=? WHERE id=?`, transformPipelineDef("cron-capacity", "head"), sched.TargetPipelineID)
			due, err := store.listDueSchedules(ctx)
			if err != nil || len(due) != 1 {
				t.Fatalf("due schedules = %d, %v", len(due), err)
			}
			if window != "control" {
				exec(`UPDATE pipeline_schedules SET target_pipeline_version=1 WHERE id=?`, sched.ID)
				exec(`UPDATE trigger_authors SET editor_user_id='later' WHERE trigger_id=?`, sched.ID)
			}
			if window != "queued" {
				release()
			}
			scheduler.fireOne(ctx, due[0])
			if window == "queued" {
				release()
				pending := NewPendingRunStore(db)
				rows, err := pending.ListPending(ctx, goldenScheduleWS, 10)
				if err != nil {
					t.Fatal(err)
				}
				if len(rows) != 1 {
					t.Fatalf("waiting starts = %d", len(rows))
				}
				checkCronAuthors(t, db, "pending", rows[0].ID, false)
				NewPendingRunDispatcher(pending, scheduler.executor, nil).fireOne(ctx, rows[0])
			}
			var id, output string
			var version sql.NullInt64
			if err := db.QueryRow(`SELECT id,output,pipeline_version FROM pipeline_runs WHERE pipeline_id=?`, sched.TargetPipelineID).Scan(&id, &output, &version); err != nil {
				t.Fatal(err)
			}
			if window == "control" {
				if output != "head" || version.Valid {
					t.Fatalf("expected head, got %q and %v", output, version)
				}
			} else if version.Int64 != 1 || output != "queued-cron-result" {
				t.Fatalf("expected pinned version 1, got %q and %v", output, version)
			}
			checkCronAuthors(t, db, "routine", id, window == "control")
		})
	}
}

func checkCronAuthors(t *testing.T, db *sql.DB, kind, id string, known bool) {
	t.Helper()
	var founder, editor sql.NullString
	if err := db.QueryRow(`SELECT founder_user_id,editor_user_id FROM run_trigger_authors WHERE run_kind=? AND run_ref=?`, kind, id).Scan(&founder, &editor); err != nil {
		t.Fatal(err)
	}
	if known {
		if founder.String != "founder" || editor.String != "editor" {
			t.Errorf("%s lost its authors", kind)
		}
	} else if founder.Valid || editor.Valid {
		t.Errorf("%s has conflicting contributions but names %q and %q", kind, founder.String, editor.String)
	}
}
