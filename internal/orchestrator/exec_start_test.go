package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/provider/bbolt"
	"github.com/crewship-ai/crewship/internal/ws"
)

// settlingContainer rules a late start out only once it is told to.
type settlingContainer struct {
	*covContainer
	mu      sync.Mutex
	settled bool
	asked   int
}

func (c *settlingContainer) SettleExec(_ context.Context, _, execID string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.asked++
	if execID != "agent-exec" || !c.settled {
		return errors.New("it may still start")
	}
	return nil
}

func (c *settlingContainer) set(settled bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.settled = settled
}

func (c *settlingContainer) looks() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.asked
}

// stopAgentRun does what StopAgent does to a run whose creation was admitted.
func stopAgentRun(o *Orchestrator, runID string) {
	v, _ := o.agentRuns.Load(runID)
	run := v.(*agentRunControl)
	run.mu.Lock()
	run.stopped = true
	run.mu.Unlock()
	o.recordStopRequest(runID, "agent_stop")
	o.stopRequests.request(runID)
}

// The run is stopped, or not, between the admitted creation and the start.
func TestRunWhoseProcessNeverStarted(t *testing.T) {
	for _, tc := range []struct{ name, stop, status string }{
		{"nobody stopped it", "", "error"},
		{"its chat was stopped", "chat", "cancelled"},
		{"its agent was stopped", "agent", "cancelled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := openRunState(t, t.TempDir()+"/state.db")
			chat, stop := ws.NewRunStop(t.Context())
			defer stop.End()
			c := covNewRunContainer(covRunOpts{stream: "{}\n", tmuxStopOut: "ABSENT"})
			o := New(c, state, covQuietLogger())
			route, fails := c.route, true
			c.route = func(cfg provider.ExecConfig) (*provider.ExecResult, error) {
				if len(cfg.Cmd) > 0 && cfg.Cmd[0] == "stdbuf" && fails {
					var cause error = errors.New("exec create: HTTP 500")
					switch tc.stop {
					case "chat":
						if err := stop.Request(); err != nil {
							t.Error(err)
						}
						cause = chat.Err()
					case "agent":
						stopAgentRun(o, covRunID)
					}
					return nil, errors.Join(provider.ErrExecNotStarted, cause)
				}
				return route(cfg)
			}
			err := o.RunAgent(chat, covRunReq(), func(AgentEvent) {})
			if !NothingStarted(err) || errors.Is(err, ErrDetachedStillRunning) ||
				errors.Is(err, ErrExecutionStopConfirmed) != (tc.stop == "chat") || errors.Is(err, ErrAgentStopped) != (tc.stop == "agent") {
				t.Fatalf("the run ended with %v", err)
			}
			run := storedRun(t, state, covRunID)
			if run.Status != tc.status || !o.RunProvenGone(covRunID) {
				t.Fatalf("status %s, want %s", run.Status, tc.status)
			}
			if tc.stop == "agent" {
				if ok, err := o.ConfirmAgentStop(t.Context(), RunLocation{ContainerID: run.ContainerID, AgentSlug: run.AgentSlug, RunID: covRunID}); err != nil || !ok {
					t.Fatalf("the stop of the agent is not confirmed: %v %v", ok, err)
				}
			}
			fails = false
			next := covRunReq()
			next.RunID = "run-cov2"
			if err := o.RunAgent(t.Context(), next, func(AgentEvent) {}); err != nil {
				t.Fatalf("the agent does not take the next message: %v", err)
			}
		})
	}
}

