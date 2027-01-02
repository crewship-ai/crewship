//go:build linux

package restrictedworkflow

import (
	"context"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/database"
	"github.com/crewship-ai/crewship/internal/quiesce"
	"github.com/crewship-ai/crewship/internal/restricteddispatch"
	"github.com/crewship-ai/crewship/internal/work"
)

// A workflow cancelled after the snapshot does not run from the restored
// database, also when nobody's rights changed and an administrator lifts the
// hold. The same goes for one that still waits: it needs a new request.
func TestRestoredSnapshotRunsNoPrivateWorkflow(t *testing.T) {
	for _, hold := range []string{quiesce.HoldQueue, quiesce.HoldAll} {
		t.Run(hold, func(t *testing.T) {
			s, runner := fixture(t)
			cancelled, waits := admitFixtureJob(t, s), admitFixtureJob(t, s)
			var path string
			if err := s.db.QueryRow(`SELECT file FROM pragma_database_list WHERE name='main'`).Scan(&path); err != nil {
				t.Fatal(err)
			}
			snapshot := path + ".pre-migrate-v1-to-v2-20261227T000000Z.bak"
			if _, err := s.db.Exec(`VACUUM INTO '` + strings.ReplaceAll(snapshot, "'", "''") + `'`); err != nil {
				t.Fatal(err)
			}
			if result, err := s.ledger.RequestCancel(t.Context(), cancelled.ID, "h1", "not needed"); err != nil || result.State != work.StateCancelled {
				t.Fatalf("cancel: %+v %v", result, err)
			}
			if err := s.runtime.FlushRunOutcomes(t.Context()); err != nil {
				t.Fatal(err)
			}
			if _, err := s.db.Exec(`INSERT INTO instance_holds(key,reason) VALUES(?,'by hand')`, hold); err != nil {
				t.Fatal(err)
			}
			if err := s.db.Close(); err != nil {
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

			// The administrator lifts every hold.
			runner.Authority.Store.DB = restored.DB
			starts := 0
			runner.StartSession = func(context.Context, string) (restricteddispatch.TextSession, error) {
				starts++
				done := make(chan struct{})
				close(done)
				return session{"{\"type\":\"text\",\"text\":\"answer\"}\n{\"type\":\"done\"}\n", done}, nil
			}
			after, err := New(restored.DB, runner)
			if err != nil {
				t.Fatal(err)
			}
			for range 3 {
				if worked, err := after.DispatchNext(t.Context()); worked || err != nil {
					t.Errorf("restored queue ran work: worked=%v error=%v", worked, err)
				}
			}
			if starts != 0 {
				t.Errorf("%d paid sessions started from the restored queue", starts)
			}
			for _, id := range []string{cancelled.ID, waits.ID} {
				var state string
				var revoked bool
				if err := restored.QueryRow(`SELECT j.state,a.revoked_at IS NOT NULL FROM restricted_workflow_jobs j JOIN access_attempts a ON a.id=j.origin_attempt_id WHERE j.id=?`, id).Scan(&state, &revoked); err != nil || state != "failed" || !revoked {
					t.Errorf("job %s: state=%s revoked=%v error=%v", id, state, revoked, err)
				}
			}
			// A new request works.
			admitFixtureJob(t, after)
			if worked, err := after.DispatchNext(t.Context()); !worked || err != nil || starts == 0 {
				t.Fatalf("new request: worked=%v error=%v starts=%d", worked, err, starts)
			}
		})
	}
}
