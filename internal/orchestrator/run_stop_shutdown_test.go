package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/provider/bbolt"
	"github.com/crewship-ai/crewship/internal/ws"
)

func openRunState(t *testing.T, path string) *bbolt.Provider {
	t.Helper()
	state, err := bbolt.New(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = state.Close() })
	return state
}

func storedRun(t *testing.T, state provider.StateProvider, id string) (run RunState) {
	t.Helper()
	raw, err := state.Get(t.Context(), "agent_runs", id)
	if err == nil {
		err = json.Unmarshal(raw, &run)
	}
	if err != nil {
		t.Fatal(err)
	}
	return run
}

// A server that is going down has ended the run's context already. A stop that
// it still accepts must reach the next server, which finishes it.
func TestStopDuringShutdownReachesTheNextServer(t *testing.T) {
	for _, status := range []string{"running", "cancelled"} {
		t.Run(status, func(t *testing.T) {
			path := t.TempDir() + "/state.db"
			state := openRunState(t, path)
			raw, _ := json.Marshal(RunState{ID: "run", AgentID: "agent", AgentSlug: "agent", ContainerID: "container", ChatID: "chat", Status: status})
			if err := state.Set(t.Context(), "agent_runs", "run", raw); err != nil {
				t.Fatal(err)
			}
			o := New(&mockContainer{}, state, covQuietLogger())
			server, shutdown := context.WithCancel(context.Background())
			chat, stop := ws.NewRunStop(server)
			defer stop.End()
			req := AgentRunRequest{RunID: "run", AgentID: "agent", AgentSlug: "agent", ContainerID: "container"}
			_, release, err := o.trackAgentRun(chat, &req)
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			shutdown()
			if o.explicitStopCaused(chat, "run") {
				t.Fatal("a shutdown is not a person's stop")
			}
			if err := stop.Request(); err != nil {
				t.Fatalf("a stop that could be stored was refused: %v", err)
			}
			if !o.explicitStopCaused(chat, "run") {
				t.Fatal("the run does not know that a person stopped it")
			}
			select {
			case <-o.RunStopRequested("run"):
			default:
				t.Fatal("routines of the run were not told")
			}
			if err := state.Close(); err != nil {
				t.Fatal(err)
			}

			state = openRunState(t, path)
			next := New(covNewRunContainer(covRunOpts{tmuxStopOut: "ABSENT"}), state, covQuietLogger())
			if stopped, err := next.StopRecorded(t.Context(), "run"); err != nil || !stopped {
				t.Fatalf("the accepted stop is lost: %v %v", stopped, err)
			}
			run := storedRun(t, state, "run")
			if run.StopRequest.Origin != ChatStopOrigin || !run.StopUnderWay() {
				t.Fatalf("stored stop = %+v", run.StopRequest)
			}
			if status != "running" {
				return
			}
			if err := next.ResumeStop(t.Context(), run, func(context.Context) bool { return true }); err != nil {
				t.Fatal(err)
			}
			if run = storedRun(t, state, "run"); run.Status != "cancelled" || run.StopOrigin != ChatStopOrigin || !run.StopJournalPending {
				t.Fatalf("the next server did not finish the stop: %+v", run)
			}
		})
	}
}

func TestStopThatCannotBeStoredIsRefused(t *testing.T) {
	state := openRunState(t, t.TempDir()+"/state.db")
	o := New(&mockContainer{}, state, covQuietLogger())
	chat, stop := ws.NewRunStop(context.Background())
	defer stop.End()
	defer o.noteStopRequest(chat, "run")()
	_ = state.Close()
	if err := stop.Request(); !errors.Is(err, ws.ErrStopNotTaken) {
		t.Fatalf("a stop that nobody stored was accepted: %v", err)
	}
	if chat.Err() != nil || ws.StopRequested(chat) {
		t.Fatal("a refused stop acted all the same")
	}
}

// stopBetween stores a stop at the worst moment: after the record was read, or
// right before a transaction that reads it.
type stopBetween struct {
	*bbolt.Provider
	store func()
}

func (s *stopBetween) Get(ctx context.Context, bucket, key string) ([]byte, error) {
	raw, err := s.Provider.Get(ctx, bucket, key)
	s.store()
	return raw, err
}

func (s *stopBetween) Update(ctx context.Context, bucket, key string, fn func([]byte) ([]byte, error)) error {
	s.store()
	return s.Provider.Update(ctx, bucket, key, fn)
}

func TestRunStatusKeepsAStopStoredMeanwhile(t *testing.T) {
	inner := openRunState(t, t.TempDir()+"/state.db")
	raw, _ := json.Marshal(RunState{ID: "run", AgentID: "agent", Status: "running"})
	if err := inner.Set(t.Context(), "agent_runs", "run", raw); err != nil {
		t.Fatal(err)
	}
	other := New(&mockContainer{}, inner, covQuietLogger())
	o := New(&mockContainer{}, &stopBetween{Provider: inner, store: func() {
		if stored, err := other.storeStopRequest("run", ChatStopOrigin); err != nil || !stored {
			t.Errorf("the stop was not stored: %v %v", stored, err)
		}
	}}, covQuietLogger())
	o.updateRunStatusForRun(t.Context(), AgentRunRequest{RunID: "run"}, "run", "cancelled")
	if run := storedRun(t, inner, "run"); run.Status != "cancelled" || run.StopRequest == nil {
		t.Fatalf("status %s, stop %+v", run.Status, run.StopRequest)
	}
}