// Finding no process does not free the agent while a start may be on its way.
func TestUnknownStartHoldsTheAgentUntilItIsRuledOut(t *testing.T) {
	for _, tc := range []struct {
		name, status, origin string
		stopped              bool
	}{
		{"nobody stopped it", "error", DetachedConfirmedGoneOrigin, false},
		{"its chat was stopped", "cancelled", ChatStopOrigin, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := openRunState(t, t.TempDir()+"/state.db")
			chat, stop := ws.NewRunStop(t.Context())
			defer stop.End()
			c := &settlingContainer{covContainer: covNewRunContainer(covRunOpts{stream: "{}\n", tmuxStopOut: "ABSENT"})}
			o := New(c, state, covQuietLogger())
			o.SetDetachedExecMonitoring(50*time.Millisecond, 5*time.Millisecond)
			route, lost := c.route, true
			c.route = func(cfg provider.ExecConfig) (*provider.ExecResult, error) {
				if len(cfg.Cmd) > 0 && cfg.Cmd[0] == "stdbuf" && lost {
					lost = false
					if tc.stopped {
						if err := stop.Request(); err != nil {
							t.Error(err)
						}
					}
					return nil, &provider.ExecStartUnknownError{ExecID: "agent-exec", Err: errors.New("exec attach: EOF")}
				}
				return route(cfg)
			}
			req := covRunReq()
			err := o.RunAgent(chat, req, func(AgentEvent) {})
			if !errors.Is(err, ErrDetachedStillRunning) || NothingStarted(err) || errors.Is(err, ErrExecutionStopConfirmed) {
				t.Fatalf("the run ended with %v", err)
			}
			for until := time.Now().Add(5 * time.Second); c.looks() < 3; time.Sleep(time.Millisecond) {
				if time.Now().After(until) {
					t.Fatal("nobody asks the runtime")
				}
			}
			next := covRunReq()
			next.RunID = "run-cov2"
			if err := o.RunAgent(t.Context(), next, func(AgentEvent) {}); !errors.Is(err, ErrAgentDetachedBusy) {
				t.Fatalf("a second agent was let in: %v", err)
			}
			if run := storedRun(t, state, covRunID); run.Status != "running" || o.RunProvenGone(covRunID) {
				t.Fatalf("the unknown start was told as %s", run.Status)
			}

			// Another way to stop it must not take the empty container for an end.
			at := RunLocation{ContainerID: req.ContainerID, AgentSlug: req.AgentSlug, RunID: covRunID}
			if gone, err := o.StopRunAt(t.Context(), at); gone || !errors.Is(err, ErrStopNotConfirmed) {
				t.Fatalf("a stop took the unknown start for an end: %v %v", gone, err)
			}
			if _, err := o.RunIsAliveAt(t.Context(), at); err == nil {
				t.Fatal("the unknown start was told as not running")
			}
			if tc.stopped {
				// It waits for the agent as long as it may: the start can still follow.
				short, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
				err := o.StopRecoveredChatRun(short, covRunID)
				cancel()
				if !errors.Is(err, ErrStopNotConfirmed) {
					t.Fatalf("a repeated stop was answered with %v", err)
				}
			}

			c.set(true)
			for until := time.Now().Add(5 * time.Second); !o.RunProvenGone(covRunID); time.Sleep(time.Millisecond) {
				if time.Now().After(until) {
					t.Fatal("the proof did not free the agent")
				}
			}
			if run := storedRun(t, state, covRunID); run.Status != tc.status || run.StopOrigin != tc.origin || !run.StopJournalPending {
				t.Fatalf("settled as %+v", run)
			}
			if err := o.RunAgent(t.Context(), next, func(AgentEvent) {}); err != nil {
				t.Fatalf("the agent does not take the next message: %v", err)
			}
		})
	}
}

// The agent appears after its stop has found nothing, and leaves a command
// behind when it is ended. The look from before it started proves nothing.
func TestLateStartIsSearchedForWhatItLeft(t *testing.T) {
	state := openRunState(t, t.TempDir()+"/state.db")
	chat, stop := ws.NewRunStop(t.Context())
	defer stop.End()
	c := &settlingContainer{covContainer: covNewRunContainer(covRunOpts{tmuxStopOut: "ABSENT"})}
	o := New(c, state, covQuietLogger())
	o.SetDetachedExecMonitoring(50*time.Millisecond, 5*time.Millisecond)
	route := c.route
	var appeared atomic.Bool
	c.route = func(cfg provider.ExecConfig) (*provider.ExecResult, error) {
		if isLeftoverLook(cfg) {
			if appeared.Load() {
				return covResult("look", "LEFT"), nil
			}
			return covResult("look", "NOTHING"), nil
		}
		if len(cfg.Cmd) > 0 && cfg.Cmd[0] == "stdbuf" {
			if err := stop.Request(); err != nil {
				t.Error(err)
			}
			return nil, &provider.ExecStartUnknownError{ExecID: "agent-exec", Err: errors.New("exec attach: EOF")}
		}
		return route(cfg)
	}
	req := covRunReq()
	if err := o.RunAgent(chat, req, func(AgentEvent) {}); !errors.Is(err, ErrDetachedStillRunning) {
		t.Fatalf("the run ended with %v", err)
	}
	at := RunLocation{ContainerID: req.ContainerID, AgentSlug: req.AgentSlug, RunID: covRunID}
	if gone, err := o.StopRunAt(t.Context(), at); gone || !errors.Is(err, ErrStopNotConfirmed) {
		t.Fatalf("a stop took the unknown start for an end: %v %v", gone, err)
	}
	for until := time.Now().Add(5 * time.Second); c.looks() < 2; time.Sleep(time.Millisecond) {
		if time.Now().After(until) {
			t.Fatal("nobody asks the runtime")
		}
	}
	appeared.Store(true)
	c.set(true)
	for until := time.Now().Add(10 * time.Second); !o.RunProvenGone(covRunID); time.Sleep(time.Millisecond) {
		if time.Now().After(until) {
			t.Fatal("the proof did not free the agent")
		}
	}
	if !o.StopLeftCommands(covRunID) {
		t.Fatal("the stop is told as complete although a command works on")
	}
}

