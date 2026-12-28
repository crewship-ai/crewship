package orchestrator

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/provider"
)

// unreadableStore fails as a whole until it is told not to.
type unreadableStore struct {
	provider.StateProvider
	fails bool
}

func (s *unreadableStore) List(ctx context.Context, bucket string) (map[string][]byte, error) {
	if s.fails {
		return nil, errors.New("the store cannot be read")
	}
	return s.StateProvider.List(ctx, bucket)
}

func TestLostOrDamagedRecordOfAnUnansweredStart(t *testing.T) {
	const whole = `{"id":"run-old","agent_id":"a1","agent_slug":"cov-agent","container_id":"container-1","status":"running","starting_exec_id":"agent-exec"}`
	for _, tc := range []struct {
		name, record   string
		lost, gone     bool // the record after the first look; the container at the end
		held, released bool
	}{
		{name: "the record is lost, the start ruled out later", record: whole, lost: true, held: true, released: true},
		{name: "the record is lost, the container gone later", record: whole, lost: true, gone: true, held: true, released: true},
		// It does not say where such a run would be found, only the container can end it.
		{name: "a damaged field", record: `{"id":"run-old","agent_id":"a1","agent_slug":"cov-agent","container_id":"container-1","status":"running","starting_exec_id":"agent-exec","started_at":7}`, held: true},
		{name: "a damaged field, the container gone later", record: `{"id":"run-old","agent_id":"a1","agent_slug":"cov-agent","container_id":"container-1","status":"running","starting_exec_id":"agent-exec","started_at":7}`, gone: true, held: true, released: true},
		{name: "a damaged start", record: `{"id":"run-old","agent_id":"a1","agent_slug":"cov-agent","container_id":"container-1","status":"running","starting_exec_id":7}`, held: true},
		{name: "a damaged start, the container gone later", record: `{"id":"run-old","agent_id":"a1","container_id":"container-1","status":7,"starting_exec_id":7}`, gone: true, held: true, released: true},
		{name: "a damaged record of an ended run", record: `{"id":"run-old","agent_id":"a1","container_id":"container-1","status":"cancelled","starting_exec_id":"agent-exec","started_at":7}`, released: true},
		{name: "a damaged record of a confirmed start", record: `{"id":"run-old","agent_id":"a1","container_id":"container-1","status":"running","started_at":7}`, released: true},
		{name: "a record under another key", record: `{"id":"run-other","agent_id":"a1","agent_slug":"cov-agent","container_id":"container-1","status":"running","starting_exec_id":"agent-exec"}`, held: true},
		{name: "a record under another key, the container gone later", record: `{"id":"run-other","agent_id":"a1","agent_slug":"cov-agent","container_id":"container-1","status":"running","starting_exec_id":"agent-exec"}`, gone: true, held: true, released: true},
		{name: "no status", record: `{"id":"run-old","agent_id":"a1","agent_slug":"cov-agent","container_id":"container-1","starting_exec_id":"agent-exec"}`, held: true, released: true},
		{name: "an unknown status", record: `{"id":"run-old","agent_id":"a1","agent_slug":"cov-agent","container_id":"container-1","status":"paused","starting_exec_id":"agent-exec"}`, held: true, released: true},
		{name: "ended as completed", record: `{"id":"run-old","agent_id":"a1","agent_slug":"cov-agent","container_id":"container-1","status":"completed","starting_exec_id":"agent-exec"}`, released: true},
		{name: "ended as error", record: `{"id":"run-old","agent_id":"a1","agent_slug":"cov-agent","container_id":"container-1","status":"error","starting_exec_id":"agent-exec"}`, released: true},
		{name: "ended as failed", record: `{"id":"run-old","agent_id":"a1","agent_slug":"cov-agent","container_id":"container-1","status":"failed","starting_exec_id":"agent-exec"}`, released: true},
		{name: "ended as cancelled", record: `{"id":"run-old","agent_id":"a1","agent_slug":"cov-agent","container_id":"container-1","status":"cancelled","starting_exec_id":"agent-exec"}`, released: true},
		{name: "ended as stopped", record: `{"id":"run-old","agent_id":"a1","agent_slug":"cov-agent","container_id":"container-1","status":"stopped","starting_exec_id":"agent-exec"}`, released: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := openRunState(t, filepath.Join(t.TempDir(), "state.db"))
			if err := state.Set(t.Context(), "agent_runs", "run-old", []byte(tc.record)); err != nil {
				t.Fatal(err)
			}
			container := &recoveredStartContainer{settlingContainer: &settlingContainer{covContainer: covNewRunContainer(covRunOpts{tmuxStopOut: "ABSENT", tmuxAliveOut: "ABSENT"})}}
			o := New(container, state, covQuietLogger())
			admitted := func(agent string) bool {
				t.Helper()
				err := o.admitAfterRecoveredStarts(t.Context(), agent)
				if err != nil && (!errors.Is(err, ErrAgentDetachedBusy) || !NothingStarted(err)) {
					t.Fatalf("refused with %v", err)
				}
				return err == nil
			}
			if !admitted("a2") {
				t.Fatal("another agent is held")
			}
			if admitted("a1") == tc.held {
				t.Fatalf("held at first: %v, want %v", !tc.held, tc.held)
			}
			if tc.lost {
				if err := state.Delete(t.Context(), "agent_runs", "run-old"); err != nil {
					t.Fatal(err)
				}
				if admitted("a1") {
					t.Fatal("the loss of the record let the agent go")
				}
			}
			container.gone, container.rulesOut = tc.gone, !tc.gone
			if admitted("a1") != tc.released {
				t.Fatalf("released at the end: %v, want %v", !tc.released, tc.released)
			}
		})
	}
}

