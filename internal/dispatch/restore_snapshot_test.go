package dispatch

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/database"
	"github.com/crewship-ai/crewship/internal/quiesce"
	"github.com/crewship-ai/crewship/internal/work"
)

// The queue of a restored database starts nothing while it is on hold. When an
// administrator lifts the hold it starts the work that waits as it did in the
// snapshot, and nothing that was cancelled, done or tried since.
func TestRestoredSnapshotRunsOnlyUnchangedWork(t *testing.T) {
	for _, hold := range []string{quiesce.HoldQueue, quiesce.HoldAll} {
		t.Run(hold, func(t *testing.T) {
			h := newHarness(t)
			ids := map[string]string{}
			for _, name := range []string{"cancelled", "done", "tried", "gone", "kept", "second"} {
				ids[name] = h.acceptFor(name, name).WorkID
			}
			exec := func(query string, args ...any) {
				t.Helper()
				if _, err := h.db.Exec(query, args...); err != nil {
					t.Fatal(err)
				}
			}
			// One attempt is over in the snapshot and the work waits for the second.
			exec(`UPDATE work_items SET state='retry_wait',generation=1,attempts=1,eligible_at='2026-01-01T00:00:00Z' WHERE id=?`, ids["second"])
			exec(`INSERT INTO work_attempts(run_id,work_id,attempt,generation,lease_owner,lease_expires_at,heartbeat_at,started_at,ended_at) VALUES('first',?,1,1,'o','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z')`, ids["second"])
			var path string
			if err := h.db.QueryRow(`SELECT file FROM pragma_database_list WHERE name='main'`).Scan(&path); err != nil {
				t.Fatal(err)
			}
			snapshot := path + ".pre-migrate-v1-to-v2-20261227T000000Z.bak"
			exec(`VACUUM INTO '` + strings.ReplaceAll(snapshot, "'", "''") + `'`)
			if _, err := h.store.RequestCancel(t.Context(), ids["cancelled"], "u", "not needed"); err != nil {
				t.Fatal(err)
			}
			exec(`UPDATE work_items SET state='succeeded',terminal_at='2026-12-20' WHERE id=?`, ids["done"])
			exec(`UPDATE work_items SET state='retry_wait',generation=1,attempts=1,eligible_at='2099-01-01T00:00:00Z' WHERE id=?`, ids["tried"])
			exec(`DELETE FROM webhook_deliveries WHERE work_id=?`, ids["gone"])
			exec(`DELETE FROM work_items WHERE id=?`, ids["gone"])
			exec(`INSERT INTO instance_holds(key,reason) VALUES(?,'by hand')`, hold)
			if err := h.db.Close(); err != nil {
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
			var key string
			if err := restored.QueryRow(`SELECT key FROM instance_holds WHERE key=?`, hold).Scan(&key); err != nil {
				t.Fatal(err)
			}
			quiesce.DefaultHolds().Replace([]quiesce.Hold{{Key: key}})
			h.cfg.Paused = quiesce.QueuePaused
			ran := map[string][]int{}
			h.rt.onStart = func(a Assignment) { ran[a.Item.ID] = append(ran[a.Item.ID], a.Attempt) }
			allow := AuthorizerFunc(func(context.Context, Assignment) (Decision, error) { return Allow(), nil })
			d := New(work.NewStore(restored.DB), h.rt, allow, h.cfg, quiet())
			if worked, err := d.RunOne(t.Context()); worked || err != nil || len(ran) != 0 {
				t.Fatalf("on hold: worked=%v error=%v ran=%v", worked, err, ran)
			}
			quiesce.DefaultHolds().Replace(nil)
			for range ids {
				if _, err := d.RunOne(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			if len(ran) != 2 || !slices.Equal(ran[ids["kept"]], []int{1}) || !slices.Equal(ran[ids["second"]], []int{2}) {
				t.Fatalf("after the hold ran %v, want one start each: the first attempt of the kept work and the second of the other", ran)
			}
		})
	}
}