// lateStop stores a stop at the moment the hold asks whether there was one: after
// its last look, before it closes the run.
type lateStop struct {
	*bbolt.Provider
	press func()
	once  sync.Once
}

func (s *lateStop) Get(ctx context.Context, bucket, key string) ([]byte, error) {
	pcs := make([]uintptr, 16)
	frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs)])
	f, more := frames.Next()
	if strings.HasSuffix(f.Function, ".StopRecorded") && more {
		if f, _ = frames.Next(); strings.HasSuffix(f.Function, ".endUnknownStart") {
			s.once.Do(s.press)
		}
	}
	return s.Provider.Get(ctx, bucket, key)
}

func TestStopPressedWhileAnUnknownStartIsClosedLooksForWhatIsLeft(t *testing.T) {
	for _, tc := range []struct {
		look string
		left bool
	}{{"LEFT", true}, {"NOTHING", false}} {
		t.Run(tc.look, func(t *testing.T) {
			state := &lateStop{Provider: openRunState(t, t.TempDir()+"/state.db")}
			c := &settlingContainer{covContainer: covNewRunContainer(covRunOpts{tmuxStopOut: "ABSENT"}), settled: true}
			o := New(c, state, covQuietLogger())
			o.SetDetachedExecMonitoring(50*time.Millisecond, 5*time.Millisecond)
			var pressed atomic.Bool
			state.press = func() {
				o.recordStopRequest(covRunID, "agent_stop")
				pressed.Store(true)
			}
			route := c.route
			c.route = func(cfg provider.ExecConfig) (*provider.ExecResult, error) {
				if isLeftoverLook(cfg) {
					return covResult("look", tc.look), nil
				}
				if len(cfg.Cmd) > 0 && cfg.Cmd[0] == "stdbuf" {
					return nil, &provider.ExecStartUnknownError{ExecID: "agent-exec", Err: errors.New("exec attach: EOF")}
				}
				return route(cfg)
			}
			if err := o.RunAgent(t.Context(), covRunReq(), func(AgentEvent) {}); !errors.Is(err, ErrDetachedStillRunning) {
				t.Fatalf("the run ended with %v", err)
			}
			for until := time.Now().Add(10 * time.Second); !o.RunProvenGone(covRunID); time.Sleep(time.Millisecond) {
				if time.Now().After(until) {
					t.Fatal("the proof did not free the agent")
				}
			}
			if !pressed.Load() {
				t.Fatal("the stop was not pressed in time")
			}
			if run := storedRun(t, state.Provider, covRunID); run.Status != "cancelled" || run.CommandMayFinish != tc.left {
				t.Fatalf("status %s, a command may finish: %v, want %v", run.Status, run.CommandMayFinish, tc.left)
			}
			if o.StopLeftCommands(covRunID) != tc.left {
				t.Fatalf("whoever waits for the stop is told %v", !tc.left)
			}
		})
	}
}

