package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/provider/bbolt"
	"github.com/crewship-ai/crewship/internal/work"
)

// stoppableContainer runs an agent that works until a stop signal reaches it.
// With childStays its session outlives the stop. With commandLeft the agent is
// gone, but a command it had started could not be ended. With exit it fails.
type stoppableContainer struct {
	assignmentWorkContainer
	childStays  bool
	commandLeft bool
	exit        int

	cliMu   sync.Mutex
	working *io.PipeWriter
	started chan struct{}
	signals int
}

func (p *stoppableContainer) Exec(ctx context.Context, cfg provider.ExecConfig) (*provider.ExecResult, error) {
	script := strings.Join(cfg.Cmd, " ")
	p.cliMu.Lock()
	defer p.cliMu.Unlock()
	switch {
	case strings.Contains(script, "crewship_left="): // the look for what a stop left behind
		out := "NOTHING"
		if p.childStays || p.commandLeft || p.working != nil {
			out = "LEFT"
		}
		return &provider.ExecResult{ExecID: "look", Reader: io.NopCloser(strings.NewReader(out))}, nil
	case strings.Contains(script, "tmux new-session"):
		r, w := io.Pipe()
		p.working = w
		close(p.started)
		go func() {
			_, _ = io.WriteString(w, `{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"working"}}}`+"\n")
		}()
		return &provider.ExecResult{ExecID: "stoppable-cli", Reader: r}, nil
	case slices.Equal(cfg.Cmd, []string{"/bin/sh", "-s"}): // writes the run's files
		return &provider.ExecResult{ExecID: "setup", Reader: io.NopCloser(strings.NewReader(""))}, nil
	case strings.Contains(script, "tmux kill-session"):
		p.signals++
		if p.working != nil {
			_ = p.working.Close()
			p.working = nil
		}
		return p.answer(), nil
	case strings.Contains(script, "tmux has-session"):
		return p.answer(), nil
	}
	return p.assignmentWorkContainer.Exec(ctx, cfg)
}

func (p *stoppableContainer) answer() *provider.ExecResult {
	out := "ABSENT\n"
	if p.childStays || p.working != nil {
		out = "PRESENT\n"
	}
	return &provider.ExecResult{ExecID: "probe", Reader: io.NopCloser(strings.NewReader(out))}
}

func (p *stoppableContainer) ExecInspect(ctx context.Context, id string) (bool, int, error) {
	if id != "stoppable-cli" {
		return p.assignmentWorkContainer.ExecInspect(ctx, id)
	}
	p.cliMu.Lock()
	defer p.cliMu.Unlock()
	if p.exit != 0 {
		return p.working != nil, p.exit, nil
	}
	return p.working != nil, 143, nil
}

func (p *stoppableContainer) fail() {
	p.cliMu.Lock()
	defer p.cliMu.Unlock()
	p.exit = 1
	_ = p.working.Close()
	p.working = nil
}

