package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/pipeline"
)

// leftRoutine is a routine whose server went away while the agent of its first
// step was at work in its container.
type leftRoutine struct {
	*testing.T
	s        *Server
	pipeline string
	store    *pipeline.Store
	rs       *pipeline.RunStore
	runs     *pipeline.RunRegistry
	next     *endingStep
}

func newLeftRoutine(t *testing.T, orderly bool) *leftRoutine {
	t.Helper()
	s, _, _ := restartedChatServer(t, "ABSENT", false)
	s.container.(*recoveredProbeContainer).lives = true
	mustExec(t, s.db, `INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('m','ws','user','OWNER')`)
	now := time.Now()
	r := &leftRoutine{T: t, s: s, store: pipeline.NewStore(s.db), next: &endingStep{}}
	p, err := r.store.Save(t.Context(), pipeline.SaveInput{WorkspaceID: "ws", Slug: "plain", Name: "plain", Description: "d",
		DefinitionJSON: `{"dsl_version":"1.0","name":"plain","steps":[{"id":"first","type":"agent_run","agent_slug":"one","prompt":"do it"},{"id":"second","type":"agent_run","agent_slug":"two","prompt":"go on"}]}`,
		Author:         pipeline.AuthorMeta{Via: pipeline.AuthoredViaUser}, LastTestRunAt: &now, LastTestRunPassed: true, ApprovedBy: "user"})
	require.NoError(t, err)
	r.pipeline = p.ID

	// The earlier server. One that crashed writes nothing any more, one that
	// is updated leaves the routine and its agent to the next.
	runs, step := pipeline.NewRunRegistry(), &endingStep{started: make(chan struct{})}
	ctx, end := context.WithCancel(context.Background())
	over := make(chan struct{})
	go func() {
		defer close(over)
		_, _ = r.executor(step, runs).Run(ctx, pipeline.RunInput{PipelineID: p.ID, WorkspaceID: "ws", InvokingUserID: "user", Mode: pipeline.ModeRun, TriggeredVia: "manual", RunIDOverride: "run"})
	}()
	<-step.started
	runs.ServerLeaves()
	end()
	<-over
	rec, err := pipeline.NewRunStore(s.db).Get(t.Context(), "run")
	require.NoError(t, err)
	require.Equal(t, pipeline.RunStatusRunning, rec.Status)
	if !orderly {
		mustExec(t, s.db, `UPDATE pipeline_step_executions SET status='running',ended_at=NULL WHERE run_id='run'`)
	}
	r.runs = pipeline.NewRunRegistry()
	r.rs = pipeline.NewRunStore(s.db)
	return r
}

func (r *leftRoutine) executor(runner pipeline.AgentRunner, runs *pipeline.RunRegistry) *pipeline.Executor {
	rs := r.rs
	if rs == nil {
		rs = pipeline.NewRunStore(r.s.db)
	}
	return pipeline.NewWiredExecutor(pipeline.ExecutorDeps{Store: r.store, Resolver: pipeline.NewResolver(r.s.db), Runner: runner, DB: r.s.db, Runs: runs, RunStore: rs})
}

// agent records the agent run id of a step, at work in its container.
func (r *leftRoutine) agent(id, metadata string) {
	r.Helper()
	mustExec(r.T, r.s.db, `INSERT INTO agents(id,workspace_id,name,slug,status) VALUES(?1,'ws',?1,?1,'RUNNING')`, "agent-"+id)
	mustExec(r.T, r.s.db, `INSERT INTO journal_entries(id,workspace_id,agent_id,ts,entry_type,severity,actor_type,summary,payload,refs,trace_id,priority)
 VALUES('start-'||?1,'ws','agent-'||?1,strftime('%Y-%m-%dT%H:%M:%fZ','now'),'run.started','info','sidecar','started',json_object('metadata',json(?2)),'{}',?1,'normal')`, id, metadata)
	raw, err := json.Marshal(orchestrator.RunState{ID: id, WorkspaceID: "ws", AgentID: "agent-" + id, AgentSlug: "agent-" + id, ContainerID: "runtime", Status: "running", StartedAt: time.Now()})
	require.NoError(r, err)
	require.NoError(r, r.s.state.Set(r.Context(), "agent_runs", id, raw))
}

