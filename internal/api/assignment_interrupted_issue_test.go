package api

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/work"
)

// interruptedWork is an issue in progress whose agent a restart cut off: its
// work is parked and its step may be repeated twice more.
type interruptedWork struct {
	issueAtWork
	rt    *AssignmentRuntime
	store *work.Store
	run   string
}

func newInterruptedWork(t *testing.T) interruptedWork {
	t.Helper()
	h, user, ws, crew, lead, worker := newTestIssueHandler(t)
	f := interruptedWork{issueAtWork: issueAtWork{h: h, user: user, ws: ws, crew: crew, agent: worker, lead: lead}, store: work.NewStore(h.db)}
	f.id = seedIssue(t, h.db, ws, crew, lead, "ENG-1", "IN_PROGRESS")
	now := time.Now().UTC().Format(time.RFC3339)
	execOrFatal(t, h.db, `INSERT INTO chats (id,agent_id,workspace_id,title,mode,status,started_at,created_at,updated_at) VALUES (?,?,?,'Mission','MISSION','ACTIVE',?,?,?)`, f.id, lead, ws, now, now, now)
	f.round(t, "round")
	f.assign(t, "a-cut", worker)
	execOrFatal(t, h.db, `INSERT INTO mission_tasks (id,mission_id,assigned_agent_id,title,status,task_order,iteration,max_iterations,assignment_id,issue_execution_id,created_at,updated_at)
		VALUES ('t-cut',?,?,'work','IN_PROGRESS',1,1,3,'a-cut','round',?,?)`, f.id, worker, now, now)
	f.run = ownAssignment(t, h.db, "a-cut", true)
	execOrFatal(t, h.db, `UPDATE assignments SET status='RUNNING' WHERE id='a-cut'`)
	it := f.text(t, `SELECT work_id FROM work_attempts WHERE run_id=?`, f.run)
	if err := f.store.MarkStarting(t.Context(), it, f.run, 1, "agent-run:"+f.run); err != nil {
		t.Fatal(err)
	}
	if err := f.store.Transition(t.Context(), work.TransitionRequest{WorkID: it, RunID: f.run, Generation: 1, To: work.StateNeedsReconciliation,
		Reason: "server shutdown: runtime stopped but its outcome was not returned"}); err != nil {
		t.Fatal(err)
	}
	ah := NewAssignmentHandler(h.db, nil, nil, "host", h.logger)
	ah.missionCallback = orchestrator.NewMissionEngine(h.db, nil, nil, h.logger)
	writer := journal.NewWriter(h.db, quietLogger(), journal.WriterOptions{FlushSize: 1})
	t.Cleanup(func() { _ = writer.Close() })
	ah.SetJournal(writer)
	f.rt = &AssignmentRuntime{h: ah, base: &WebhookRuntime{}}
	return f
}

func (f interruptedWork) round(t *testing.T, id string) {
	t.Helper()
	execOrFatal(t, f.h.db, `INSERT INTO issue_executions (id,mission_id,work_revision,brief_revision,stage,reviewer_agent_id,created_at,updated_at)
		VALUES (?,?,1,1,'working',?,datetime('now'),datetime('now'))`, id, f.id, f.lead)
}

func (f interruptedWork) assign(t *testing.T, id, agent string) {
	t.Helper()
	execOrFatal(t, f.h.db, `INSERT INTO assignments (id,workspace_id,chat_id,mission_id,assigned_by_id,assigned_to_id,task,status,group_id,created_at)
		VALUES (?,?,?,?,?,?,'do work','PENDING',?,datetime('now'))`, id, f.ws, f.id, f.id, f.lead, agent, f.id)
}

