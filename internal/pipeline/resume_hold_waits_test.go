package pipeline

import (
	"context"
	"database/sql"
	"io"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/crewship-ai/crewship/internal/database"
	"github.com/crewship-ai/crewship/internal/quiesce"
	"github.com/crewship-ai/crewship/internal/testutil"
)

// holdQueue sets the instance queue hold and returns its release.
func holdQueue(t *testing.T) (release func()) {
	t.Helper()
	return holdKey(t, quiesce.HoldQueue)
}

func holdKey(t *testing.T, key string) (release func()) {
	t.Helper()
	poll, previous := resumeHoldPoll, quiesce.DefaultHolds().List()
	resumeHoldPoll = 10 * time.Millisecond
	quiesce.DefaultHolds().Replace([]quiesce.Hold{{Key: key, Reason: "test"}})
	release = func() { quiesce.DefaultHolds().Replace(previous) }
	t.Cleanup(func() { release(); resumeHoldPoll = poll })
	return release
}

// The hold neither extends nor decides an approval. It only postpones what the
// run does next, once.
func TestQueueHoldPostponesARunAfterItsApproval(t *testing.T) {
	for _, tc := range []struct{ name, waitpoint, final string }{
		{"timed out", "timed_out", string(RunStatusFailed)},
		{"approved", "approved", string(RunStatusCompleted)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := openResumeTestDB(t)
			defer db.Close()
			store, runs, waits := NewStore(db), NewRunStore(db), NewSQLWaitpointStore(db)
			defer waits.Close()
			p := saveResumePipeline(t, store, "held-approval", asyncApprovalLinearDSL)
			exec := NewExecutor(store, NewResolver(db), newMockRunner(), nil).
				WithRunStore(runs).WithWaitpointStore(waits).WithRunRegistry(NewRunRegistry())
			waits.SetTimeoutResumer(func(runID string) { exec.ResumeAfterApproval(runID, nil) })
			res, err := exec.Run(t.Context(), RunInput{PipelineID: p.ID, WorkspaceID: "ws_test", Mode: ModeRun})
			require.NoError(t, err)
			require.Equal(t, "WAITING", res.Status)

			release := holdQueue(t)
			if tc.waitpoint == "timed_out" {
				_, err = db.Exec(`UPDATE pipeline_waitpoints SET timeout_at=? WHERE token=?`,
					time.Now().Add(-time.Hour).UTC().Format(time.RFC3339Nano), res.WaitpointToken) // tsformat:allow: timeout_at in this store's format
				require.NoError(t, err)
				waits.sweepOnce()
			} else {
				require.NoError(t, waits.CompleteApproval(t.Context(), "ws_test", res.WaitpointToken, true, "u_admin", "ok"))
				exec.ResumeAfterApproval(res.RunID, nil)
			}
			var status string
			require.NoError(t, db.QueryRow(`SELECT status FROM pipeline_waitpoints WHERE token=?`, res.WaitpointToken).Scan(&status))
			require.Equal(t, tc.waitpoint, status, "the hold changed the approval")
			time.Sleep(300 * time.Millisecond)
			rec, err := runs.Get(t.Context(), res.RunID)
			require.NoError(t, err)
			require.Equal(t, RunStatusWaiting, rec.Status, "the run continued under the hold")

			release()
			final := waitForRunStatus(t, runs, res.RunID, RunStatus(tc.final), resumeSettleTimeout)
			require.Equal(t, tc.final, string(final.Status))
		})
	}
}

func TestQueueHoldPostponesARunAfterItsEvent(t *testing.T) {
	db := openFactoryTestDB(t)
	defer db.Close()
	deps := fullExecutorDeps(t, db, newMockRunner())
	deps.RunVerdict = nil
	exec := NewWiredExecutor(deps)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	p := saveResumePipeline(t, deps.Store, "held-event", eventWaitDSL)
	res, err := exec.Run(t.Context(), RunInput{PipelineID: p.ID, WorkspaceID: "ws_test", Mode: ModeRun})
	require.NoError(t, err)
	require.Equal(t, "WAITING", res.Status)

	release := holdQueue(t)
	stop := StartEventWaitSweeper(context.Background(), db, exec, quiesce.QueueGate(nil), log, 10*time.Millisecond)
	defer stop()
	delivered, err := NewSQLSignalWaitStore(db).Deliver(t.Context(), res.RunID, "approve", "payload")
	require.NoError(t, err)
	require.True(t, delivered)
	exec.ResumeEventRun(t.Context(), res.RunID, log)
	rec, err := deps.RunStore.Get(t.Context(), res.RunID)
	require.NoError(t, err)
	require.Equal(t, RunStatusWaiting, rec.Status, "the run continued under the hold")

	release()
	waitForRunStatus(t, deps.RunStore, res.RunID, RunStatusCompleted, resumeSettleTimeout)
	out, err := deps.RunStore.GetStepOutputs(t.Context(), res.RunID)
	require.NoError(t, err)
	require.Equal(t, "payload", out["gate"])
}

