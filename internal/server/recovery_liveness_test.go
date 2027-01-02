package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/provider"
)

type recoveredProbeContainer struct {
	*mockContainer
	answer          string
	err             error
	state, identity string
	lives           bool   // until a stop signal reaches it
	left            string // what the look for leftovers finds; NOTHING unless set
}

func (c *recoveredProbeContainer) ContainerStatus(_ context.Context, id string) (*provider.ContainerStatus, error) {
	state := c.state
	if state == "" {
		state = "running"
	}
	if c.identity != "" {
		id = c.identity
	}
	return &provider.ContainerStatus{ID: id, State: state}, nil
}

func (c *recoveredProbeContainer) Exec(_ context.Context, cfg provider.ExecConfig) (*provider.ExecResult, error) {
	if c.err != nil {
		return nil, c.err
	}
	if strings.Contains(strings.Join(cfg.Cmd, " "), "crewship_left=") {
		left := c.left
		if left == "" {
			left = "NOTHING"
		}
		return &provider.ExecResult{ExecID: "look", Reader: io.NopCloser(strings.NewReader(left + "\n"))}, nil
	}
	if c.lives {
		c.lives = !strings.Contains(strings.Join(cfg.Cmd, " "), "kill -TERM \"${crewship_p")
		answer := "DIRECT\nROOT\nPRESENT"
		if !c.lives {
			answer = "DIRECT\nSENT\nROOT\nPRESENT"
		}
		return &provider.ExecResult{ExecID: "probe", Reader: io.NopCloser(strings.NewReader(answer))}, nil
	}
	return &provider.ExecResult{ExecID: "probe", Reader: io.NopCloser(strings.NewReader(c.answer))}, nil
}

func TestRecoveryChecksPersistedRuntimeLiveness(t *testing.T) {
	for _, tc := range []struct {
		name, answer    string
		err             error
		terminal        bool
		state, identity string
		output          bool
	}{
		{name: "gone", answer: "ABSENT", terminal: true},
		{name: "alive", answer: "PRESENT"},
		{name: "unreadable", err: errors.New("runtime unavailable")},
		{name: "stopped-container", state: "stopped", err: errors.New("must not exec a stopped container"), terminal: true},
		{name: "unknown-container-state", state: "creating", answer: "ABSENT"},
		{name: "stopping-container", state: "stopping", answer: "ABSENT"},
		{name: "different-container", identity: "replacement-runtime", answer: "ABSENT"},
		{name: "retained-output-running-container", answer: "ABSENT", output: true},
		{name: "retained-output-stopped-container", state: "stopped", output: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestServerWithDeps(t)
			c := &recoveredProbeContainer{mockContainer: &mockContainer{}, answer: tc.answer, err: tc.err, state: tc.state, identity: tc.identity}
			s.container = c
			s.orchestrator = orchestrator.New(c, s.state, s.logger)
			mustExec(t, s.db, `INSERT INTO workspaces(id,name,slug) VALUES('rw','Recovery','rw')`)
			mustExec(t, s.db, `INSERT INTO agents(id,workspace_id,name,slug,status) VALUES('a','rw','Agent','a','RUNNING')`)
			seedRecoveryTrace(t, s, "recovered-run", "a")
			persisted := orchestrator.RunState{ID: "recovered-run", AgentID: "a", AgentSlug: "a", ContainerID: "runtime", Status: "running"}
			if tc.output {
				persisted.Output = &orchestrator.RunOutputState{Version: 1, Directory: "/persistent/recovered-run/output"}
			}
			raw, err := json.Marshal(persisted)
			if err != nil {
				t.Fatal(err)
			}
			if err := s.state.Set(t.Context(), "agent_runs", "recovered-run", raw); err != nil {
				t.Fatal(err)
			}
			s.recoverOrphanedRuns(t.Context())
			n := recoveryTerminalCount(t, s, "recovered-run")
			if (n == 1) != tc.terminal {
				t.Fatalf("terminal records=%d want confirmed absence=%v", n, tc.terminal)
			}
			raw, err = s.state.Get(t.Context(), "agent_runs", "recovered-run")
			if err != nil {
				t.Fatal(err)
			}
			var run orchestrator.RunState
			if err := json.Unmarshal(raw, &run); err != nil {
				t.Fatal(err)
			}
			if (run.Status != "running") != tc.terminal {
				t.Fatalf("durable runtime status=%q", run.Status)
			}
		})
	}
}