// passes closes the work as the recovery loop does, and lets the ledger tell it.
func (f interruptedWork) passes(t *testing.T) {
	t.Helper()
	for range 2 {
		var wg sync.WaitGroup
		for range 2 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if _, err := f.store.SettleInterruptedAssignment(context.Background(), f.run, true); err != nil && !strings.Contains(err.Error(), "locked") {
					t.Errorf("settle: %v", err)
				}
				if err := f.rt.Flush(context.Background()); err != nil && !strings.Contains(err.Error(), "locked") {
					t.Errorf("flush: %v", err)
				}
			}()
		}
		wg.Wait()
	}
	// Once more without a rival: what a locked database refused is done now.
	if _, err := f.store.SettleInterruptedAssignment(t.Context(), f.run, true); err != nil {
		t.Fatal(err)
	}
	if err := f.rt.Flush(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func (f interruptedWork) expect(t *testing.T, want map[string]string) {
	t.Helper()
	for what, query := range map[string]string{
		"assignment": `SELECT status FROM assignments WHERE id='a-cut'`,
		"projected":  `SELECT work_projected_at IS NOT NULL FROM assignments WHERE id='a-cut'`,
		"work":       `SELECT state FROM work_items WHERE domain_id='a-cut'`,
		"issue":      `SELECT status FROM missions`,
		"round":      `SELECT stage FROM issue_executions WHERE id='round'`,
		"step":       `SELECT status FROM mission_tasks WHERE id='t-cut'`,
		"comments":   `SELECT count(*) FROM mission_comments`,
		"inbox":      `SELECT count(*) FROM inbox_items`,
		"works":      `SELECT count(*) FROM work_items`,
		"steps":      `SELECT count(*) FROM mission_tasks`,
	} {
		w, ok := want[what]
		if !ok {
			continue
		}
		if got := f.text(t, query); got != w {
			t.Errorf("%s = %s, want %s", what, got, w)
		}
	}
}

// The issue stayed in progress for good after an upgrade: its agent was free,
// but nobody closed the work or said anything.
func TestInterruptedIssueWork_IsToldOnceAndNeverRepeated(t *testing.T) {
	for _, issue := range []string{"IN_PROGRESS", "REVIEW"} {
		t.Run(issue, func(t *testing.T) {
			f := newInterruptedWork(t)
			if issue == "REVIEW" {
				execOrFatal(t, f.h.db, `UPDATE missions SET status='REVIEW'`)
				execOrFatal(t, f.h.db, `UPDATE issue_executions SET stage='reviewing'`)
			}
			want := map[string]string{"assignment": "FAILED", "projected": "1", "work": "failed", "issue": "FAILED", "round": "failed",
				"step": "FAILED", "comments": "1", "works": "1", "steps": "1"}
			f.passes(t)
			f.expect(t, want)
			if body := f.text(t, `SELECT body FROM mission_comments`); !strings.Contains(body, work.ReasonAssignmentInterrupted) {
				t.Errorf("comment = %q", body)
			}
			if text := f.text(t, `SELECT error_message FROM assignments WHERE id='a-cut'`); text != work.ReasonAssignmentInterrupted {
				t.Errorf("error = %q", text)
			}
			// A result that is read only now changes nothing and is no error.
			code := 0
			if _, err := f.store.RecoverRetainedResult(t.Context(), f.run, work.RunResult{ExitCode: &code, Metadata: map[string]any{"assignment_result": livenessHandoff}}, true); err != nil {
				t.Errorf("late result: %v", err)
			}
			f.passes(t)
			f.expect(t, want)
		})
	}
}

// An item can have waited since an older version. What has moved on stays as it is.
func TestInterruptedIssueWork_LeavesAnIssueThatMovedOn(t *testing.T) {
	for name, move := range map[string]func(*testing.T, interruptedWork) string{
		"done":      func(*testing.T, interruptedWork) string { return "DONE" },
		"cancelled": func(*testing.T, interruptedWork) string { return "CANCELLED" },
		"taken over": func(*testing.T, interruptedWork) string {
			return "TODO"
		},
		"newer round": func(t *testing.T, f interruptedWork) string {
			execOrFatal(t, f.h.db, `UPDATE missions SET status='TODO'`)
			f.round(t, "newer")
			return "IN_PROGRESS"
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newInterruptedWork(t)
			status := move(t, f)
			execOrFatal(t, f.h.db, `UPDATE missions SET status=?`, status)
			f.passes(t)
			f.expect(t, map[string]string{"assignment": "FAILED", "projected": "1", "work": "failed", "issue": status, "round": "superseded", "comments": "0", "inbox": "0", "works": "1"})
			if name == "newer round" && f.text(t, `SELECT stage FROM issue_executions WHERE id='newer'`) != "working" {
				t.Error("the newer round was closed")
			}
		})
	}
}

func TestInterruptedIssueWork_WaitsForOtherAgents(t *testing.T) {
	f := newInterruptedWork(t)
	f.assign(t, "a-other", f.lead)
	f.passes(t)
	f.expect(t, map[string]string{"assignment": "FAILED", "issue": "IN_PROGRESS", "round": "working", "step": "FAILED", "comments": "1"})
}

func TestInterruptedIssueWork_KeepsAStopAndAnOutcome(t *testing.T) {
	t.Run("stop of the assignment", func(t *testing.T) {
		f := newInterruptedWork(t)
		execOrFatal(t, f.h.db, `UPDATE assignments SET cancel_requested_at=datetime('now') WHERE id='a-cut'`)
		execOrFatal(t, f.h.db, `UPDATE missions SET status='CANCELLED'`)
		f.passes(t)
		f.expect(t, map[string]string{"assignment": "CANCELLED", "work": "cancelled", "issue": "CANCELLED", "projected": "1"})
	})
	t.Run("stop of the run", func(t *testing.T) {
		f := newInterruptedWork(t)
		execOrFatal(t, f.h.db, `UPDATE work_attempts SET cancel_requested_at=datetime('now')`)
		f.passes(t)
		f.expect(t, map[string]string{"assignment": "CANCELLED", "work": "cancelled"})
	})
	for status, state := range map[string]string{"COMPLETED": "succeeded", "FAILED": "failed", "CANCELLED": "cancelled"} {
		t.Run("already "+status, func(t *testing.T) {
			f := newInterruptedWork(t)
			execOrFatal(t, f.h.db, `UPDATE assignments SET status=? WHERE id='a-cut'`, status)
			f.passes(t)
			f.expect(t, map[string]string{"assignment": status, "work": state, "projected": "1", "issue": "IN_PROGRESS", "comments": "0"})
		})
	}
}

// Without a proven end the work stays as it is, whatever its run is said to be.
func TestInterruptedIssueWork_IsHeldWithoutProof(t *testing.T) {
	f := newInterruptedWork(t)
	for _, status := range []string{"", "FAILED"} {
		execOrFatal(t, f.h.db, `UPDATE work_attempts SET run_status=?`, status)
		if settled, err := f.store.SettleInterruptedAssignment(t.Context(), f.run, false); settled || err != nil {
			t.Fatalf("run status %q: settled=%t err=%v", status, settled, err)
		}
		if err := f.rt.Flush(t.Context()); err != nil {
			t.Fatal(err)
		}
		f.expect(t, map[string]string{"assignment": "RUNNING", "work": "needs_reconciliation", "issue": "IN_PROGRESS", "round": "working", "step": "IN_PROGRESS", "comments": "0"})
	}
}