// What was decided or delivered under the hold survives a restart. After the
// release the boot scan and the event sweeper both look for the run, and the
// step behind the wait still runs once.
func TestQueueHoldPostponesARunAcrossARestartOnce(t *testing.T) {
	const after = `,{"id":"after","type":"code","code":{"runtime":"cel","code":"true"}}]}`
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	const (
		approval = `{"id":"gate","type":"wait","wait":{"kind":"approval","approval_prompt":"ship it?"}}`
		event    = `{"id":"gate","type":"wait","wait":{"kind":"event","event_type":"approve"},"timeout_seconds":3600}`
	)
	for _, tc := range []struct{ gate, hold string }{
		{approval, quiesce.HoldQueue}, {approval, quiesce.HoldAll}, {event, quiesce.HoldQueue}, {event, quiesce.HoldAll},
	} {
		name := map[string]string{approval: "approval", event: "event"}[tc.gate] + " under " + tc.hold
		t.Run(name, func(t *testing.T) {
			db := testutil.MigratedDB(t)
			path := db.Path()
			_, err := db.Exec(`INSERT INTO workspaces(id,name,slug) VALUES('ws_test','Test','test');
				INSERT INTO users(id,email,full_name) VALUES('u_admin','admin@example.test','A')`)
			require.NoError(t, err)
			start := func(lifetime context.Context, sqlDB *sql.DB) (*Executor, ExecutorDeps, *recordingCodeRunner) {
				steps := &recordingCodeRunner{}
				deps := fullExecutorDeps(t, sqlDB, newMockRunner())
				deps.RunVerdict, deps.CodeRunner, deps.Lifetime = nil, steps, lifetime
				return NewWiredExecutor(deps), deps, steps
			}
			first, shutdown := context.WithCancel(t.Context())
			defer shutdown()
			exec, deps, before := start(first, db.DB)
			in := validSaveInput("held-restart")
			in.Author = AuthorMeta{Via: AuthoredViaUser}
			in.DefinitionJSON = `{"dsl_version":"1.0","name":"held-restart","steps":[` + tc.gate + after
			p, err := deps.Store.Save(t.Context(), in)
			require.NoError(t, err)
			res, err := exec.Run(t.Context(), RunInput{PipelineID: p.ID, WorkspaceID: "ws_test", Mode: ModeRun})
			require.NoError(t, err)
			require.Equal(t, "WAITING", res.Status)

			release := holdKey(t, tc.hold)
			if tc.gate == approval {
				require.NoError(t, deps.Waitpoints.(*SQLWaitpointStore).CompleteApproval(t.Context(), "ws_test", res.WaitpointToken, true, "u_admin", "ok"))
				exec.ResumeAfterApproval(res.RunID, log)
			} else {
				delivered, err := NewSQLSignalWaitStore(db.DB).Deliver(t.Context(), res.RunID, "approve", "payload")
				require.NoError(t, err)
				require.True(t, delivered)
				exec.ResumeEventRun(t.Context(), res.RunID, log)
			}
			shutdown()
			deps.Waitpoints.(*SQLWaitpointStore).Close()
			require.NoError(t, db.Close())
			require.Zero(t, atomic.LoadInt32(&before.calls), "the run continued under the hold")

			// The next process starts with the hold still set.
			reopened, err := database.Open(path)
			require.NoError(t, err)
			defer reopened.Close()
			exec, deps, steps := start(t.Context(), reopened.DB)
			_, _, err = exec.ResumeInterruptedRuns(t.Context(), log)
			require.ErrorIs(t, err, ErrResumeQueueHeld)
			stop := StartEventWaitSweeper(context.Background(), reopened.DB, exec, quiesce.QueueGate(nil), log, 10*time.Millisecond)
			defer stop()
			scanned := make(chan error, 1)
			go func() {
				err := WaitQueueHoldReleased(context.Background(), resumeHoldPoll)
				if err == nil {
					_, _, err = exec.ResumeInterruptedRuns(context.Background(), log)
				}
				scanned <- err
			}()
			time.Sleep(200 * time.Millisecond)
			rec, err := deps.RunStore.Get(t.Context(), res.RunID)
			require.NoError(t, err)
			require.Equal(t, RunStatusWaiting, rec.Status)
			require.Zero(t, atomic.LoadInt32(&steps.calls))

			release()
			waitForRunStatus(t, deps.RunStore, res.RunID, RunStatusCompleted, resumeSettleTimeout)
			require.NoError(t, <-scanned)
			for range 3 { // later passes of both find nothing to do
				resumed, interrupted, err := exec.ResumeInterruptedRuns(t.Context(), log)
				require.NoError(t, err)
				require.Zero(t, resumed+interrupted)
				exec.ResumeAfterApproval(res.RunID, log)
				time.Sleep(100 * time.Millisecond)
			}
			require.EqualValues(t, 1, atomic.LoadInt32(&steps.calls), "the step after the wait ran again")
			require.Zero(t, atomic.LoadInt32(&before.calls))
		})
	}
}