// A person stops the agent, not its work. The work of a proven stop used to be
// left as an unknown outcome, which blocked the agent for everybody.
func TestAgentStopSettlesTheWorkItInterrupted(t *testing.T) {
	for _, source := range []string{"schedule", "webhook", "assignment"} {
		for _, end := range []struct {
			name        string
			childStays  bool
			commandLeft bool
			want        work.State
		}{{"proven", false, false, work.StateCancelled}, {"not proven", true, false, work.StateNeedsReconciliation},
			{"a command may finish", false, true, work.StateNeedsReconciliation}} {
			t.Run(source+"/"+end.name, func(t *testing.T) {
				rig := newParallelVerticalRig(t)
				p := &stoppableContainer{childStays: end.childStays, commandLeft: end.commandLeft, started: make(chan struct{})}
				p.db, p.ws, p.agent = rig.db, rig.wsID, rig.agentID
				store, err := bbolt.New(filepath.Join(t.TempDir(), "state.db"))
				if err != nil {
					t.Fatal(err)
				}
				defer store.Close()
				o := orchestrator.New(p, store, quietLogger())
				o.SetIPCConfig(rig.baseURL, "vertical-internal-token")
				rig.router.webhookHandler.orch = o
				rig.router.assignmentHandler.orch, rig.router.assignmentHandler.provisioner = o, nil

				workID := ""
				if source == "schedule" {
					workID = acceptScheduledInRig(t, rig).WorkID
				}
				stop, hint, err := rig.router.StartAgentWorkDispatcher(context.Background(), quietLogger(), nil, 4096, 2)
				if err != nil {
					t.Fatal(err)
				}
				rig.stopDispatcher = stop
				switch source {
				case "webhook":
					workID = rig.deliver(`{"event":"stop"}`).WorkID
				case "assignment":
					workID = assignInRig(t, rig)
				}
				hint(workID)
				select {
				case <-p.started:
				case <-time.After(20 * time.Second):
					t.Fatal("the agent did not start")
				}
				rig.waitForState(workID, work.StateRunning)

				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				outcome, err := o.StopAgentOutcome(ctx, rig.agentID)
				if end.commandLeft {
					if err != nil || outcome != orchestrator.AgentStopCommandMayFinish {
						t.Fatalf("agent stop: %q %v", outcome, err)
					}
				} else if proven := err == nil && outcome == orchestrator.AgentStopStopped; proven == end.childStays {
					t.Fatalf("agent stop: %q %v", outcome, err)
				}
				runID := rig.attemptRunID(workID)
				item := rig.waitForState(workID, work.StateCancelled, work.StateNeedsReconciliation, work.StateFailed, work.StateRetryWait)
				if item.State != end.want {
					t.Fatalf("the work is %s (%s), want %s", item.State, item.StateReason, end.want)
				}
				if asked, err := rig.store.CancelRequested(t.Context(), runID); err != nil || !asked {
					t.Fatalf("the ledger does not know of the stop: %v %v", asked, err)
				}
				if n := rig.count(`SELECT COUNT(*) FROM work_attempts WHERE work_id=?`, workID); n != 1 {
					t.Fatalf("%d attempts; a stopped run must not be repeated", n)
				}
				// What the next message to the agent asks before it is accepted.
				blocked := rig.count(`SELECT COUNT(*) FROM work_items WHERE agent_id=? AND state IN ('starting','running','needs_reconciliation')`, rig.agentID)
				if (blocked == 1) != (end.childStays || end.commandLeft) {
					t.Fatalf("%d pieces of work hold the agent", blocked)
				}
				if end.childStays {
					// Its process is still there: the run has not ended.
					if n := rig.count(`SELECT COUNT(*) FROM work_attempts WHERE run_id=? AND run_status=''`, runID); n != 1 {
						t.Fatal("a run whose process is still there has an end")
					}
					return
				}
				// The journal, the agent and the task follow the ledger in later
				// steps. Each marks its last write; what is read after the marks
				// is final, so a status overwritten on the way still fails here.
				deadline := time.Now().Add(10 * time.Second)
				for rig.count(`SELECT COUNT(*) FROM work_attempts WHERE run_id=? AND run_projected_at IS NOT NULL`, runID) != 1 ||
					(source == "assignment" && !end.commandLeft && rig.count(`SELECT COUNT(*) FROM assignments WHERE work_projected_at IS NOT NULL`) != 1) {
					if time.Now().After(deadline) {
						t.Fatal("the stopped run was not carried over")
					}
					time.Sleep(20 * time.Millisecond)
				}
				if n := rig.count(`SELECT COUNT(*) FROM journal_entries WHERE trace_id=? AND entry_type='run.cancelled'`, runID); n != 1 {
					t.Fatalf("the run is recorded as cancelled %d times", n)
				}
				if n := rig.count(`SELECT COUNT(*) FROM journal_entries WHERE trace_id=? AND entry_type IN ('run.failed','run.completed')`, runID); n != 0 {
					t.Fatalf("%d other ends of the same run", n)
				}
				warned := rig.count(`SELECT COUNT(*) FROM journal_entries WHERE trace_id=? AND entry_type='run.cancelled' AND json_extract(payload,'$.metadata.command_may_finish')=1`, runID)
				if (warned == 1) != end.commandLeft {
					t.Fatalf("the end of the run says %d times that a command may finish", warned)
				}
				if end.commandLeft {
					if n := rig.count(`SELECT COUNT(*) FROM work_attempts WHERE run_id=? AND run_status='CANCELLED' AND runtime_end_confirmed_at IS NULL`, runID); n != 1 {
						t.Fatal("the attempt claims an end that nobody proved")
					}
					if item.StateReason != work.ReasonStoppedUnclear {
						t.Fatalf("the work says %q", item.StateReason)
					}
					// A person settles the work later. The run keeps its one end.
					if err := rig.store.Resolve(t.Context(), workID, item.Generation, work.StateFailed, "u", "checked"); err != nil {
						t.Fatal(err)
					}
					if n := rig.count(`SELECT COUNT(*) FROM work_attempts WHERE run_id=? AND run_status='CANCELLED'`, runID); n != 1 {
						t.Fatal("settling the work changed how the run ended")
					}
					if n := rig.count(`SELECT COUNT(*) FROM agents WHERE id=? AND status='STOPPED'`, rig.agentID); n != 1 {
						t.Fatal("the agent does not read as stopped")
					}
					return
				}
				if n := rig.count(`SELECT COUNT(*) FROM work_attempts WHERE run_id=? AND run_status='CANCELLED' AND exit_evidence<>'' AND runtime_end_confirmed_at IS NOT NULL`, runID); n != 1 {
					t.Fatal("the attempt does not say that its end is confirmed")
				}
				if n := rig.count(`SELECT COUNT(*) FROM agents WHERE id=? AND status='STOPPED'`, rig.agentID); n != 1 {
					t.Fatal("the agent does not read as stopped")
				}
				if source == "assignment" && rig.count(`SELECT COUNT(*) FROM assignments WHERE status='CANCELLED'`) != 1 {
					t.Fatal("the assigned task is not cancelled")
				}
			})
		}
	}
}