// Nobody looked, nothing is left, something is left: only the second is a clean
// stop. The next server reads the same.
func TestHeldRunIsCleanlyStoppedOnlyAfterALook(t *testing.T) {
	for _, tc := range []struct {
		name, look    string
		stopped, left bool
	}{
		{"nobody looked", "", true, true},
		{"nothing is left", "NOTHING", true, false},
		{"something is left", "LEFT", true, true},
		{"nobody stopped it", "", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := openRunState(t, t.TempDir()+"/state.db")
			c := covNewRunContainer(covRunOpts{tmuxStopOut: "ABSENT"})
			route := c.route
			c.route = func(cfg provider.ExecConfig) (*provider.ExecResult, error) {
				if isLeftoverLook(cfg) {
					return covResult("look", tc.look), nil
				}
				return route(cfg)
			}
			o := New(c, state, covQuietLogger())
			run := RunState{ID: covRunID, AgentID: "a1", AgentSlug: "eva", ContainerID: "c1", Status: "running"}
			raw, err := json.Marshal(run)
			if err != nil {
				t.Fatal(err)
			}
			if err := state.Set(t.Context(), "agent_runs", covRunID, raw); err != nil {
				t.Fatal(err)
			}
			if tc.stopped {
				o.recordStopRequest(covRunID, "agent_stop")
				o.stopRequests.request(covRunID)
			}
			if tc.look != "" {
				o.admitLeftovers(t.Context(), RunLocation{ContainerID: "c1", AgentSlug: "eva", RunID: covRunID})
			}
			if _, changed, err := o.persistDetachedTerminal(state, covRunID, "cancelled", "agent_stop"); err != nil || !changed {
				t.Fatalf("not settled: %v %v", changed, err)
			}
			if got := storedRun(t, state, covRunID); got.CommandMayFinish != tc.left || o.StopLeftCommands(covRunID) != tc.left {
				t.Fatalf("a command may finish: stored %v, told %v, want %v", got.CommandMayFinish, o.StopLeftCommands(covRunID), tc.left)
			}
		})
	}
}

// stopAtWrite presses Stop at one of two moments of the last write of a hold:
// before it reads the record, or after that, in the write itself.
type stopAtWrite struct {
	*bbolt.Provider
	inWrite bool
	press   func()
	once    sync.Once
}

func calledBy(name string) bool {
	pcs := make([]uintptr, 16)
	f, _ := runtime.CallersFrames(pcs[:runtime.Callers(3, pcs)]).Next()
	return strings.HasSuffix(f.Function, name)
}

func (s *stopAtWrite) Get(ctx context.Context, bucket, key string) ([]byte, error) {
	if !s.inWrite && calledBy(".persistDetachedTerminal") {
		s.once.Do(s.press)
	}
	return s.Provider.Get(ctx, bucket, key)
}

func (s *stopAtWrite) Update(ctx context.Context, bucket, key string, fn func([]byte) ([]byte, error)) error {
	if s.inWrite && calledBy(".persistDetachedTerminal") {
		s.once.Do(s.press)
	}
	return s.Provider.Update(ctx, bucket, key, fn)
}

// The hold has asked whether there was a stop, and was told no. Whoever presses
// Stop now must not hear a clean answer unless somebody looked.
func TestStopDuringTheLastWriteIsNotAnsweredCleanWithoutALook(t *testing.T) {
	for _, tc := range []struct {
		name, look string
		inWrite    bool
		want       AgentStopOutcome
	}{
		{"before the record is read, a command is left", "LEFT", false, AgentStopCommandMayFinish},
		{"before the record is read, nothing is left", "NOTHING", false, AgentStopStopped},
		{"in the write, nobody could look", "NOTHING", true, AgentStopCommandMayFinish},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := &stopAtWrite{Provider: openRunState(t, t.TempDir()+"/state.db"), inWrite: tc.inWrite}
			c := &settlingContainer{covContainer: covNewRunContainer(covRunOpts{tmuxStopOut: "ABSENT"}), settled: true}
			o := New(c, state, covQuietLogger())
			o.SetDetachedExecMonitoring(50*time.Millisecond, 5*time.Millisecond)
			type answer struct {
				outcome AgentStopOutcome
				err     error
			}
			answers := make(chan answer, 1)
			state.press = func() {
				go func() {
					ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
					defer cancel()
					out, err := o.StopAgentOutcome(ctx, covRunReq().AgentID)
					answers <- answer{out, err}
				}()
				for until := time.Now().Add(5 * time.Second); time.Now().Before(until); time.Sleep(time.Millisecond) {
					if storedRun(t, state.Provider, covRunID).StopRequest != nil {
						return
					}
				}
				t.Error("the stop was not stored in time")
			}
			route := c.route
			c.route = func(cfg provider.ExecConfig) (*provider.ExecResult, error) {
				if isLeftoverLook(cfg) {
					return covResult("look", tc.look), nil
				}
				if len(cfg.Cmd) > 0 && cfg.Cmd[0] == "stdbuf" {
					return nil, &provider.ExecStartUnknownError{ExecID: "agent-exec", Err: errors.New("exec attach: EOF")}
				}
				return route(cfg)
			}
			if err := o.RunAgent(t.Context(), covRunReq(), func(AgentEvent) {}); !errors.Is(err, ErrDetachedStillRunning) {
				t.Fatalf("the run ended with %v", err)
			}
			a := <-answers
			run := storedRun(t, state.Provider, covRunID)
			if a.err != nil || a.outcome != tc.want || run.StopOrigin != "agent_stop" || run.Status != "cancelled" || run.CommandMayFinish != (tc.want == AgentStopCommandMayFinish) {
				t.Fatalf("answered %q, %v, want %q; recorded %s (%s), a command may finish: %v", a.outcome, a.err, tc.want, run.Status, run.StopOrigin, run.CommandMayFinish)
			}
		})
	}
}