func TestNobodyIsAdmittedWhileTheRunsOfTheEarlierServerCannotBeRead(t *testing.T) {
	state := &unreadableStore{StateProvider: openRunState(t, filepath.Join(t.TempDir(), "state.db")), fails: true}
	o := New(covNewRunContainer(covRunOpts{}), state, covQuietLogger())
	if err := o.admitAfterRecoveredStarts(t.Context(), "a1"); !NothingStarted(err) || errors.Is(err, ErrAgentDetachedBusy) {
		t.Fatalf("admitted without the records: %v", err)
	}
	state.fails = false
	for _, bad := range []string{`{"id":`, `{"id":"run-bad","container_id":"container-1","status":"running","starting_exec_id":"agent-exec"}`} {
		if err := state.Set(t.Context(), "agent_runs", "run-bad", []byte(bad)); err != nil {
			t.Fatal(err)
		}
		for _, agent := range []string{"a1", "a2"} {
			if err := o.admitAfterRecoveredStarts(t.Context(), agent); !errors.Is(err, ErrEarlierRunsUnreadable) || !NothingStarted(err) {
				t.Fatalf("%s is admitted although %s names nobody: %v", agent, bad, err)
			}
		}
	}
	repaired := `{"id":"run-bad","agent_id":"a2","agent_slug":"cov-agent","container_id":"container-1","status":"running","starting_exec_id":"agent-exec"}`
	if err := state.Set(t.Context(), "agent_runs", "run-bad", []byte(repaired)); err != nil {
		t.Fatal(err)
	}
	if err := o.admitAfterRecoveredStarts(t.Context(), "a2"); !errors.Is(err, ErrAgentDetachedBusy) {
		t.Fatalf("the repaired record does not hold its agent: %v", err)
	}
	if err := o.admitAfterRecoveredStarts(t.Context(), "a1"); err != nil {
		t.Fatalf("still refused after the store can be read: %v", err)
	}
}

type recoveredStartContainer struct {
	*settlingContainer
	gone, rulesOut bool
}

func (c *recoveredStartContainer) ContainerStatus(_ context.Context, id string) (*provider.ContainerStatus, error) {
	if c.gone {
		return nil, provider.ErrContainerNotFound
	}
	return &provider.ContainerStatus{ID: id, State: "running"}, nil
}

func (c *recoveredStartContainer) SettleExec(context.Context, string, string) error {
	if !c.rulesOut {
		return errors.New("it may still start")
	}
	return nil
}

