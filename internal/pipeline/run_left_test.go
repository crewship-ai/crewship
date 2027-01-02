package pipeline

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// leavingStep is at work when the server leaves.
type leavingStep struct{ runs *RunRegistry }

func (s leavingStep) RunStep(ctx context.Context, _ AgentStepRequest) (AgentStepResult, error) {
	s.runs.ServerLeaves()
	<-ctx.Done()
	return AgentStepResult{}, ctx.Err()
}

// A person's cancel is accepted as long as the run has its entry, so it must
// hold also when the run was just left for the next server.
func TestCancelOfARunJustLeftForTheNextServer(t *testing.T) {
	db := openResumeTestDB(t)
	t.Cleanup(func() { db.Close() })
	store, runStore, runs := NewStore(db), NewRunStore(db), NewRunRegistry()
	p := saveResumePipeline(t, store, "late", `{"dsl_version":"1.0","name":"late","steps":[{"id":"work","type":"agent_run","agent_slug":"one","prompt":"go"}]}`)
	exec := NewExecutor(store, NewResolver(db), leavingStep{runs}, &captureEmitter{}).WithRunRegistry(runs).WithRunStore(runStore)
	left := false
	exec.afterLeft = func(id string) { left = true; require.NoError(t, runs.Cancel(id)) }
	res, err := exec.Run(t.Context(), RunInput{PipelineID: p.ID, WorkspaceID: "ws_test", Mode: ModeRun, TriggeredVia: TriggeredViaManual})
	require.NoError(t, err)
	require.True(t, left, "fixture: the cancel has to come after the run was left")
	require.Equal(t, "CANCELLED", res.Status)
	rec, err := runStore.Get(context.Background(), res.RunID)
	require.NoError(t, err)
	require.Equal(t, RunStatusCancelled, rec.Status)
}

// onceLeavingStep is at work when the first server leaves, and answers after.
type onceLeavingStep struct {
	leavingStep
	calls atomic.Int32
}

func (s *onceLeavingStep) RunStep(ctx context.Context, r AgentStepRequest) (AgentStepResult, error) {
	if s.calls.Add(1) == 1 {
		return s.leavingStep.RunStep(ctx, r)
	}
	return AgentStepResult{Output: "done"}, nil
}

// An event woke the run, then the server left. The next one repeats the step at
// work, but does not wait for the event again.
func TestRunAnEventWokeGoesOnInTheNextServer(t *testing.T) {
	db := openFactoryTestDB(t)
	t.Cleanup(func() { db.Close() })
	step := &onceLeavingStep{}
	server := func() (*Executor, ExecutorDeps) {
		deps := fullExecutorDeps(t, db, newMockRunner())
		deps.Runner, deps.RunVerdict, deps.Runs = step, nil, NewRunRegistry()
		return NewWiredExecutor(deps), deps
	}
	first, deps := server()
	step.runs = deps.Runs
	p := saveResumePipeline(t, deps.Store, "woken", `{"dsl_version":"1.0","name":"woken","steps":[
 {"id":"gate","type":"wait","timeout_seconds":3600,"wait":{"kind":"event","event_type":"approve"}},
 {"id":"work","type":"agent_run","agent_slug":"one","prompt":"go"}]}`)
	res, err := first.Run(t.Context(), RunInput{PipelineID: p.ID, WorkspaceID: "ws_test", Mode: ModeRun})
	require.NoError(t, err)
	require.Equal(t, "WAITING", res.Status, res.ErrorMessage)
	ok, err := NewSQLSignalWaitStore(db).Deliver(t.Context(), res.RunID, "approve", "payload")
	require.NoError(t, err)
	require.True(t, ok)
	first.ResumeEventRun(t.Context(), res.RunID, nil)
	require.EqualValues(t, 1, step.calls.Load(), "fixture: the server leaves during the step after the event")
	rec, err := deps.RunStore.Get(t.Context(), res.RunID)
	require.NoError(t, err)
	require.Equal(t, RunStatusRunning, rec.Status, rec.ErrorMessage)

	next, deps := server()
	n, interrupted, err := next.ResumeInterruptedRuns(t.Context(), nil)
	require.NoError(t, err)
	require.Equal(t, []int{1, 0}, []int{n, interrupted})
	waitForRunStatus(t, deps.RunStore, res.RunID, RunStatusCompleted, 15*time.Second)
	out, err := deps.RunStore.GetStepOutputs(t.Context(), res.RunID)
	require.NoError(t, err)
	require.Equal(t, map[string]string{"gate": "payload", "work": "done"}, out)
	require.EqualValues(t, 2, step.calls.Load())
}
