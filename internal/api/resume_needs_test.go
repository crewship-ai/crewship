package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/pipeline"
)

// gatedRig runs a routine whose steps use needs up to its approval. What comes
// after the approval goes through the real routes of the server.
type gatedRig struct {
	routineStepFixture
	*testing.T
	h  *PipelineHandler
	wp *pipeline.SQLWaitpointStore
}

func newGatedRig(t *testing.T) *gatedRig {
	r := &gatedRig{routineStepFixture: newRoutineStepFixture(t, "full"), T: t}
	r.do(`CREATE TABLE went_on(id TEXT)`)
	r.do(`CREATE TRIGGER went_on AFTER UPDATE OF status ON pipeline_runs WHEN OLD.status<>'running' AND NEW.status='running' BEGIN INSERT INTO went_on VALUES(NEW.id); END`)
	r.start()
	return r
}

// start is what a start of the server does: nothing in memory is left.
func (r *gatedRig) start() {
	db := r.routineStepFixture.h.db
	r.wp = pipeline.NewSQLWaitpointStore(db)
	r.Cleanup(r.wp.Close)
	r.h = NewPipelineHandler(db, newTestLogger(), &stubRunner{output: "ok"}, nil)
	r.h.SetRunStore(pipeline.NewRunStore(db))
	r.h.SetRunRegistry(pipeline.NewRunRegistry())
	r.h.SetWaitpointStore(r.wp)
	r.h.SetCrewshipActions(r.actions)
	r.h.SetLifecycleContext(r.Context())
}

func (r *gatedRig) do(query string, args ...any) {
	r.Helper()
	execOrFatal(r.T, r.routineStepFixture.h.db, query, args...)
}

func (r *gatedRig) waiting(action string, args map[string]any) (run, token string) {
	r.Helper()
	recipe := r.saveRoutine(r.T, "gated", []any{
		map[string]any{"id": "ok", "type": "wait", "wait": map[string]any{"kind": "approval", "approval_prompt": "Go on?"}},
		map[string]any{"id": "act", "type": "crewship", "needs": []string{"ok"}, "action": action, "args": args},
	})
	res, err := r.h.newExecutor().Run(r.Context(), pipeline.RunInput{PipelineID: recipe.ID, WorkspaceID: r.workspace, Mode: pipeline.ModeRun, TriggeredVia: pipeline.TriggeredViaManual, InvokingUserID: r.user})
	if err != nil || res.Status != "WAITING" {
		r.Fatalf("%+v %v", res, err)
	}
	r.do(`DELETE FROM went_on`)
	return res.RunID, res.WaitpointToken
}

func (r *gatedRig) decide(token, role string) int {
	req := withWorkspaceUser(httptest.NewRequest(http.MethodPost, "/x", strings.NewReader(`{"approved":true}`)), r.user, r.workspace, role)
	req.SetPathValue("token", token)
	rr := httptest.NewRecorder()
	r.h.ApproveWaitpoint(rr, req)
	return rr.Code
}

func (r *gatedRig) status(run string) (status string) {
	r.Helper()
	if err := r.routineStepFixture.h.db.QueryRow(`SELECT status||' '||COALESCE(error_message,'') FROM pipeline_runs WHERE id=?`, run).Scan(&status); err != nil {
		r.Fatal(err)
	}
	return strings.TrimSpace(status)
}

func (r *gatedRig) ended(run string) (status string) {
	r.Helper()
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if status = r.status(run); !strings.HasPrefix(status, "waiting") && !strings.HasPrefix(status, "running") {
			return status
		}
	}
	r.Fatalf("the run did not end: %s", status)
	return
}

func (r *gatedRig) wentOn() int { return r.count(r.T, `SELECT COUNT(*) FROM went_on`) }

const filed = `SELECT COUNT(*) FROM missions WHERE title='Filed after approval'`

var fileIssue = map[string]any{"title": "Filed after approval"}

