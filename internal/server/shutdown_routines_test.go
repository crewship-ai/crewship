package server

import (
	"context"
	"io"
	"log/slog"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/crewship-ai/crewship/internal/config"
	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/logging"
	"github.com/crewship-ai/crewship/internal/pipeline"
	"github.com/crewship-ai/crewship/internal/testutil"
)

// endingStep needs some time to end after its context did. Without started it
// answers at once.
type endingStep struct {
	started chan struct{}
	takes   time.Duration
	onEnd   func()
	mu      sync.Mutex
	agents  []string
}

func (r *endingStep) RunStep(ctx context.Context, q pipeline.AgentStepRequest) (pipeline.AgentStepResult, error) {
	r.mu.Lock()
	r.agents = append(r.agents, q.AgentSlug)
	r.mu.Unlock()
	if r.started == nil {
		return pipeline.AgentStepResult{Output: "ok"}, nil
	}
	close(r.started)
	<-ctx.Done()
	if r.onEnd != nil {
		r.onEnd()
	}
	time.Sleep(r.takes)
	return pipeline.AgentStepResult{}, ctx.Err()
}

func (r *endingStep) ran() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.agents...)
}

type endingJournal struct {
	mu    sync.Mutex
	ended []string
}

func (j *endingJournal) Emit(_ context.Context, e journal.Entry) (string, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if e.Type == journal.EntryPipelineRunFailed {
		status, _ := e.Payload["status"].(string)
		j.ended = append(j.ended, status)
	}
	return "j", nil
}

func (j *endingJournal) all() []string {
	j.mu.Lock()
	defer j.mu.Unlock()
	return append([]string(nil), j.ended...)
}

