package orchestrator

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/provider/bbolt"
	"github.com/crewship-ai/crewship/internal/ws"
)

// fullDisk refuses the writes of a run's record once it is told to.
type fullDisk struct {
	*bbolt.Provider
	set, update atomic.Bool // a stop writes from its own goroutine
}

func (s *fullDisk) Set(ctx context.Context, bucket, key string, value []byte) error {
	if bucket == "agent_runs" && s.set.Load() {
		return errors.New("disk full")
	}
	return s.Provider.Set(ctx, bucket, key, value)
}

func (s *fullDisk) Update(ctx context.Context, bucket, key string, fn func([]byte) ([]byte, error)) error {
	if bucket == "agent_runs" && s.update.Load() {
		return errors.New("disk full")
	}
	return s.Provider.Update(ctx, bucket, key, fn)
}

// The record names the process before the runtime is asked to start it, and the
// run takes it over in one write. A stop stored in between stays.
func TestStartIsRecordedBeforeItIsAskedFor(t *testing.T) {
	for _, tc := range []struct {
		name            string
		stopped, during bool
		noRecord, fails bool
	}{
		{name: "started"},
		{name: "stopped right before", stopped: true},
		{name: "its record was missing", noRecord: true},
		{name: "its record was missing, stopped while the runtime starts it", noRecord: true, during: true},
		{name: "the record cannot be written", fails: true},
		{name: "there is no record and none can be written", noRecord: true, fails: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := &fullDisk{Provider: openRunState(t, t.TempDir()+"/state.db")}
			state.set.Store(tc.noRecord)
			chat, stop := ws.NewRunStop(t.Context())
			defer stop.End()
			c := covNewRunContainer(covRunOpts{stream: "{}\n", tmuxStopOut: "ABSENT", tmuxAliveOut: "ABSENT"})
			route, asked := c.route, 0
			var atStart RunState
			c.route = func(cfg provider.ExecConfig) (*provider.ExecResult, error) {
				if len(cfg.Cmd) == 0 || cfg.Cmd[0] != "stdbuf" {
					return route(cfg)
				}
				if cfg.BeforeStart == nil {
					t.Fatal("nobody records the start")
				}
				if tc.stopped {
					if err := stop.Request(); err != nil {
						t.Error(err)
					}
				}
				state.update.Store(tc.fails)
				err := cfg.BeforeStart("agent-exec")
				state.update.Store(false)
				if err != nil {
					return nil, errors.Join(provider.ErrExecNotStarted, err)
				}
				if tc.during {
					state.set.Store(false)
					if err := stop.Request(); err != nil {
						t.Error(err)
					}
				}
				asked++
				atStart = storedRun(t, state.Provider, covRunID)
				res, err := route(cfg)
				if res != nil {
					res.ExecID = "agent-exec"
				}
				return res, err
			}
			err := New(c, state, covQuietLogger()).RunAgent(chat, covRunReq(), func(AgentEvent) {})
			stopped := tc.stopped || tc.during
			if tc.fails {
				if asked != 0 || !NothingStarted(err) {
					t.Fatalf("%d starts without a record, %v", asked, err)
				}
				return
			}
			if asked != 1 || atStart.StartingExecID != "agent-exec" || atStart.ContainerID != covRunReq().ContainerID || atStart.Status != "running" || (atStart.StopRequest != nil) != stopped {
				t.Fatalf("%d starts; the record at the start: %+v", asked, atStart)
			}
			run := storedRun(t, state.Provider, covRunID)
			if run.StartingExecID != "" || run.ExecID != "agent-exec" || (run.StopRequest != nil) != stopped || !stopped && err != nil {
				t.Fatalf("after the start: %+v, %v", run, err)
			}
		})
	}
}

// The server dies before it hears whether the agent started. The next one must
// not take the missing process for the end, whoever asks.
func TestNextServerDoesNotEndAnUnknownStart(t *testing.T) {
	state := openRunState(t, t.TempDir()+"/state.db")
	c := &settlingContainer{covContainer: covNewRunContainer(covRunOpts{tmuxStopOut: "ABSENT", tmuxAliveOut: "ABSENT"})}
	req := covRunReq()
	run := RunState{ID: covRunID, AgentID: req.AgentID, AgentSlug: req.AgentSlug, ContainerID: req.ContainerID, Status: "running"}
	if err := New(c, state, covQuietLogger()).noteStarting(run, "agent-exec"); err != nil {
		t.Fatal(err)
	}
	at := RunLocation{ContainerID: req.ContainerID, AgentSlug: req.AgentSlug, RunID: covRunID}
	for range 2 {
		next := New(c, state, covQuietLogger())
		if gone, err := next.StopRunAt(t.Context(), at); gone || !errors.Is(err, ErrStopNotConfirmed) {
			t.Fatalf("a stop took it for the end: %v %v", gone, err)
		}
		if _, err := next.RunIsAliveAt(t.Context(), at); err == nil {
			t.Fatal("it was told as not running")
		}
	}
	c.set(true)
	next := New(c, state, covQuietLogger())
	// The answer that rules a start out comes after the look for the process, so
	// only the next look counts.
	if gone, err := next.StopRunAt(t.Context(), at); gone || err == nil {
		t.Fatalf("the look from before the proof was used: %v %v", gone, err)
	}
	if gone, err := next.StopRunAt(t.Context(), at); !gone || err != nil {
		t.Fatalf("the proof did not end it: %v %v", gone, err)
	}
	if !storedRun(t, state, covRunID).StartRuledOut {
		t.Fatal("a further restart would ask again")
	}
}
