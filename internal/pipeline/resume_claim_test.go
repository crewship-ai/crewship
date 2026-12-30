package pipeline

import (
	"database/sql"
	"fmt"
	"log/slog"
	"sync"
	"testing"
	"time"
)

// claimRig is a run whose approval has been given and that has not gone on yet.
type claimRig struct {
	*testing.T
	db     *sql.DB
	wp     *SQLWaitpointStore
	runner *mockRunner
	run    string
}

func newClaimRig(t *testing.T, needs string) *claimRig {
	r := &claimRig{T: t, db: openResumeTestDB(t), runner: newMockRunner()}
	t.Cleanup(func() { _ = r.db.Close() })
	r.wp = NewSQLWaitpointStore(r.db)
	t.Cleanup(r.wp.Close)
	r.runner.outputsBySlug["worker"] = []string{"done", "done again"}
	p := saveResumePipeline(t, NewStore(r.db), "claimed", fmt.Sprintf(`{"dsl_version":"1.0","name":"claimed","steps":[
	 {"id":"gate","type":"wait","wait":{"kind":"approval","approval_prompt":"Go on?"}},
	 {"id":"act","type":"agent_run","agent_slug":"worker","prompt":"act"%s}]}`, needs))
	res, err := r.server().Run(t.Context(), RunInput{PipelineID: p.ID, WorkspaceID: "ws_test", Mode: ModeRun})
	if err != nil || res.Status != "WAITING" {
		t.Fatalf("%+v %v", res, err)
	}
	r.run = res.RunID
	if err := r.wp.CompleteApproval(t.Context(), "ws_test", res.WaitpointToken, true, "u_admin", "ok"); err != nil {
		t.Fatal(err)
	}
	return r
}

// server is an executor with a registry of its own, which knows nothing about
// what another one runs.
func (r *claimRig) server() *Executor {
	e := NewExecutor(NewStore(r.db), NewResolver(r.db), r.runner, nil).
		WithRunStore(NewRunStore(r.db)).WithWaitpointStore(r.wp).WithRunRegistry(NewRunRegistry())
	e.resumeRetryBase = time.Millisecond
	return e
}

func (r *claimRig) plan(e *Executor) *resumePlan {
	r.Helper()
	rec, err := e.runStore.Get(r.Context(), r.run)
	if err != nil {
		r.Fatal(err)
	}
	plan, reason := e.buildResumePlan(r.Context(), rec)
	if plan == nil {
		r.Fatal(reason)
	}
	plan.reason = resumeReasonApproval
	return plan
}

func (r *claimRig) exec(query string, args ...any) {
	r.Helper()
	if _, err := r.db.Exec(query, args...); err != nil {
		r.Error(err)
	}
}

func (r *claimRig) want(status RunStatus, acted int) {
	r.Helper()
	rec, err := NewRunStore(r.db).Get(r.Context(), r.run)
	if err != nil {
		r.Fatal(err)
	}
	r.runner.mu.Lock()
	defer r.runner.mu.Unlock()
	if rec.Status != status || len(r.runner.calls) != acted {
		r.Errorf("the run is %s (%s) and acted %d times, want %s and %d", rec.Status, rec.ErrorMessage, len(r.runner.calls), status, acted)
	}
}

// Going on after a wait belongs to whoever moves the run from waiting to running.
// Both schedulers keep to it.
func TestParkedRunGoesOnForWhoeverClaimsIt(t *testing.T) {
	for name, needs := range map[string]string{"linear": ``, "parallel": `,"needs":["gate"]`} {
		// Somebody moves the run after this server read it as waiting.
		for _, moved := range []RunStatus{RunStatusCancelled, RunStatusCompleted, RunStatusFailed, RunStatusRunning} {
			t.Run(name+"/"+string(moved)+" in between", func(t *testing.T) {
				r := newClaimRig(t, needs)
				e := r.server()
				e.beforeResumeClaim = func(id string) {
					r.exec(`UPDATE pipeline_runs SET status=?,error_message='theirs' WHERE id=?`, string(moved), id)
				}
				e.runResumedRun(t.Context(), r.plan(e), slog.Default())
				r.want(moved, 0)
				var message string
				if err := r.db.QueryRow(`SELECT error_message FROM pipeline_runs WHERE id=?`, r.run).Scan(&message); err != nil || message != "theirs" {
					t.Errorf("their result was replaced: %q %v", message, err)
				}
			})
		}

		t.Run(name+"/claimed before the second look", func(t *testing.T) {
			r := newClaimRig(t, needs)
			e := r.server()
			plan := r.plan(e)
			r.exec(`UPDATE pipeline_runs SET status='running' WHERE id=?`, r.run)
			e.runResumedRun(t.Context(), plan, slog.Default())
			r.want(RunStatusRunning, 0)
		})

		t.Run(name+"/waiting on another step", func(t *testing.T) {
			r := newClaimRig(t, needs)
			e := r.server()
			e.beforeResumeClaim = func(id string) {
				r.exec(`UPDATE pipeline_runs SET current_step_id='later' WHERE id=?`, id)
			}
			e.runResumedRun(t.Context(), r.plan(e), slog.Default())
			r.want(RunStatusWaiting, 0)
		})

		t.Run(name+"/two at once", func(t *testing.T) {
			r := newClaimRig(t, needs)
			var ready, done sync.WaitGroup
			ready.Add(2)
			for range 2 {
				e := r.server()
				plan := r.plan(e)
				e.beforeResumeClaim = func(string) { ready.Done(); ready.Wait() }
				done.Go(func() { e.runResumedRun(t.Context(), plan, slog.Default()) })
			}
			done.Wait()
			r.want(RunStatusCompleted, 1)
		})

		// The database refuses the change: no step runs and nothing is lost.
		const refuse = `CREATE TRIGGER refuse BEFORE UPDATE OF status ON pipeline_runs WHEN OLD.status='waiting' AND NEW.status='running' BEGIN SELECT RAISE(ABORT,'refused'); END`
		t.Run(name+"/not written, then a restart", func(t *testing.T) {
			r := newClaimRig(t, needs)
			r.exec(refuse)
			e := r.server()
			e.runResumedRunWithRetry(t.Context(), r.plan(e), slog.Default(), false, nil)
			r.want(RunStatusWaiting, 0)
			r.exec(`DROP TRIGGER refuse`)
			if resumed, _, err := r.server().ResumeInterruptedRuns(t.Context(), slog.Default()); err != nil || resumed != 1 {
				t.Fatalf("resumed %d %v", resumed, err)
			}
			waitForRunStatus(t, NewRunStore(r.db), r.run, RunStatusCompleted, 20*time.Second)
			r.want(RunStatusCompleted, 1)
		})
		t.Run(name+"/not written at first", func(t *testing.T) {
			r := newClaimRig(t, needs)
			r.exec(refuse)
			e := r.server()
			e.onResumeSlotBusy = func(string) {
				r.want(RunStatusWaiting, 0)
				r.exec(`DROP TRIGGER refuse`)
			}
			e.runResumedRun(t.Context(), r.plan(e), slog.Default())
			r.want(RunStatusCompleted, 1)
		})
	}
}