// A server that goes away stops the step at work, but nobody asked for the
// routine to end: the next server goes on with it. A routine that a person
// cancelled, before or during the shutdown, stays cancelled.
func TestShutdownLeavesRoutinesToTheNextServer(t *testing.T) {
	const cancelledBefore, cancelledDuring = "cancelled before", "cancelled during"
	for _, tc := range []struct {
		name      string
		takes     time.Duration
		routine   string
		detached  bool
		cancelled string
	}{
		{name: "a step that ends at once", takes: 50 * time.Millisecond},
		{name: "a step that needs a second", takes: time.Second},
		{name: "a step that needs four seconds", takes: 4 * time.Second},
		{name: "a run outside the server's context, as after an approval", takes: 50 * time.Millisecond, detached: true},
		{name: "two called routines deep", takes: 50 * time.Millisecond, routine: "outer"},
		{name: cancelledBefore, takes: time.Second, cancelled: cancelledBefore},
		{name: cancelledDuring, takes: time.Second, cancelled: cancelledDuring},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			db := testutil.MigratedDB(t)
			mustExec(t, db.DB, `INSERT INTO workspaces(id,name,slug) VALUES('ws','W','w')`)
			mustExec(t, db.DB, `INSERT INTO users(id,email,full_name) VALUES('u','u@example.test','U')`)
			mustExec(t, db.DB, `INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('m','ws','u','OWNER')`)
			cfg := config.Default()
			cfg.Auth.JWTSecret = "test-secret-for-interrupted-chat-32c"
			cfg.Storage.BasePath = filepath.Join(t.TempDir(), "s")
			s := newServerForTest(t, cfg, logging.New("error", "json", nil), &Deps{DB: db.DB, State: newMockState(), Container: &mockContainer{}})
			s.startedAt = time.Now()
			t.Cleanup(s.StopBackground)

			store, now, ids := pipeline.NewStore(db.DB), time.Now(), map[string]string{}
			for _, d := range [][2]string{
				{"plain", `[{"id":"first","type":"agent_run","agent_slug":"one","prompt":"do it"},{"id":"second","type":"agent_run","agent_slug":"two","prompt":"go on"}]`},
				{"middle", `[{"id":"call","type":"call_pipeline","pipeline_slug":"plain"}]`},
				{"outer", `[{"id":"call","type":"call_pipeline","pipeline_slug":"middle"}]`},
			} {
				p, err := store.Save(t.Context(), pipeline.SaveInput{WorkspaceID: "ws", Slug: d[0], Name: d[0], Description: "d",
					DefinitionJSON: `{"dsl_version":"1.0","name":"` + d[0] + `","steps":` + d[1] + `}`,
					Author:         pipeline.AuthorMeta{Via: pipeline.AuthoredViaUser}, LastTestRunAt: &now, LastTestRunPassed: true, ApprovedBy: "u"})
				require.NoError(t, err)
				ids[d[0]] = p.ID
			}
			if tc.routine == "" {
				tc.routine = "plain"
			}
			ended := &endingJournal{}
			executor := func(r pipeline.AgentRunner, runs *pipeline.RunRegistry) (*pipeline.Executor, *pipeline.RunStore) {
				rs := pipeline.NewRunStore(db.DB)
				return pipeline.NewWiredExecutor(pipeline.ExecutorDeps{Store: store, Resolver: pipeline.NewResolver(db.DB), Runner: r, DB: db.DB, Runs: runs, RunStore: rs, Emitter: ended}), rs
			}

			runs := pipeline.NewRunRegistry()
			s.APIRouter().PipelinesHandler.SetRunRegistry(runs)
			server, stop := context.WithCancel(context.Background())
			s.runCancel = stop
			parent := server
			if tc.detached {
				parent = context.Background()
			}
			step := &endingStep{started: make(chan struct{}), takes: tc.takes}
			if tc.cancelled == cancelledDuring {
				step.onEnd = func() { _ = runs.Cancel("run") }
			}
			exec, rs := executor(step, runs)
			over := make(chan *pipeline.RunResult, 1)
			go func() {
				res, _ := exec.Run(parent, pipeline.RunInput{PipelineID: ids[tc.routine], WorkspaceID: "ws", InvokingUserID: "u", Mode: pipeline.ModeRun, TriggeredVia: "manual", RunIDOverride: "run"})
				over <- res
			}()
			select {
			case <-step.started:
			case <-time.After(20 * time.Second):
				t.Fatal("the step did not start")
			}
			if tc.cancelled == cancelledBefore {
				require.NoError(t, runs.Cancel("run"))
			}
			_ = s.Shutdown()

			var res *pipeline.RunResult
			select {
			case res = <-over:
			default:
				t.Fatal("the server ended before its routine: the step's script could go on")
			}
			rec, err := rs.Get(t.Context(), "run")
			require.NoError(t, err)
			next := &endingStep{}
			exec2, rs2 := executor(next, pipeline.NewRunRegistry())
			quiet := slog.New(slog.NewTextHandler(io.Discard, nil))

			if tc.cancelled != "" {
				require.Equal(t, pipeline.RunStatusCancelled, rec.Status, rec.ErrorMessage)
				require.Equal(t, "CANCELLED", res.Status)
				resumed, _, err := exec2.ResumeInterruptedRuns(t.Context(), quiet)
				require.NoError(t, err)
				require.Zero(t, resumed)
				require.Empty(t, next.ran())
				return
			}
			require.Equal(t, pipeline.RunStatusRunning, rec.Status, rec.ErrorMessage)
			require.Equal(t, "RUNNING", res.Status)
			require.Empty(t, ended.all(), "the journal says that a run ended which goes on")
			resumed, interrupted, err := exec2.ResumeInterruptedRuns(t.Context(), quiet)
			require.NoError(t, err)
			require.Equal(t, 1, resumed)
			require.Zero(t, interrupted)
			require.Eventually(t, func() bool {
				rec, err := rs2.Get(t.Context(), "run")
				return err == nil && rec.Status == pipeline.RunStatusCompleted
			}, 20*time.Second, 20*time.Millisecond)
			require.Equal(t, []string{"one", "two"}, next.ran())
		})
	}
}

func TestShutdownDoesNotWaitForAStuckStart(t *testing.T) {
	stuck := make(chan struct{})
	defer close(stuck)
	require.False(t, endsWithin(func() { <-stuck }, 20*time.Millisecond))
	require.True(t, endsWithin(func() {}, 10*time.Second))
}

// Whoever ends the server's context, the runs in it know by then that nobody
// cancelled them.
func TestRunContextEndsOnlyAfterTheServerLeft(t *testing.T) {
	for _, by := range []string{"the parent", "the server"} {
		t.Run(by, func(t *testing.T) {
			s := newTestServerForT(t)
			runs := pipeline.NewRunRegistry()
			s.APIRouter().PipelinesHandler.SetRunRegistry(runs)
			parent, endParent := context.WithCancel(t.Context())
			defer endParent()
			ctx, cancel := s.runContext(parent)
			defer cancel()
			run, release, err := runs.Acquire(ctx, pipeline.AcquireOpts{RunID: "r", WorkspaceID: "ws"})
			require.NoError(t, err)
			defer release()
			if by == "the parent" {
				endParent()
			} else {
				cancel()
			}
			<-run.Done()
			require.True(t, runs.EndsWithServer(run), "the run reads as cancelled")
		})
	}
}