// The CLI of an agent may end with the server while a command it had started
// works on in a session of its own. The run is over when that has ended too.
func TestRecoveryWaitsForTheCommandOfAnEndedAgent(t *testing.T) {
	for _, settled := range []string{"", "a person had stopped it", "a person had closed its work"} {
		t.Run("restart "+settled, func(t *testing.T) {
			s := newTestServerWithDeps(t)
			c := &recoveredProbeContainer{mockContainer: &mockContainer{}, answer: "ABSENT", left: "LEFT"}
			s.container = c
			s.orchestrator = orchestrator.New(c, s.state, s.logger)
			mustExec(t, s.db, `INSERT INTO workspaces(id,name,slug) VALUES('rw','Recovery','rw')`)
			mustExec(t, s.db, `INSERT INTO agents(id,workspace_id,name,slug,status) VALUES('a','rw','Agent','a','RUNNING')`)
			seedRecoveryTrace(t, s, "recovered-run", "a")
			run := orchestrator.RunState{ID: "recovered-run", AgentID: "a", AgentSlug: "a", ContainerID: "runtime", Status: "running"}
			switch settled {
			case "a person had stopped it":
				run.StopRequest = &orchestrator.RunStopRequest{Origin: "user"}
			case "a person had closed its work":
				mustExec(t, s.db, `INSERT INTO work_items(id,workspace_id,source,state,eligible_at,created_at,updated_at) VALUES('w','rw','manual','failed','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z')`)
				mustExec(t, s.db, `INSERT INTO work_attempts(run_id,work_id,attempt,generation,lease_owner,lease_expires_at,heartbeat_at,started_at,run_status) VALUES('recovered-run','w',1,1,'x','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z','FAILED')`)
			}
			raw, err := json.Marshal(run)
			if err != nil {
				t.Fatal(err)
			}
			if err := s.state.Set(t.Context(), "agent_runs", run.ID, raw); err != nil {
				t.Fatal(err)
			}
			if settled != "" { // it needs only the end of the agent
				if !s.recoveredRuntimeAbsent(t.Context(), run) {
					t.Fatal("it waits for the command")
				}
				return
			}
			s.recoverOrphanedRuns(t.Context())
			for _, left := range []string{"LEFT", "UNKNOWN", "NOTHING"} {
				c.left = left
				s.reconcileRecoveredRuntimes(t.Context())
				if err := s.flushRecoveredStops(t.Context()); err != nil {
					t.Fatal(err)
				}
				if n := recoveryTerminalCount(t, s, run.ID); (n == 1) != (left == "NOTHING") {
					t.Fatalf("%s: %d ends", left, n)
				}
			}
		})
	}
}