func (r *leftRoutine) resume() {
	r.Helper()
	resumed, interrupted, err := r.executor(r.next, r.runs).ResumeInterruptedRuns(r.Context(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	require.NoError(r, err)
	require.Equal(r, 1, resumed)
	require.Zero(r, interrupted)
}

func (r *leftRoutine) record(id string) (run orchestrator.RunState) {
	r.Helper()
	raw, err := r.s.state.Get(r.Context(), "agent_runs", id)
	require.NoError(r, err)
	require.NoError(r, json.Unmarshal(raw, &run))
	return run
}

// boot does what the next server does before it serves requests.
func (r *leftRoutine) boot() {
	r.Helper()
	r.rs.SetEarlierAgent(r.s.EarlierAgentAtWork)
	require.NoError(r, r.s.SettleEarlierRoutines(r.Context(), r.rs))
	r.resume()
}

func (r *leftRoutine) waits() {
	r.Helper()
	require.Eventually(r, func() bool { return r.rs.WaitingFor("run") == pipeline.EarlierAgentWait }, 20*time.Second, 10*time.Millisecond)
	time.Sleep(1500 * time.Millisecond) // it asks again
	require.Empty(r, r.next.ran(), "a step started beside the earlier agent")
}

func (r *leftRoutine) ends(want pipeline.RunStatus, ran ...string) {
	r.Helper()
	require.Eventually(r, func() bool {
		rec, err := r.rs.Get(r.Context(), "run")
		return err == nil && rec.Status == want
	}, 20*time.Second, 20*time.Millisecond)
	require.Equal(r, ran, r.next.ran())
	require.Empty(r, r.rs.WaitingFor("run"))
}

const stepOfRun = `{"pipeline_run_id":"run","step_id":"first","root_run_id":"run"}`

// After a restart the step at work starts again. The agent that the earlier
// server had started for it can still be at work: two on the same files.
func TestResumedRoutineNeverHasTwoAgentsOnOneStep(t *testing.T) {
	for name, tc := range map[string]struct {
		orderly  bool
		metadata string
		failed   string // the state of an earlier stop of the agent
	}{
		"crash":            {false, stepOfRun, ""},
		"update":           {true, stepOfRun, ""},
		"stop had failed":  {false, stepOfRun, "unconfirmed"},
		"called routine":   {false, `{"pipeline_run_id":"run-of-the-called","step_id":"first","root_run_id":"run"}`, ""},
		"no root recorded": {false, `{"pipeline_run_id":"run","step_id":"first"}`, ""},
	} {
		t.Run(name, func(t *testing.T) {
			r := newLeftRoutine(t, tc.orderly)
			r.agent("old", tc.metadata)
			if tc.failed != "" {
				run := r.record("old")
				run.StopRequest = &orchestrator.RunStopRequest{Origin: orchestrator.ChatStopOrigin, At: time.Now().Add(-time.Hour), State: tc.failed}
				raw, _ := json.Marshal(run)
				require.NoError(t, r.s.state.Set(t.Context(), "agent_runs", "old", raw))
			}
			mustExec(t, r.s.db, `INSERT INTO pipeline_runs(id,workspace_id,pipeline_id,pipeline_slug,status,mode,started_at) VALUES('over','ws',?,'plain','completed','run',?)`, r.pipeline, time.Now().UTC().Format(time.RFC3339))
			r.agent("foreign", `{}`)
			r.agent("of-another-routine", `{"pipeline_run_id":"over","root_run_id":"over"}`)
			r.boot()
			r.waits()
			r.s.recoverOrphanedRuns(t.Context())
			r.waits()
			r.s.resumeRequestedStops(t.Context()).Wait()
			r.ends(pipeline.RunStatusCompleted, "one", "two")
			if run := r.record("old"); run.Status != "cancelled" || run.StopOrigin != orchestrator.RoutineRestartOrigin {
				t.Fatalf("the earlier agent is %+v", run)
			}
			for _, id := range []string{"foreign", "of-another-routine", interruptedRun} {
				if run := r.record(id); run.StopRequest != nil || run.Status != "running" {
					t.Fatalf("%s was touched: %+v", id, run)
				}
			}
			var reason string
			require.NoError(t, r.s.db.QueryRow(`SELECT json_extract(payload,'$.reason') FROM journal_entries WHERE trace_id='old' AND entry_type='run.cancelled'`).Scan(&reason))
			require.Equal(t, "stopped_after_restart", reason)
		})
	}
}

func TestResumedRoutineGoesOnOnceTheEarlierAgentIsKnownToHaveEnded(t *testing.T) {
	t.Run("before the restart", func(t *testing.T) {
		r := newLeftRoutine(t, true)
		r.agent("old", stepOfRun)
		run := r.record("old")
		run.Status = "completed"
		raw, _ := json.Marshal(run)
		require.NoError(t, r.s.state.Set(t.Context(), "agent_runs", "old", raw))
		r.boot()
		r.ends(pipeline.RunStatusCompleted, "one", "two")
		require.Nil(t, r.record("old").StopRequest)
	})
	t.Run("while no server ran", func(t *testing.T) {
		r := newLeftRoutine(t, false)
		r.s.container.(*recoveredProbeContainer).lives = false
		r.agent("old", stepOfRun)
		r.boot()
		r.waits() // the record alone proves nothing
		r.s.recoverOrphanedRuns(t.Context())
		r.ends(pipeline.RunStatusCompleted, "one", "two")
	})
}

// Nobody can tell whether the earlier agent has ended. The step does not start,
// and the routine can be stopped or left to the next server.
func TestResumedRoutineDoesNotStartBesideAnUnconfirmedAgent(t *testing.T) {
	left := func(t *testing.T) *leftRoutine {
		r := newLeftRoutine(t, false)
		r.s.container.(*recoveredProbeContainer).err = errors.New("the runtime does not answer")
		r.agent("old", stepOfRun)
		return r
	}
	t.Run("stopped by a person", func(t *testing.T) {
		r := left(t)
		r.boot()
		r.s.recoverOrphanedRuns(t.Context())
		r.waits()
		require.NoError(t, r.runs.Cancel("run"))
		r.ends(pipeline.RunStatusCancelled)
		rec, err := r.rs.Get(t.Context(), "run")
		require.NoError(t, err)
		require.Contains(t, rec.ErrorMessage, "may still finish")
	})
	t.Run("the server leaves", func(t *testing.T) {
		r := left(t)
		ctx, leave := context.WithCancel(t.Context())
		r.rs.SetEarlierAgent(r.s.EarlierAgentAtWork)
		require.NoError(t, r.s.SettleEarlierRoutines(ctx, r.rs))
		_, _, err := r.executor(r.next, r.runs).ResumeInterruptedRuns(ctx, slog.New(slog.NewTextHandler(io.Discard, nil)))
		require.NoError(t, err)
		r.waits()
		r.runs.ServerLeaves()
		leave()
		require.Eventually(t, func() bool { return !r.runs.IsLive("run") }, 20*time.Second, 10*time.Millisecond)
		r.ends(pipeline.RunStatusRunning)
	})
	t.Run("the records cannot be read at first", func(t *testing.T) {
		r := left(t)
		var failing atomic.Bool
		failing.Store(true)
		r.rs.SetEarlierAgent(func(context.Context, string) (bool, error) {
			if failing.Load() {
				return false, errors.New("unreadable")
			}
			return false, nil
		})
		r.resume()
		r.waits()
		failing.Store(false)
		r.ends(pipeline.RunStatusCompleted, "one", "two")
	})
}

// If the earlier access cannot be ended, the caller resumes nothing.
func TestEarlierArtifactAccessEndsBeforeRoutinesGoOn(t *testing.T) {
	r := newLeftRoutine(t, false)
	mustExec(t, r.s.db, `INSERT INTO crews(id,workspace_id,name,slug) VALUES('crew','ws','C','crew')`)
	mustExec(t, r.s.db, `UPDATE agents SET crew_id='crew' WHERE id='agent'`)
	mustExec(t, r.s.db, `INSERT INTO artifact_unattended_runs(run_id,workspace_id,crew_id,agent_id,trigger_type,source_ref,capability_sha256,created_at,expires_at)
 VALUES('old','ws','crew','agent','ROUTINE','',?,'2027-01-01T00:00:00.000Z','2099-01-01T00:00:00.000Z')`, strings.Repeat("a", 64))
	open := func() (n int) {
		require.NoError(t, r.s.db.QueryRow(`SELECT count(*) FROM artifact_unattended_runs WHERE ended_at IS NULL`).Scan(&n))
		return n
	}
	mustExec(t, r.s.db, `CREATE TRIGGER refuse BEFORE UPDATE ON artifact_unattended_runs BEGIN SELECT RAISE(ABORT,'refused'); END`)
	require.Error(t, r.s.SettleEarlierRoutines(t.Context(), r.rs))
	require.Equal(t, 1, open())
	mustExec(t, r.s.db, `DROP TRIGGER refuse`)
	require.NoError(t, r.s.SettleEarlierRoutines(t.Context(), r.rs))
	require.Zero(t, open())
}
