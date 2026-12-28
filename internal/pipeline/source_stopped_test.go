package pipeline

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/crewship-ai/crewship/internal/database"
	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/provider/bbolt"
	"github.com/crewship-ai/crewship/internal/testutil"
)

const (
	twoAgentSteps = `{"dsl_version":"1.0","name":"two","steps":[
 {"id":"first","type":"agent_run","agent_slug":"one","prompt":"do it"},
 {"id":"second","type":"agent_run","agent_slug":"two","prompt":"go on"}]}`
	callsTwoAgentSteps = `{"dsl_version":"1.0","name":"outer","steps":[
 {"id":"first","type":"call_pipeline","pipeline_slug":"two"},
 {"id":"second","type":"agent_run","agent_slug":"two","prompt":"go on"}]}`
	twoScriptSteps = `{"dsl_version":"1.0","name":"scripts","steps":[
 {"id":"first","type":"script","script":{"path":"one.sh"}},
 {"id":"second","type":"script","script":{"path":"two.sh"}}]}`
	gateThenAgent = `{"dsl_version":"1.0","name":"gate","steps":[
 {"id":"first","type":"wait","wait":{"kind":"approval","approval_prompt":"ship it?"}},
 {"id":"second","type":"agent_run","agent_slug":"two","prompt":"go on"}]}`
)