func TestRecoveryRetainsCompletedResultBeforeOutputReplay(t *testing.T) {
	s := newTestServerWithDeps(t)
	c := &recoveredProbeContainer{mockContainer: &mockContainer{}, answer: `{"version":1,"sequence":3,"complete":true,"result":{"exit_code":7,"reason":"exited"}}`}
	s.container = c
	s.orchestrator = orchestrator.New(c, s.state, s.logger)
	mustExec(t, s.db, `INSERT INTO workspaces(id,name,slug) VALUES('rw','Recovery','rw')`)
	mustExec(t, s.db, `INSERT INTO agents(id,workspace_id,name,slug,status) VALUES('a','rw','Agent','a','RUNNING')`)
	seedRecoveryTrace(t, s, "retained-run", "a")
	run := orchestrator.RunState{ID: "retained-run", AgentID: "a", AgentSlug: "a", ContainerID: "runtime", Status: "running", Output: &orchestrator.RunOutputState{Version: 1, Directory: "/runs/retained-run/output"}}
	raw, err := json.Marshal(run)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.state.Set(t.Context(), "agent_runs", run.ID, raw); err != nil {
		t.Fatal(err)
	}
	s.recoverOrphanedRuns(t.Context())
	raw, err = s.state.Get(t.Context(), "agent_runs", run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(raw, &run); err != nil {
		t.Fatal(err)
	}
	if run.Status != "running" || run.Output.RetainedResult == nil || run.Output.RetainedResult.Result.ExitCode != 7 {
		t.Fatalf("recovered state=%s", raw)
	}
	if count := recoveryTerminalCount(t, s, run.ID); count != 0 {
		t.Fatalf("published completion before replay: %d", count)
	}
}

func TestRecoveryFollowsSurvivorWithoutTouchingNewRuns(t *testing.T) {
	s := newTestServerWithDeps(t)
	c := &recoveredProbeContainer{mockContainer: &mockContainer{}, answer: "PRESENT"}
	s.container = c
	s.orchestrator = orchestrator.New(c, s.state, s.logger)
	mustExec(t, s.db, `INSERT INTO workspaces(id,name,slug) VALUES('rw','Recovery','rw')`)
	mustExec(t, s.db, `INSERT INTO agents(id,workspace_id,name,slug,status) VALUES('a','rw','Agent','a','RUNNING')`)
	put := func(id string) {
		t.Helper()
		seedRecoveryTrace(t, s, id, "a")
		raw, err := json.Marshal(orchestrator.RunState{ID: id, AgentID: "a", AgentSlug: "a", ContainerID: "runtime", Status: "running"})
		if err != nil {
			t.Fatal(err)
		}
		if err = s.state.Set(t.Context(), "agent_runs", id, raw); err != nil {
			t.Fatal(err)
		}
	}
	put("survivor")
	s.recoverOrphanedRuns(t.Context())
	put("new-admission")
	c.err = errors.New("temporarily unavailable")
	s.reconcileRecoveredRuntimes(t.Context())
	if got := recoveryTerminalCount(t, s, "survivor"); got != 0 {
		t.Fatalf("unknown runtime cancelled: %d", got)
	}
	c.err = nil
	c.answer = "ABSENT"
	s.reconcileRecoveredRuntimes(t.Context())
	if err := s.flushRecoveredStops(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := recoveryTerminalCount(t, s, "survivor"); got != 1 {
		t.Fatalf("survivor terminal count=%d, want 1", got)
	}
	if got := recoveryTerminalCount(t, s, "new-admission"); got != 0 {
		t.Fatalf("new admission was cancelled: %d", got)
	}
	var status string
	if err := s.db.QueryRow(`SELECT status FROM agents WHERE id='a'`).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "RUNNING" {
		t.Fatalf("new admission agent status=%s", status)
	}
	if pendingStop(t, s, "survivor") {
		t.Fatal("terminal publication left its outbox pending")
	}
	var reason string
	if err := s.db.QueryRow(`SELECT json_extract(payload,'$.reason') FROM journal_entries WHERE id='recovered-stop:survivor'`).Scan(&reason); err != nil {
		t.Fatal(err)
	}
	if reason != "recovered_runtime_absent" {
		t.Fatalf("wrong recovery reason %q", reason)
	}
	// A repeated probe must not duplicate the terminal event.
	s.reconcileRecoveredRuntimes(t.Context())
	if err := s.flushRecoveredStops(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := recoveryTerminalCount(t, s, "survivor"); got != 1 {
		t.Fatalf("duplicate terminal: %d", got)
	}
}