// The run has ended by itself, and its record says so, before Stop gets to it.
func TestStopOfARunThatHasJustEndedLooksForWhatIsLeft(t *testing.T) {
	for look, want := range map[string]AgentStopOutcome{"LEFT": AgentStopCommandMayFinish, "NOTHING": AgentStopStopped} {
		t.Run(look, func(t *testing.T) {
			state := openRunState(t, t.TempDir()+"/state.db")
			c := covNewRunContainer(covRunOpts{tmuxStopOut: "ABSENT"})
			route := c.route
			c.route = func(cfg provider.ExecConfig) (*provider.ExecResult, error) {
				if isLeftoverLook(cfg) {
					return covResult("look", look), nil
				}
				return route(cfg)
			}
			o := New(c, state, covQuietLogger())
			raw, err := json.Marshal(RunState{ID: covRunID, AgentID: "a1", AgentSlug: "eva", ContainerID: "c1", Status: "running"})
			if err != nil {
				t.Fatal(err)
			}
			if err := state.Set(t.Context(), "agent_runs", covRunID, raw); err != nil {
				t.Fatal(err)
			}
			if got, err := o.StopAgentOutcome(t.Context(), "a1"); err != nil || got != want {
				t.Fatalf("answered %q, %v, want %q", got, err, want)
			}
			if run := storedRun(t, state, covRunID); run.Status != "error" {
				t.Fatalf("an end of its own is recorded as %s", run.Status)
			}
		})
	}
}

// The first read saw no stop. Only the atomic update sees who asked.
func TestDetachedStopOriginAtLastWrite(t *testing.T) {
	for _, tc := range []struct {
		name, requested, want string
	}{
		{"chat", ChatStopOrigin, ChatStopOrigin},
		{"agent", "agent_stop", "agent_stop"},
		{"unspecified", "", "agent_stop"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := &stopAtWrite{Provider: openRunState(t, t.TempDir()+"/state.db"), inWrite: true}
			o := New(covNewRunContainer(covRunOpts{}), state, covQuietLogger())
			raw, err := json.Marshal(RunState{ID: covRunID, Status: "running", StartingExecID: "pending"})
			if err != nil {
				t.Fatal(err)
			}
			if err := state.Set(t.Context(), "agent_runs", covRunID, raw); err != nil {
				t.Fatal(err)
			}
			o.unknownStarts.Store(covRunID, struct{}{})
			state.press = func() { o.recordStopRequest(covRunID, tc.requested) }
			status, changed, err := o.persistDetachedTerminal(state, covRunID, "error", DetachedConfirmedGoneOrigin)
			if err != nil || !changed || status != "cancelled" {
				t.Fatalf("status=%s changed=%v err=%v", status, changed, err)
			}
			run := storedRun(t, state.Provider, covRunID)
			if run.StopOrigin != tc.want || run.Status != status || !run.StopJournalPending || !run.CommandMayFinish {
				t.Fatalf("want cancellation from %q with an unchecked command, got %+v", tc.want, run)
			}
		})
	}
}