// The server took a person's stop of an agent and died before it could end the
// agent's routine. The next one used to run the interrupted step again, and the
// steps behind it. Nothing but the stored stop is left to say otherwise.
func TestRestartDoesNotContinueTheRoutineOfAStoppedAgent(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	db := testutil.MigratedDB(t)
	path := db.Path()
	_, err := db.Exec(`INSERT INTO workspaces(id,name,slug) VALUES('ws_test','Test','test');
		INSERT INTO users(id,email,full_name) VALUES('u_admin','admin@example.test','A')`)
	require.NoError(t, err)
	statePath := filepath.Join(t.TempDir(), "state.db")
	state, err := bbolt.New(statePath)
	require.NoError(t, err)
	for id, request := range map[string]*orchestrator.RunStopRequest{
		"agent-stopped": {Origin: orchestrator.ChatStopOrigin, At: time.Now()},
		"agent-refused": {Origin: "agent_stop", At: time.Now(), State: orchestrator.StopStateRefused},
		"agent-working": nil,
	} {
		raw, _ := json.Marshal(orchestrator.RunState{ID: id, AgentID: "agent", Status: "running", StopRequest: request})
		require.NoError(t, state.Set(t.Context(), "agent_runs", id, raw))
	}

	first := fullExecutorDeps(t, db.DB, newMockRunner())
	first.RunVerdict = nil
	routine := func(slug, definition string) *Pipeline {
		in := validSaveInput(slug)
		in.Author, in.DefinitionJSON = AuthorMeta{Via: AuthoredViaUser}, definition
		p, err := first.Store.Save(t.Context(), in)
		require.NoError(t, err)
		return p
	}
	two := routine("two", twoAgentSteps)
	outer, gate := routine("outer", callsTwoAgentSteps), routine("gate", gateThenAgent)
	left := func(id, source string, p *Pipeline) {
		insertInFlightRun(t, first.RunStore, &RunRecord{ID: id, WorkspaceID: "ws_test", PipelineID: p.ID, PipelineSlug: p.Slug,
			DefinitionHash: p.DefinitionHash, CurrentStepID: "first", StartedAt: time.Now().Add(-time.Minute),
			InvocationSourceRunID: source, CostUSD: 0.5})
	}
	left("run_stopped", "agent-stopped", two)
	left("run_refused", "agent-refused", two)
	left("run_nested", "agent-stopped", outer)
	scripts := routine("scripts", twoScriptSteps)
	left("run_script", "agent-stopped", scripts)
	left("run_working", "agent-working", two)
	left("run_schedule", "", two)
	waiting, err := NewWiredExecutor(first).Run(t.Context(), RunInput{PipelineID: gate.ID, WorkspaceID: "ws_test", Mode: ModeRun, InvocationSourceRunID: "agent-stopped"})
	require.NoError(t, err)
	require.Equal(t, "WAITING", waiting.Status)
	first.Waitpoints.(*SQLWaitpointStore).Close()
	require.NoError(t, errors.Join(db.Close(), state.Close()))

	reopened, err := database.Open(path)
	require.NoError(t, err)
	defer reopened.Close()
	state, err = bbolt.New(statePath)
	require.NoError(t, err)
	defer state.Close()
	start := func(sqlDB *sql.DB) (*Executor, ExecutorDeps, *mockRunner) {
		runner := newMockRunner()
		deps := fullExecutorDeps(t, sqlDB, runner)
		deps.RunVerdict = nil
		deps.RunStore.SetWaitpointCanceller(deps.Waitpoints.(*SQLWaitpointStore))
		deps.RunStore.SetSourceStopped(orchestrator.New(nil, state, log).StopRecorded)
		return NewWiredExecutor(deps), deps, runner
	}
	exec, deps, runner := start(reopened.DB)
	script := &countedScripts{}
	deps.ScriptRunner = script
	exec = NewWiredExecutor(deps)
	// An approval may come before the scan, and so may a lost scan.
	exec.ResumeAfterApproval(waiting.RunID, log)
	n, err := deps.RunStore.CancelRunsOfStoppedAgents(t.Context())
	require.NoError(t, err)
	require.GreaterOrEqual(t, n, 4)
	_, _, err = exec.ResumeInterruptedRuns(t.Context(), log)
	require.NoError(t, err)
	for _, id := range []string{"run_working", "run_schedule"} {
		waitForRunStatus(t, deps.RunStore, id, RunStatusCompleted, resumeSettleTimeout)
	}
	for _, id := range []string{"run_stopped", "run_refused", "run_nested", "run_script", waiting.RunID} {
		rec := waitForRunStatus(t, deps.RunStore, id, RunStatusCancelled, resumeSettleTimeout)
		want := sourceStoppedMessage
		if id == "run_script" || id == "run_nested" {
			want = sourceStoppedScriptMessage // nobody saw that script end, or knows what the called routine ran
		}
		require.Equal(t, want, rec.ErrorMessage, id)
		if id != waiting.RunID {
			require.InDelta(t, 0.5, rec.CostUSD, 0.001)
		}
	}
	runner.mu.Lock()
	calls := len(runner.calls)
	runner.mu.Unlock()
	require.Equal(t, 4, calls, "only the two steps of the two other runs may start")
	require.Zero(t, script.runs.Load(), "a script step ran again, or the one behind it")
	for source, want := range map[string]bool{"agent-stopped": true, "agent-refused": false, "agent-working": false} {
		left, err := SourceLeftStep(t.Context(), reopened.DB, source)
		require.NoError(t, err)
		require.Equal(t, want, left, source)
	}
	var pending int
	require.NoError(t, reopened.QueryRow(`SELECT COUNT(*) FROM pipeline_waitpoints WHERE status='pending'`).Scan(&pending))
	require.Zero(t, pending, "a decision is still offered for a cancelled routine")
	n, err = deps.RunStore.CancelRunsOfStoppedAgents(t.Context())
	require.NoError(t, err)
	require.Zero(t, n)
}

