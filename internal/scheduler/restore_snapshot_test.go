package scheduler

import (
	"database/sql"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/database"
	"github.com/crewship-ai/crewship/internal/quiesce"
)

// Once the hold on routines is lifted, a restored database accepts no time of
// an agent's schedule that was accepted after the snapshot. The next one runs.
func TestRestoredSnapshotRepeatsNoTimeOfAnAgent(t *testing.T) {
	for _, hold := range []string{quiesce.HoldRoutines, quiesce.HoldAll} {
		t.Run(hold, func(t *testing.T) {
			db, _ := dueFixture(t)
			exec := func(query string, args ...any) {
				t.Helper()
				if _, err := db.Exec(query, args...); err != nil {
					t.Fatal(err)
				}
			}
			seedAgent(t, db, "a2", "eve", "Eve", "crew1", "ws1", "0 12 * * *", "prompt", true)
			for _, id := range []string{"cron", "prompt", "west", "east"} {
				seedAgent(t, db, id, id, id, "crew1", "ws1", "0 12 * * *", "prompt", true)
			}
			exec(`UPDATE agents SET schedule_cron='0 12 * * *',schedule_next_run=?`, acceptanceDue)
			// Half an hour from now, and half an hour ago, written in other zones.
			exec(`UPDATE agents SET schedule_next_run='2026-09-22T07:37:30-05:00' WHERE id='west'`)
			exec(`UPDATE agents SET schedule_next_run='2026-09-22T16:37:30+05:00' WHERE id='east'`)
			now := acceptanceNow
			start := func(db *sql.DB) *Scheduler {
				s := newTestScheduler(db, &mockResolver{}, nil, nil)
				configureDurableCron(t, s, db)
				s.ctx = t.Context()
				s.nowFn = func() time.Time { return now }
				return s
			}
			accepted := func(db *sql.DB) string {
				t.Helper()
				var list string
				if err := db.QueryRow(`SELECT COALESCE(group_concat(x,' '),'') FROM (SELECT agent_id||':'||substr(source_ref,1,10) x FROM work_items WHERE source='schedule' ORDER BY 1)`).Scan(&list); err != nil {
					t.Fatal(err)
				}
				return list
			}
			var path string
			if err := db.QueryRow(`SELECT file FROM pragma_database_list WHERE name='main'`).Scan(&path); err != nil {
				t.Fatal(err)
			}
			snapshot := path + ".pre-migrate-v1-to-v2-20261227T000000Z.bak"
			exec(`VACUUM INTO '` + strings.ReplaceAll(snapshot, "'", "''") + `'`)
			exec(`UPDATE agents SET schedule_enabled=0 WHERE id!='a1'`) // today's server did not get to it
			start(db).acceptOverdue()
			if got := accepted(db); got != "a1:2026-09-22" {
				t.Fatalf("before the restore accepted %q", got)
			}
			exec(`UPDATE agents SET schedule_enabled=1`)
			exec(`UPDATE agents SET schedule_cron='0 11 * * *' WHERE id='cron'`)
			exec(`UPDATE agents SET schedule_prompt='changed' WHERE id='prompt'`)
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
			s := start(restored.DB)
			s.SetLeaderGate(quiesce.SchedulerGate(nil))
			s.acceptOverdue()
			if got := accepted(restored.DB); got != "" {
				t.Fatalf("on hold accepted %s", got)
			}
			quiesce.DefaultHolds().Replace(nil)
			s.acceptOverdue()
			s = start(restored.DB) // as after another start
			if err := s.InitializeMissingCursors(t.Context(), now); err != nil {
				t.Fatal(err)
			}
			s.acceptOverdue()
			if got := accepted(restored.DB); got != "a2:2026-09-22 east:2026-09-22" {
				t.Fatalf("after the hold accepted %q, want only the time that did not run", got)
			}
			now = now.AddDate(0, 0, 1)
			s.acceptOverdue()
			if got := accepted(restored.DB); got != "a1:2026-09-23 a2:2026-09-22 a2:2026-09-23 east:2026-09-22 east:2026-09-23 west:2026-09-22" {
				t.Fatalf("the next day accepted %q", got)
			}
		})
	}
}
