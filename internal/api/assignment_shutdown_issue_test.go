package api

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/work"
)

// A shutdown that could end the agent in time closes its work at once, with the
// error of the cancelled run. The issue still goes to a person and nobody, the
// lead included, has the work done once more. The comment warns of a command that
// outlived the agent, and only then.
func TestInterruptedIssueWork_EndedByTheShutdown(t *testing.T) {
	for name, left := range map[string]error{"nothing left": nil, "a command goes on": orchestrator.ErrStoppedCommandMayFinish} {
		t.Run(name, func(t *testing.T) { interruptedByShutdown(t, left) })
	}
}

func interruptedByShutdown(t *testing.T, left error) {
	f := newInterruptedWork(t)
	message, code := fmt.Sprintf("execution error: run cancelled: %v", errors.Join(context.Canceled, left)), 137
	it := f.text(t, `SELECT id FROM work_items WHERE domain_id='a-cut'`)
	execOrFatal(t, f.h.db, `UPDATE work_attempts SET ended_at=NULL WHERE run_id=?`, f.run) // the fixture parks it
	execOrFatal(t, f.h.db, `UPDATE work_items SET state='running' WHERE id=?`, it)
	if err := f.store.StageRunResult(t.Context(), it, f.run, 1, work.RunResult{ExitCode: &code, ErrorMessage: &message}); err != nil {
		t.Fatal(err)
	}
	if err := f.store.Transition(t.Context(), work.TransitionRequest{WorkID: it, RunID: f.run, Generation: 1, To: work.StateFailed, Reason: work.ReasonAssignmentInterrupted}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := f.rt.Flush(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	f.expect(t, map[string]string{"assignment": "FAILED", "projected": "1", "work": "failed", "issue": "FAILED", "round": "failed",
		"step": "FAILED", "comments": "1", "works": "1", "steps": "1"})
	if got := f.text(t, `SELECT error_message FROM assignments WHERE id='a-cut'`); got != work.ReasonAssignmentInterrupted {
		t.Errorf("error = %q", got)
	}
	body := f.text(t, `SELECT body FROM mission_comments`)
	if !strings.Contains(body, work.ReasonAssignmentInterrupted) || strings.Contains(body, "may still be running") != (left != nil) {
		t.Errorf("comment = %q", body)
	}
}
