package pipeline

import (
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/database"
	"github.com/crewship-ai/crewship/internal/quiesce"
	"github.com/crewship-ai/crewship/internal/testutil"
)

// Once the hold on routines is lifted, a restored database starts each time of
// a schedule at most once: not when it ran after the snapshot, and not when the
// server stopped after the start and before the schedule moved on.
func TestRestoredSnapshotRepeatsNoTimeOfASchedule(t *testing.T) {
	for _, hold := range []string{quiesce.HoldRoutines, quiesce.HoldAll} {
		t.Run(hold, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "crewship.db")
			db := testutil.MigratedDBAt(t, path)
			exec := func(query string, args ...any) {
				t.Helper()
				if _, err := db.Exec(query, args...); err != nil {
					t.Fatal(err)
				}
			}
			scheduler := func(db *database.DB) *PipelineScheduler {
				pipelines := NewStore(db.DB)
				run := NewExecutor(pipelines, NewResolver(db.DB), newMockRunner(), nil).WithRunStore(NewRunStore(db.DB)).WithIdempotencyStore(NewIdempotencyStore(db.DB))
				return NewPipelineScheduler(NewScheduleStore(db.DB), pipelines, run, slog.New(slog.NewTextHandler(io.Discard, nil)))
			}
			exec(`INSERT INTO workspaces(id,name,slug) VALUES(?,'Team','team')`, goldenScheduleWS)
			goldenSeedTransformPipeline(t, db.DB, "p1", "routine", "done")
			today := time.Now().UTC().Truncate(24 * time.Hour)
			day := func(n int) time.Time { return today.AddDate(0, 0, n) }
			add := func(id string, next time.Time, policy string) {
				goldenInsertSchedule(t, db.DB, goldenScheduleRow{ID: id, TargetPipelineID: "p1", CronExpr: "0 0 * * *", NextRunAt: next, CatchupPolicy: policy})
			}
			add("ran", day(-1), CatchupOnce)
			add("stopped", day(-1), CatchupOnce)
			add("part", day(-3), CatchupAll)
			add("missed", day(-1), CatchupOnce)
			add("future", day(1), CatchupOnce)
			// It is due in the snapshot, and today's server did not get to it.
			snapshot := path + ".pre-migrate-v1-to-v2-20261227T000000Z.bak"
			exec(`VACUUM INTO '` + strings.ReplaceAll(snapshot, "'", "''") + `'`)
			exec(`UPDATE pipeline_schedules SET enabled=0 WHERE id='missed'`)

			scheduler(db).tick(t.Context())
			var ran string
			if err := db.QueryRow(`SELECT group_concat(id,' ') FROM (SELECT triggered_by_id||':'||count(*) id FROM pipeline_runs GROUP BY triggered_by_id ORDER BY 1)`).Scan(&ran); err != nil || ran != "part:4 ran:1 stopped:1" {
				t.Fatalf("before the restore ran %q, %v", ran, err)
			}
			// The server stopped after the start, before the schedule moved on.
			move := func(id string, next time.Time) {
				exec(`UPDATE pipeline_schedules SET next_run_at=? WHERE id=?`, tsformatForTest(next), id)
			}
			move("stopped", day(-1))
			move("part", day(-1)) // two done, the third started, today's not
			exec(`DELETE FROM pipeline_runs WHERE triggered_by_id='part' AND due_at>=?`, day(0).Format("2006-01-02"))
			exec(`DELETE FROM pipeline_run_idempotency WHERE idempotency_key=?`, ScheduledFireIdempotencyKey("sched", "part", day(0).Format(time.RFC3339)))
			exec(`UPDATE pipeline_schedules SET enabled=1 WHERE id='missed'`)
			exec(`INSERT INTO instance_holds(key,reason) VALUES(?,'by hand')`, hold)
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			if _, err := database.RestoreSnapshotReport(path, snapshot); err != nil {
				t.Fatal(err)
			}
			restored, err := database.Open("file:" + path)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = restored.Close() })

			previous := quiesce.DefaultHolds().List()
			t.Cleanup(func() { quiesce.DefaultHolds().Replace(previous) })
			quiesce.DefaultHolds().Replace([]quiesce.Hold{{Key: hold}})
			s := scheduler(restored)
			s.SetLeaderGate(quiesce.SchedulerGate(nil))
			started := func() string {
				t.Helper()
				var list string
				if err := restored.QueryRow(`SELECT COALESCE(group_concat(x,' '),'') FROM (SELECT triggered_by_id||':'||substr(due_at,1,10) x FROM pipeline_runs ORDER BY 1)`).Scan(&list); err != nil {
					t.Fatal(err)
				}
				return list
			}
			s.tick(t.Context())
			if got := started(); got != "" {
				t.Fatalf("on hold started %s", got)
			}
			quiesce.DefaultHolds().Replace(nil)
			s.tick(t.Context())
			s.tick(t.Context())
			date := func(n int) string { return day(n).Format("2006-01-02") }
			if want := fmt.Sprintf("missed:%s part:%s", date(-1), date(0)); started() != want {
				t.Fatalf("after the hold started %q, want only what did not run: %q", started(), want)
			}
			var waiting int
			if err := restored.QueryRow(`SELECT count(*) FROM pipeline_schedules WHERE enabled=1 AND next_run_at=?`, tsformatForTest(day(1))).Scan(&waiting); err != nil || waiting != 5 {
				t.Fatalf("%d schedules wait for tomorrow, want 5: %v", waiting, err)
			}
		})
	}
}