// Each way back into a run asks again: the scan at boot may be long over, and a
// question without an answer starts nothing.
func TestContinuedRunAsksAboutItsAgent(t *testing.T) {
	for name, answer := range map[string]struct {
		stopped bool
		err     error
	}{"stopped": {stopped: true}, "unknown": {err: errors.New("store is closed")}} {
		t.Run(name, func(t *testing.T) {
			db := openFactoryTestDB(t)
			defer db.Close()
			runner := newMockRunner()
			deps := fullExecutorDeps(t, db, runner)
			deps.RunVerdict = nil
			exec := NewWiredExecutor(deps)
			p := saveResumePipeline(t, deps.Store, "asked", gateThenAgent)
			res, err := exec.Run(t.Context(), RunInput{PipelineID: p.ID, WorkspaceID: "ws_test", Mode: ModeRun, InvocationSourceRunID: "agent-run"})
			require.NoError(t, err)
			require.Equal(t, "WAITING", res.Status)
			var readable atomic.Bool
			deps.RunStore.SetSourceStopped(func(_ context.Context, id string) (bool, error) {
				require.Equal(t, "agent-run", id)
				if readable.Load() {
					return false, nil
				}
				return answer.stopped, answer.err
			})
			require.NoError(t, deps.Waitpoints.(*SQLWaitpointStore).CompleteApproval(t.Context(), "ws_test", res.WaitpointToken, true, "u_admin", "ok"))
			exec.ResumeAfterApproval(res.RunID, nil)
			if answer.stopped {
				waitForRunStatus(t, deps.RunStore, res.RunID, RunStatusCancelled, resumeSettleTimeout)
			} else {
				time.Sleep(300 * time.Millisecond)
			}
			runner.mu.Lock()
			require.Empty(t, runner.calls)
			runner.mu.Unlock()
			if answer.stopped {
				return
			}
			// One failed read keeps the routine, and the approval counts.
			rec, err := deps.RunStore.Get(t.Context(), res.RunID)
			require.NoError(t, err)
			require.Equal(t, RunStatusWaiting, rec.Status)
			readable.Store(true)
			waitForRunStatus(t, deps.RunStore, res.RunID, RunStatusCompleted, resumeSettleTimeout)
			runner.mu.Lock()
			defer runner.mu.Unlock()
			require.Len(t, runner.calls, 1)
		})
	}
}

// A stop that comes after the restart reaches the continued routine too.
func TestContinuedRunEndsWithItsAgent(t *testing.T) {
	poll := sourceStopPoll
	sourceStopPoll = 10 * time.Millisecond
	defer func() { sourceStopPoll = poll }()
	db := openFactoryTestDB(t)
	defer db.Close()
	runner := &blockedStep{started: make(chan struct{})}
	deps := fullExecutorDeps(t, db, runner)
	deps.RunVerdict = nil
	stop := make(chan struct{})
	deps.RunStore.SetSourceStopped(func(context.Context, string) (bool, error) {
		select {
		case <-stop:
			return true, nil
		default:
			return false, nil
		}
	})
	p := saveResumePipeline(t, deps.Store, "later", twoAgentSteps)
	insertInFlightRun(t, deps.RunStore, &RunRecord{ID: "run_later", WorkspaceID: "ws_test", PipelineID: p.ID, PipelineSlug: p.Slug,
		DefinitionHash: p.DefinitionHash, CurrentStepID: "first", StartedAt: time.Now(), InvocationSourceRunID: "agent-run"})
	_, _, err := NewWiredExecutor(deps).ResumeInterruptedRuns(t.Context(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	require.NoError(t, err)
	select {
	case <-runner.started:
	case <-time.After(resumeSettleTimeout):
		t.Fatal("the run did not go on")
	}
	close(stop)
	waitForRunStatus(t, deps.RunStore, "run_later", RunStatusCancelled, resumeSettleTimeout)
}

type countedScripts struct{ runs atomic.Int32 }

func (c *countedScripts) RunScript(context.Context, ScriptRunRequest) (ScriptRunResult, error) {
	c.runs.Add(1)
	return ScriptRunResult{}, nil
}

type blockedStep struct{ started chan struct{} }

func (b *blockedStep) RunStep(ctx context.Context, _ AgentStepRequest) (AgentStepResult, error) {
	close(b.started)
	<-ctx.Done()
	return AgentStepResult{}, ctx.Err()
}