// noRunRecord refuses the first record of a run, as a full disk does.
type noRunRecord struct {
	*bbolt.Provider
	refuse bool
}

func (s *noRunRecord) Set(ctx context.Context, bucket, key string, value []byte) error {
	if bucket == "agent_runs" && s.refuse {
		return errors.New("disk full")
	}
	return s.Provider.Set(ctx, bucket, key, value)
}

func (s *noRunRecord) Update(ctx context.Context, bucket, key string, fn func([]byte) ([]byte, error)) error {
	if bucket == "agent_runs" && s.refuse {
		return errors.New("disk full")
	}
	return s.Provider.Update(ctx, bucket, key, fn)
}

// The agent starts even when its record could not be stored. A stop is accepted
// only once a record carries it.
func TestStopOfARunWithoutARecord(t *testing.T) {
	for _, recovers := range []bool{true, false} {
		inner := openRunState(t, t.TempDir()+"/state.db")
		state := &noRunRecord{Provider: inner, refuse: true}
		chat, stop := ws.NewRunStop(t.Context())
		c := covNewRunContainer(covRunOpts{tmuxStopOut: "ABSENT", tmuxAliveOut: "ABSENT"})
		route, asked := c.route, false
		var answer error
		c.route = func(cfg provider.ExecConfig) (*provider.ExecResult, error) {
			if len(cfg.Cmd) > 0 && cfg.Cmd[0] == "stdbuf" && !asked {
				asked, state.refuse = true, !recovers
				answer = stop.Request()
				if stored, err := inner.Get(t.Context(), "agent_runs", covRunID); recovers && (err != nil || stored == nil || storedRun(t, inner, covRunID).StopRequest == nil) {
					t.Errorf("accepted without a record: %v", err)
				}
			}
			return route(cfg)
		}
		_ = New(c, state, covQuietLogger()).RunAgent(chat, covRunReq(), func(AgentEvent) {})
		stop.End()
		if !asked || (answer == nil) != recovers || !recovers && !errors.Is(answer, ws.ErrStopNotTaken) {
			t.Fatalf("recovers=%v: asked %v, answer %v", recovers, asked, answer)
		}
	}
}

// clickBefore lets a person press Stop right before one transaction.
type clickBefore struct {
	*bbolt.Provider
	armed atomic.Bool
	click func()
}

func (s *clickBefore) Update(ctx context.Context, bucket, key string, fn func([]byte) ([]byte, error)) error {
	if s.armed.CompareAndSwap(true, false) {
		s.click()
	}
	return s.Provider.Update(ctx, bucket, key, fn)
}

// The end of the agent cannot be confirmed in any of these cases. What is stored
// decides who deals with the stop: the next server, or the person once more.
func TestUnconfirmedEndKeepsTheStopItBelongsTo(t *testing.T) {
	for _, tc := range []struct {
		name            string
		goingDown       bool // the server ends the run before anybody clicks
		click           bool
		agent           bool // the click is on the agent, not in the chat
		stored, resumed bool
	}{
		{"nobody clicked while the server went down", true, false, false, false, false},
		{"a click while the server goes down is left to the next server", true, true, false, true, true},
		{"the chat's stop did not get through", false, true, false, true, false},
		{"the agent's stop did not get through", false, true, true, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inner := openRunState(t, t.TempDir()+"/state.db")
			state := &clickBefore{Provider: inner}
			server, shutdown := context.WithCancel(context.Background())
			defer shutdown()
			chat, stop := ws.NewRunStop(server)
			defer stop.End()
			answer, clicked := error(nil), false
			state.click = func() { clicked, answer = true, stop.Request() }
			c := covNewRunContainer(covRunOpts{agentRunning: true}) // the stop probe says nothing
			o := New(c, state, covQuietLogger())
			route := c.route
			c.route = func(cfg provider.ExecConfig) (*provider.ExecResult, error) {
				switch {
				case len(cfg.Cmd) > 0 && cfg.Cmd[0] == "stdbuf" && tc.goingDown:
					shutdown()
				case len(cfg.Cmd) > 0 && cfg.Cmd[0] == "stdbuf" && tc.agent:
					clicked = true
					v, _ := o.agentRuns.Load(covRunID)
					run := v.(*agentRunControl)
					run.mu.Lock()
					run.stopped = true
					run.mu.Unlock()
					o.recordStopRequest(covRunID, "agent_stop")
					run.handOver()
				case len(cfg.Cmd) > 0 && cfg.Cmd[0] == "stdbuf" && tc.click:
					state.click()
				case tc.goingDown && tc.click && !clicked && isStopProbe(covScript(cfg)+"\n"+covStdin(cfg)):
					state.armed.Store(true) // the next thing stored is the result of this probe
				}
				return route(cfg)
			}
			if err := o.RunAgent(chat, covRunReq(), func(AgentEvent) {}); !errors.Is(err, ErrDetachedStillRunning) {
				t.Fatalf("the run ended with %v", err)
			}
			if tc.goingDown && tc.click && !clicked {
				// Nothing was written over it, so nobody was there to click before.
				state.click()
			}
			if clicked != tc.click || answer != nil {
				t.Fatalf("clicked %v, answer %v", clicked, answer)
			}
			run := storedRun(t, inner, covRunID)
			if run.Status != "running" || (run.StopRequest != nil) != tc.stored || run.StopUnderWay() != tc.resumed {
				t.Fatalf("status %s, stop %+v; the next server resumes it: %v", run.Status, run.StopRequest, run.StopUnderWay())
			}
		})
	}
}