// logLines collects log messages of concurrent goroutines.
type logLines struct {
	mu   sync.Mutex
	text strings.Builder
}

func (l *logLines) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.Write(p)
}

func (l *logLines) count(part string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Count(l.text.String(), part)
}

// approvedRun parks a run and approves it, without continuing it yet.
func approvedRun(t *testing.T, lifetime context.Context) (*sql.DB, *Executor, *RunStore, string) {
	t.Helper()
	db := openFactoryTestDB(t)
	t.Cleanup(func() { db.Close() })
	deps := fullExecutorDeps(t, db, newMockRunner())
	deps.RunVerdict, deps.Lifetime = nil, lifetime
	exec := NewWiredExecutor(deps)
	p := saveResumePipeline(t, deps.Store, "decided", asyncApprovalLinearDSL)
	res, err := exec.Run(t.Context(), RunInput{PipelineID: p.ID, WorkspaceID: "ws_test", Mode: ModeRun})
	require.NoError(t, err)
	require.Equal(t, "WAITING", res.Status)
	require.NoError(t, deps.Waitpoints.(*SQLWaitpointStore).CompleteApproval(t.Context(), "ws_test", res.WaitpointToken, true, "u_admin", "ok"))
	return db, exec, deps.RunStore, res.RunID
}

func requireStillWaiting(t *testing.T, runs *RunStore, runID string) {
	t.Helper()
	time.Sleep(200 * time.Millisecond)
	rec, err := runs.Get(t.Context(), runID)
	require.NoError(t, err)
	require.Equal(t, RunStatusWaiting, rec.Status)
}

func TestShutdownEndsTheWaitForTheQueueHold(t *testing.T) {
	lifetime, shutdown := context.WithCancel(t.Context())
	_, exec, runs, runID := approvedRun(t, lifetime)
	release := holdQueue(t)
	exec.ResumeAfterApproval(runID, nil)
	shutdown()
	time.Sleep(50 * time.Millisecond)
	release()
	requireStillWaiting(t, runs, runID)
}

func TestDecidedRunIsReadAgainAfterAFailedRead(t *testing.T) {
	pause := resumeReadPause
	resumeReadPause = 10 * time.Millisecond
	t.Cleanup(func() { resumeReadPause = pause })
	const again, gaveUp = "read failed; trying again", "restart the server"
	for _, tc := range []struct{ name, after string }{{"the database comes back", again}, {"shutdown", again}, {"it stays broken", gaveUp}} {
		t.Run(tc.name, func(t *testing.T) {
			lifetime, shutdown := context.WithCancel(t.Context())
			defer shutdown()
			db, exec, runs, runID := approvedRun(t, lifetime)
			lines := &logLines{}
			_, err := db.Exec(`ALTER TABLE pipeline_runs RENAME TO pipeline_runs_away`)
			require.NoError(t, err)
			exec.ResumeAfterApproval(runID, slog.New(slog.NewTextHandler(lines, nil)))
			require.Eventually(t, func() bool { return lines.count(tc.after) >= 1 }, resumeSettleTimeout, time.Millisecond)
			if tc.name == "shutdown" {
				shutdown()
				time.Sleep(50 * time.Millisecond)
			}
			_, err = db.Exec(`ALTER TABLE pipeline_runs_away RENAME TO pipeline_runs`)
			require.NoError(t, err)
			switch tc.name {
			case "the database comes back":
				waitForRunStatus(t, runs, runID, RunStatusCompleted, resumeSettleTimeout)
			case "it stays broken":
				require.Equal(t, resumeReadRetries, lines.count(again))
				requireStillWaiting(t, runs, runID)
			default:
				requireStillWaiting(t, runs, runID)
			}
		})
	}
	// A run that does not exist is not looked for again.
	_, exec, _, _ := approvedRun(t, t.Context())
	lines := &logLines{}
	exec.ResumeAfterApproval("missing", slog.New(slog.NewTextHandler(lines, nil)))
	time.Sleep(50 * time.Millisecond)
	require.Zero(t, lines.count(again))
	require.Equal(t, 1, lines.count("run not found"))
}