// Without a stop a failed run stays a failure.
func TestAgentFailureIsNotAStop(t *testing.T) {
	for _, source := range []string{"schedule", "webhook", "assignment"} {
		t.Run(source, func(t *testing.T) {
			rig := newParallelVerticalRig(t)
			p := &stoppableContainer{commandLeft: true, started: make(chan struct{})}
			p.db, p.ws, p.agent = rig.db, rig.wsID, rig.agentID
			store, err := bbolt.New(filepath.Join(t.TempDir(), "state.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			o := orchestrator.New(p, store, quietLogger())
			o.SetIPCConfig(rig.baseURL, "vertical-internal-token")
			rig.router.webhookHandler.orch = o
			rig.router.assignmentHandler.orch, rig.router.assignmentHandler.provisioner = o, nil
			workID := ""
			if source == "schedule" {
				workID = acceptScheduledInRig(t, rig).WorkID
			}
			stop, hint, err := rig.router.StartAgentWorkDispatcher(context.Background(), quietLogger(), nil, 4096, 2)
			if err != nil {
				t.Fatal(err)
			}
			rig.stopDispatcher = stop
			switch source {
			case "webhook":
				workID = rig.deliver(`{"event":"fail"}`).WorkID
			case "assignment":
				workID = assignInRig(t, rig)
			}
			hint(workID)
			select {
			case <-p.started:
			case <-time.After(20 * time.Second):
				t.Fatal("the agent did not start")
			}
			rig.waitForState(workID, work.StateRunning)
			p.fail()
			rig.waitForState(workID, work.StateNeedsReconciliation, work.StateFailed)
			runID := rig.attemptRunID(workID)
			deadline := time.Now().Add(10 * time.Second)
			for rig.count(`SELECT COUNT(*) FROM work_attempts WHERE run_id=? AND run_projected_at IS NOT NULL`, runID) != 1 {
				if time.Now().After(deadline) {
					t.Fatal("the failed run was not carried over")
				}
				time.Sleep(20 * time.Millisecond)
			}
			if n := rig.count(`SELECT COUNT(*) FROM journal_entries WHERE trace_id=? AND entry_type='run.failed' AND json_extract(payload,'$.metadata.stop_origin') IS NULL AND json_extract(payload,'$.metadata.command_may_finish') IS NULL`, runID); n != 1 {
				t.Fatalf("the run is recorded as failed %d times", n)
			}
			if n := rig.count(`SELECT COUNT(*) FROM journal_entries WHERE trace_id=? AND entry_type IN ('run.cancelled','run.completed')`, runID); n != 0 {
				t.Fatalf("%d other ends of the same run", n)
			}
		})
	}
}

func assignInRig(t *testing.T, rig *verticalRig) string {
	t.Helper()
	actor := seedAgentRow(t, rig.db, "stop-actor", rig.wsID, rig.crewID, "Lead", "stop-lead", "LEAD")
	execOrFatal(t, rig.db, `INSERT INTO chats (id,agent_id,workspace_id,title,mode,status,started_at,created_at,updated_at) VALUES ('stop-chat',?,?,'work','MISSION','ACTIVE',datetime('now'),datetime('now'),datetime('now'))`, actor, rig.wsID)
	body, _ := json.Marshal(map[string]string{"target_slug": "s-" + rig.agentID, "task": "stop me", "crew_id": rig.crewID, "workspace_id": rig.wsID, "chat_id": "stop-chat"})
	if rr := covAsgPost(t, rig.router.assignmentHandler, string(body)); rr.Code != http.StatusCreated {
		t.Fatalf("assign: %d %s", rr.Code, rr.Body)
	}
	var id string
	if err := rig.db.QueryRow(`SELECT w.id FROM work_items w WHERE w.source='assignment'`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}