// Every action on an issue is carried out after the approval, and once: also when
// two people approve, and when the server stops between the approval and the rest.
func TestApprovedActionOfARoutineWithNeedsIsCarriedOut(t *testing.T) {
	for action, c := range map[string]struct {
		args map[string]any
		done string
	}{
		"issue.create":  {fileIssue, filed},
		"issue.update":  {map[string]any{"identifier": "ENG-901", "comment": "Updated after approval"}, `SELECT COUNT(*) FROM mission_comments WHERE body='Updated after approval'`},
		"issue.comment": {map[string]any{"identifier": "ENG-901", "body": "Said after approval"}, `SELECT COUNT(*) FROM mission_comments WHERE body='Said after approval'`},
		"issue.link":    {map[string]any{"identifier": "ENG-901", "target_identifier": "ENG-902", "relation_type": "relates_to"}, `SELECT COUNT(*) FROM mission_relations WHERE relation_type='relates_to'`},
	} {
		t.Run(action+"/approved twice", func(t *testing.T) {
			r := newGatedRig(t)
			run, token := r.waiting(action, c.args)
			codes := make(chan int, 2)
			for range 2 {
				go func() { codes <- r.decide(token, "OWNER") }()
			}
			first, second := <-codes, <-codes
			if min(first, second) != http.StatusOK || max(first, second) < 400 {
				t.Errorf("two approvals: %d and %d", first, second)
			}
			status := r.ended(run)
			r.h.newExecutor().ResumeAfterApproval(run, newTestLogger())
			time.Sleep(100 * time.Millisecond)
			if n := r.count(t, c.done); status != "completed" || n != 1 || r.wentOn() != 1 {
				t.Errorf("%s, done %d times, went on %d times", status, n, r.wentOn())
			}
		})
		t.Run(action+"/restarted", func(t *testing.T) {
			r := newGatedRig(t)
			run, token := r.waiting(action, c.args)
			if err := r.wp.CompleteApproval(t.Context(), r.workspace, token, true, r.user, ""); err != nil {
				t.Fatal(err)
			}
			if r.status(run) != "waiting" || r.count(t, c.done) != 0 {
				t.Fatalf("before the restart: %s", r.status(run))
			}
			r.start()
			if _, _, err := r.h.newExecutor().ResumeInterruptedRuns(t.Context(), newTestLogger()); err != nil {
				t.Fatal(err)
			}
			if status, n := r.ended(run), r.count(t, c.done); status != "completed" || n != 1 {
				t.Errorf("%s, done %d times", status, n)
			}
		})
	}
}

// Nobody without the right to decide moves a waiting run.
func TestApprovalWithoutTheRightLeavesTheRunWaiting(t *testing.T) {
	r := newGatedRig(t)
	run, token := r.waiting("issue.create", fileIssue)
	for _, role := range []string{"MEMBER", "VIEWER", ""} {
		if code := r.decide(token, role); code != http.StatusForbidden {
			t.Errorf("%q approves: %d", role, code)
		}
	}
	time.Sleep(100 * time.Millisecond)
	if r.status(run) != "waiting" || r.wentOn() != 0 || r.count(t, filed) != 0 {
		t.Errorf("%s, went on %d times", r.status(run), r.wentOn())
	}
}

// A run that ended is not started again by an approval that comes late.
func TestLateApprovalDoesNotReviveARun(t *testing.T) {
	for _, status := range []string{"cancelled", "completed", "failed", "interrupted"} {
		t.Run(status, func(t *testing.T) {
			r := newGatedRig(t)
			run, token := r.waiting("issue.create", fileIssue)
			r.do(`UPDATE pipeline_runs SET status=? WHERE id=?`, status, run)
			r.decide(token, "OWNER")
			r.h.newExecutor().ResumeAfterApproval(run, newTestLogger())
			time.Sleep(100 * time.Millisecond)
			if r.status(run) != status || r.wentOn() != 0 || r.count(t, filed) != 0 {
				t.Errorf("%s, went on %d times", r.status(run), r.wentOn())
			}
		})
	}
	// Out of time, the run goes on only to say so.
	t.Run("expired", func(t *testing.T) {
		r := newGatedRig(t)
		run, token := r.waiting("issue.create", fileIssue)
		r.do(`UPDATE pipeline_waitpoints SET status='timed_out',decided_at='2026-12-20T10:00:00Z' WHERE token=?`, token)
		if code := r.decide(token, "OWNER"); code < 400 {
			t.Errorf("an expired approval: %d", code)
		}
		r.h.newExecutor().ResumeAfterApproval(run, newTestLogger())
		if status := r.ended(run); !strings.HasPrefix(status, "failed") || r.count(t, filed) != 0 {
			t.Errorf("%s, filed %d", status, r.count(t, filed))
		}
	})
}