// The older server picks what is due by comparing texts. A restored time is
// written so that it starts at its instant, however it was written before. A
// schedule changed since the snapshot does not start again, not after another
// start of the server either, and catches nothing up once it is switched on.
func TestRestoredSnapshotRepeatsNoChangedSchedule(t *testing.T) {
	path := filepath.Join(t.TempDir(), "crewship.db")
	db := testutil.MigratedDBAt(t, path)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO workspaces(id,name,slug) VALUES(?,'Team','team')`, goldenScheduleWS)
	for _, id := range []string{"p1", "p2", "check"} {
		goldenSeedTransformPipeline(t, db.DB, id, id, "done")
	}
	now := time.Now().UTC().Truncate(time.Second)
	past := now.Add(-time.Hour)
	add := func(id, pipeline string) {
		goldenInsertSchedule(t, db.DB, goldenScheduleRow{ID: id, TargetPipelineID: pipeline, CronExpr: "0 0 1 1 *", NextRunAt: past})
	}
	changes := map[string]string{
		"target_pipeline_version": "1", "cron_expr": "'0 0 2 1 *'", "timezone": "'Europe/Prague'", "inputs_json": `'{"a":1}'`, "catchup_policy": "'all'",
		"spread_seconds": "60", "spread_offset_seconds": "1", "wake_pipeline_id": "'check'", "wake_inputs_json": `'{"a":1}'`, "wake_fail_closed": "1",
		"max_consecutive_failures": "9", "creator_set_at": "'2026-12-20'",
	}
	for column := range changes {
		add(column, "p1")
	}
	add("routine", "p2")
	add("same", "p1")
	// In UTC-5 a time in one hour reads like one four hours ago, in UTC+5 a time
	// that has passed reads like one still to come.
	west, east := time.FixedZone("", -5*3600), time.FixedZone("", 5*3600)
	for _, id := range []string{"old-early", "old-due", "new-early", "new-due"} {
		add(id, "p1")
	}
	write := func(id string, at time.Time) {
		exec(`UPDATE pipeline_schedules SET next_run_at=? WHERE id=?`, at.Format(time.RFC3339), id)
	}
	write("old-early", now.Add(time.Hour).In(west))
	write("old-due", now.In(east))
	snapshot := path + ".pre-migrate-v1-to-v2-20261227T000000Z.bak"
	exec(`VACUUM INTO '` + strings.ReplaceAll(snapshot, "'", "''") + `'`)
	write("new-early", now.Add(time.Hour).In(west))
	write("new-due", now.In(east))
	for column, value := range changes {
		exec(`UPDATE pipeline_schedules SET ` + column + `=` + value + ` WHERE id='` + column + `'`)
	}
	exec(`UPDATE pipelines SET definition_hash='changed' WHERE id='p2'`)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := database.RestoreSnapshotReport(path, snapshot); err != nil {
		t.Fatal(err)
	}
	const want = "new-due old-due same"
	for range 2 { // the second time as after another start
		restored, err := database.Open("file:" + path)
		if err != nil {
			t.Fatal(err)
		}
		pipelines := NewStore(restored.DB)
		run := NewExecutor(pipelines, NewResolver(restored.DB), newMockRunner(), nil).WithRunStore(NewRunStore(restored.DB)).WithIdempotencyStore(NewIdempotencyStore(restored.DB))
		store := NewScheduleStore(restored.DB)
		s := NewPipelineScheduler(store, pipelines, run, slog.New(slog.NewTextHandler(io.Discard, nil)))
		started := func() string {
			t.Helper()
			var list string
			if err := restored.QueryRow(`SELECT COALESCE(group_concat(x,' '),'') FROM (SELECT triggered_by_id x FROM pipeline_runs WHERE triggered_via='schedule' ORDER BY 1)`).Scan(&list); err != nil {
				t.Fatal(err)
			}
			return list
		}
		s.tick(t.Context())
		s.tick(t.Context())
		if got := started(); got != want {
			t.Fatalf("started %q, want %q", got, want)
		}
		if _, err := store.Save(t.Context(), SaveScheduleInput{ID: "inputs_json", WorkspaceID: goldenScheduleWS, Name: "again", TargetPipelineID: "p1", CronExpr: "0 0 1 1 *", Timezone: "UTC", Enabled: true}); err != nil {
			t.Fatal(err)
		}
		s.tick(t.Context())
		if got := started(); got != want {
			t.Fatalf("switched on again started %q, want %q", got, want)
		}
		if err := restored.Close(); err != nil {
			t.Fatal(err)
		}
	}
}