// Another check rules the start out while this one looks for the process. What
// this one did not see may have appeared after it looked.
func TestALookFromBeforeTheProofDoesNotCount(t *testing.T) {
	req := covRunReq()
	at := RunLocation{ContainerID: req.ContainerID, AgentSlug: req.AgentSlug, RunID: covRunID}
	for name, over := range map[string]func(*Orchestrator) (bool, error){
		"alive": func(o *Orchestrator) (bool, error) { alive, err := o.RunIsAliveAt(t.Context(), at); return !alive, err },
		"stop":  func(o *Orchestrator) (bool, error) { return o.StopRunAt(t.Context(), at) },
	} {
		t.Run(name, func(t *testing.T) {
			state := openRunState(t, filepath.Join(t.TempDir(), "state.db"))
			c := &settlingContainer{covContainer: covNewRunContainer(covRunOpts{tmuxStopOut: "ABSENT", tmuxAliveOut: "ABSENT"})}
			o := New(c, state, covQuietLogger())
			run := RunState{ID: covRunID, AgentID: req.AgentID, AgentSlug: req.AgentSlug, ContainerID: req.ContainerID, Status: "running"}
			if err := o.noteStarting(run, "agent-exec"); err != nil {
				t.Fatal(err)
			}
			route := c.route
			c.route = func(cfg provider.ExecConfig) (*provider.ExecResult, error) {
				if err := o.updateStart(covRunID, func(r *RunState) { r.StartRuledOut = true }); err != nil {
					t.Error(err)
				}
				return route(cfg)
			}
			if gone, err := over(o); err == nil {
				t.Fatalf("the look from before the proof was used: %v", gone)
			}
			if gone, err := over(o); !gone || err != nil {
				t.Fatalf("the next look does not count: %v %v", gone, err)
			}
		})
	}
}

// Two records that carry the same run must not hide each other.
func TestEveryRecordOfAnUnansweredStartHoldsItsAgent(t *testing.T) {
	state := openRunState(t, filepath.Join(t.TempDir(), "state.db"))
	for key, agent := range map[string]string{"run-old": "a1", "run-copy": "a2"} {
		record := `{"id":"run-old","agent_id":"` + agent + `","agent_slug":"cov-agent","container_id":"container-1","status":"running","starting_exec_id":"agent-exec"}`
		if err := state.Set(t.Context(), "agent_runs", key, []byte(record)); err != nil {
			t.Fatal(err)
		}
	}
	o := New(covNewRunContainer(covRunOpts{}), state, covQuietLogger())
	for _, agent := range []string{"a1", "a2"} {
		if err := o.admitAfterRecoveredStarts(t.Context(), agent); !errors.Is(err, ErrAgentDetachedBusy) {
			t.Fatalf("%s is not held: %v", agent, err)
		}
	}
}

// The stop of an earlier server is still going on when the start is released,
// and gives up only afterwards. The end of the run stays that stop's.
func TestReleaseOfAStartKeepsItsStop(t *testing.T) {
	for _, late := range []bool{false, true} {
		state := openRunState(t, filepath.Join(t.TempDir(), "state.db"))
		record := `{"id":"run-old","agent_id":"a1","agent_slug":"cov-agent","container_id":"container-1","status":"running","starting_exec_id":"agent-exec","stop_request":{"origin":"chat_stop","state":"unconfirmed"}}`
		if err := state.Set(t.Context(), "agent_runs", "run-old", []byte(record)); err != nil {
			t.Fatal(err)
		}
		c := &recoveredStartContainer{settlingContainer: &settlingContainer{covContainer: covNewRunContainer(covRunOpts{})}, gone: true}
		o := New(c, state, covQuietLogger())
		o.ReleaseRecoveredStarts(t.Context())
		if late {
			o.updateStopRequest("run-old", func(r *RunState) { r.StopRequest.State = StopStateUnconfirmed })
		}
		c.gone = false
		if err := New(c, state, covQuietLogger()).admitAfterRecoveredStarts(t.Context(), "a1"); err != nil {
			t.Fatalf("a further restart holds the agent again: %v", err)
		}
		run := storedRun(t, state, "run-old")
		run.recoveredEnd(true)
		if run.Status != "cancelled" || run.StopOrigin != "chat_stop" {
			t.Fatalf("late=%v: the stopped run ends as %s of %s", late, run.Status, run.StopOrigin)
		}
	}
}

// noStartWrites is a full disk for the records of runs.
type noStartWrites struct {
	provider.StateProvider
	fails bool
}

func (s *noStartWrites) Update(ctx context.Context, bucket, key string, fn func([]byte) ([]byte, error)) error {
	if s.fails {
		return errors.New("disk full")
	}
	return s.StateProvider.(provider.AtomicStateProvider).Update(ctx, bucket, key, fn)
}

// The administrator waits for this line before the crew is started again. It may
// come only after the release is stored and nothing else keeps the agent.
func TestReleaseOfAnAgentIsToldOnce(t *testing.T) {
	const line = "agent released: its unconfirmed start can no longer happen"
	record := func(id string) []byte {
		return []byte(`{"id":"` + id + `","agent_id":"a1","agent_slug":"cov-agent","container_id":"container-1","status":"running","starting_exec_id":"agent-exec"}`)
	}
	setup := func(t *testing.T, runs ...string) (*Orchestrator, *noStartWrites, *recoveredStartContainer, *bytes.Buffer) {
		state := &noStartWrites{StateProvider: openRunState(t, filepath.Join(t.TempDir(), "state.db"))}
		for _, id := range runs {
			if err := state.Set(t.Context(), "agent_runs", id, record(id)); err != nil {
				t.Fatal(err)
			}
		}
		logs := &bytes.Buffer{}
		c := &recoveredStartContainer{settlingContainer: &settlingContainer{covContainer: covNewRunContainer(covRunOpts{})}}
		return New(c, state, slog.New(slog.NewTextHandler(logs, nil))), state, c, logs
	}
	told := func(logs *bytes.Buffer) int { return strings.Count(logs.String(), line) }

	t.Run("stored", func(t *testing.T) {
		o, state, c, logs := setup(t, "run-old")
		o.ReleaseRecoveredStarts(t.Context())
		if told(logs) != 0 {
			t.Fatalf("told before the proof: %s", logs)
		}
		c.gone = true
		o.ReleaseRecoveredStarts(t.Context())
		o.ReleaseRecoveredStarts(t.Context())
		if told(logs) != 1 || !strings.Contains(logs.String(), line+`" agent_id=a1 run_id=run-old`) {
			t.Fatalf("told %d times: %s", told(logs), logs)
		}
		if run := storedRun(t, state, "run-old"); !run.StartReleased {
			t.Fatalf("told although nothing is stored: %+v", run)
		}
	})
	t.Run("not stored, then stored", func(t *testing.T) {
		o, state, c, logs := setup(t, "run-old")
		c.gone, state.fails = true, true
		o.ReleaseRecoveredStarts(t.Context())
		if err := o.admitAfterRecoveredStarts(t.Context(), "a1"); told(logs) != 0 || !errors.Is(err, ErrAgentDetachedBusy) {
			t.Fatalf("released without a stored proof: %v %s", err, logs)
		}
		state.fails = false
		o.ReleaseRecoveredStarts(t.Context())
		if told(logs) != 1 {
			t.Fatalf("told %d times: %s", told(logs), logs)
		}
	})
	t.Run("another hold is left", func(t *testing.T) {
		o, _, c, logs := setup(t, "run-old")
		o.detached["run-kept"] = &detachedHold{runID: "run-kept", req: AgentRunRequest{AgentID: "a1"}}
		c.gone = true
		o.ReleaseRecoveredStarts(t.Context())
		if told(logs) != 0 || !strings.Contains(logs.String(), "reserved_for=run-kept") {
			t.Fatalf("a reserved agent is told as released: %s", logs)
		}
	})
	t.Run("two starts of one agent", func(t *testing.T) {
		o, _, c, logs := setup(t, "run-1", "run-2")
		c.gone = true
		o.ReleaseRecoveredStarts(t.Context())
		if told(logs) != 1 || !strings.Contains(logs.String(), "stays reserved for another run") {
			t.Fatalf("told %d times: %s", told(logs), logs)
		}
	})
	t.Run("ended meanwhile or lost", func(t *testing.T) {
		for _, lost := range []bool{true, false} {
			o, state, c, logs := setup(t, "run-old")
			o.ReleaseRecoveredStarts(t.Context())
			if lost {
				_ = state.Delete(t.Context(), "agent_runs", "run-old")
			} else if err := state.Set(t.Context(), "agent_runs", "run-old", bytes.Replace(record("run-old"), []byte("running"), []byte("cancelled"), 1)); err != nil {
				t.Fatal(err)
			}
			c.gone = true
			o.ReleaseRecoveredStarts(t.Context())
			if told(logs) != 0 {
				t.Fatalf("lost=%v: told although nothing was stored: %s", lost, logs)
			}
			if err := o.admitAfterRecoveredStarts(t.Context(), "a1"); err != nil {
				t.Fatalf("lost=%v: still held: %v", lost, err)
			}
		}
	})
}
