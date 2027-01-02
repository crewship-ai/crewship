package api

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/dispatch"
	"github.com/crewship-ai/crewship/internal/work"
)

// issueAtWork is an issue with a running agent, a queued one and a task that
// waits, next to another issue whose agent must never notice anything.
type issueAtWork struct {
	h              *IssueHandler
	user, ws, crew string
	agent, lead    string
	id, neighbour  string
	runID          string // the run of a-running
}

func newIssueAtWork(t *testing.T, owned bool) issueAtWork {
	t.Helper()
	h, user, ws, crew, lead, worker := newTestIssueHandler(t)
	f := issueAtWork{h: h, user: user, ws: ws, crew: crew, agent: worker, lead: lead}
	f.id = seedIssue(t, h.db, ws, crew, lead, "ENG-1", "IN_PROGRESS")
	f.neighbour = seedIssue(t, h.db, ws, crew, lead, "ENG-2", "IN_PROGRESS")
	// An agent runs one thing at a time, so the neighbour has its own.
	other := seedAgentRow(t, h.db, "a-other", ws, crew, "Other", "other", "AGENT")
	now := time.Now().UTC().Format(time.RFC3339)
	for _, issue := range []string{f.id, f.neighbour} {
		execOrFatal(t, h.db, `INSERT INTO chats (id,agent_id,workspace_id,title,mode,status,started_at,created_at,updated_at)
			VALUES (?,?,?,'Mission','MISSION','ACTIVE',?,?,?)`, issue, lead, ws, now, now, now)
	}
	for _, a := range []struct{ id, issue, agent, status string }{
		{"a-running", f.id, worker, "RUNNING"}, {"a-queued", f.id, lead, "QUEUED"}, {"a-neighbour", f.neighbour, other, "RUNNING"},
	} {
		execOrFatal(t, h.db, `INSERT INTO assignments (id,workspace_id,chat_id,mission_id,assigned_by_id,assigned_to_id,task,status,group_id,created_at)
			VALUES (?,?,?,?,?,?,'do work','PENDING',?,?)`, a.id, ws, a.issue, a.issue, lead, a.agent, a.issue, now)
		if owned {
			run := ownAssignment(t, h.db, a.id, a.status == "RUNNING")
			if a.id == "a-running" {
				f.runID = run
			}
		}
		execOrFatal(t, h.db, `UPDATE assignments SET status=? WHERE id=?`, a.status, a.id)
	}
	execOrFatal(t, h.db, `INSERT INTO mission_tasks (id,mission_id,assigned_agent_id,title,status,task_order,created_at,updated_at)
		VALUES ('t-next',?,?,'next','PENDING',1,?,?)`, f.id, worker, now, now)
	// The running agent was called by a mention.
	seedMention(t, h.db, ws, f.id, worker, user)
	return f
}

// seedMention records that a person called an agent in a comment of the issue.
func seedMention(t *testing.T, db *sql.DB, ws, issue, agent, user string) {
	t.Helper()
	execOrFatal(t, db, `INSERT INTO mission_comments (id,mission_id,author_type,author_id,body) VALUES ('c-call',?,'user',?,'please look')`, issue, user)
	execOrFatal(t, db, `INSERT INTO mission_activity (id,mission_id,actor_type,actor_id,action,details) VALUES ('e-call',?,'user',?,'mentioned',?)`, issue, user, agent)
	execOrFatal(t, db, `INSERT INTO mission_comment_mentions (id,workspace_id,mission_id,comment_id,agent_id,event_id,dispatch_state) VALUES ('m-call',?,?,'c-call',?,'e-call','dispatched')`, ws, issue, agent)
}

// ownAssignment gives an assignment its work record and, if asked, a live run.
func ownAssignment(t *testing.T, db *sql.DB, id string, running bool) string {
	t.Helper()
	tx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback() //nolint:errcheck
	receipt, err := acceptAssignmentTx(context.Background(), tx, id)
	if err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if !running {
		return ""
	}
	claimed, err := work.NewStore(db).Claim(context.Background(), work.ClaimOptions{LeaseOwner: "test", WorkID: receipt.WorkID})
	if err != nil {
		t.Fatal(err)
	}
	return claimed.RunID
}

func (f issueAtWork) call(t *testing.T, handler http.HandlerFunc, method, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, "/", strings.NewReader(body))
	req.SetPathValue("crewId", f.crew)
	req.SetPathValue("identifier", "ENG-1")
	req.SetPathValue("missionId", f.id)
	req = req.WithContext(withWorkspace(withUser(req.Context(), &AuthUser{ID: f.user}), f.ws, "OWNER"))
	rr := httptest.NewRecorder()
	handler(rr, req)
	return rr
}

func (f issueAtWork) agentSets(t *testing.T, status, agent, run string) *httptest.ResponseRecorder {
	t.Helper()
	return chatIssueCall(t, NewInternalIssueHandler(f.h.db, nil, f.h.logger).UpdateStatus, http.MethodPatch, "ENG-1",
		map[string]any{"workspace_id": f.ws, "agent_id": agent, "author_run_id": run, "status": status})
}

func (f issueAtWork) text(t *testing.T, query string, args ...any) (out string) {
	t.Helper()
	if err := f.h.db.QueryRow(query, args...).Scan(&out); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return
}

// asked says whether an assignment, and the live run or queued work behind it, was told to stop.
func (f issueAtWork) asked(t *testing.T, id string) (assignment, behind bool) {
	t.Helper()
	assignment = f.text(t, `SELECT COALESCE(cancel_requested_at,'') FROM assignments WHERE id=?`, id) != ""
	behind = f.text(t, `SELECT w.state='cancelled' OR EXISTS(SELECT 1 FROM work_attempts t WHERE t.work_id=w.id AND t.cancel_requested_at IS NOT NULL)
		FROM work_items w WHERE w.domain_id=?`, id) == "1"
	return
}

func (f issueAtWork) expectStopped(t *testing.T, ids ...string) {
	t.Helper()
	for _, id := range ids {
		if assignment, behind := f.asked(t, id); !assignment || !behind {
			t.Errorf("%s was not stopped: assignment=%t work=%t", id, assignment, behind)
		}
	}
	if assignment, behind := f.asked(t, "a-neighbour"); assignment || behind {
		t.Errorf("the agent of another issue was stopped: assignment=%t work=%t", assignment, behind)
	}
}

// Cancelling an issue ends the work it started, as Stop does, whichever way it
// is cancelled. Left alone, the agent went on changing files.
func TestIssue_CancelByStatusStopsItsWork(t *testing.T) {
	for name, cancel := range map[string]func(*testing.T, issueAtWork) *httptest.ResponseRecorder{
		"cancelled": func(t *testing.T, f issueAtWork) *httptest.ResponseRecorder {
			return f.call(t, f.h.Update, http.MethodPatch, `{"status":"CANCELLED"}`)
		},
		"duplicate": func(t *testing.T, f issueAtWork) *httptest.ResponseRecorder {
			return f.call(t, f.h.Update, http.MethodPatch, `{"status":"DUPLICATE"}`)
		},
		"bulk": func(t *testing.T, f issueAtWork) *httptest.ResponseRecorder {
			return f.call(t, f.h.BulkUpdate, http.MethodPatch, `{"ids":["`+f.id+`"],"updates":{"status":"CANCELLED"}}`)
		},
		"bulk duplicate": func(t *testing.T, f issueAtWork) *httptest.ResponseRecorder {
			return f.call(t, f.h.BulkUpdate, http.MethodPatch, `{"ids":["`+f.id+`"],"updates":{"status":"DUPLICATE"}}`)
		},
		"agent": func(t *testing.T, f issueAtWork) *httptest.ResponseRecorder {
			return f.agentSets(t, "CANCELLED", f.lead, "")
		},
		"agent duplicate": func(t *testing.T, f issueAtWork) *httptest.ResponseRecorder {
			return f.agentSets(t, "DUPLICATE", f.lead, "")
		},
		"mission": func(t *testing.T, f issueAtWork) *httptest.ResponseRecorder {
			return f.call(t, NewMissionHandler(f.h.db, nil, nil, f.h.logger).Update, http.MethodPatch, `{"status":"CANCELLED"}`)
		},
		"stop": func(t *testing.T, f issueAtWork) *httptest.ResponseRecorder {
			return f.call(t, f.h.Stop, http.MethodPost, ``)
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newIssueAtWork(t, true)
			if rr := cancel(t, f); rr.Code != http.StatusOK {
				t.Fatalf("cancel = %d %s", rr.Code, rr.Body)
			}
			f.expectStopped(t, "a-running", "a-queued")
			if task := f.text(t, `SELECT status FROM mission_tasks WHERE id='t-next'`); task != "CANCELLED" {
				t.Errorf("waiting task = %s, want CANCELLED", task)
			}
			if status := f.text(t, `SELECT status FROM missions WHERE id=?`, f.id); !endedStatus(status) {
				t.Errorf("issue = %s", status)
			}
			// The check before a start compares with this time.
			if f.text(t, `SELECT COALESCE(completed_at,'') FROM missions WHERE id=?`, f.id) == "" {
				t.Error("the cancellation has no time")
			}
		})
	}
}

// A failed issue is cancelled in one step, by a person, in bulk or by an agent,
// and can then be deleted.
func TestIssue_CancelAfterFailure(t *testing.T) {
	for name, cancel := range map[string]func(issueAtWork) *httptest.ResponseRecorder{
		"person": func(f issueAtWork) *httptest.ResponseRecorder {
			return f.call(t, f.h.Update, http.MethodPatch, `{"status":"CANCELLED"}`)
		},
		"bulk": func(f issueAtWork) *httptest.ResponseRecorder {
			return f.call(t, f.h.BulkUpdate, http.MethodPatch, `{"ids":["`+f.id+`"],"updates":{"status":"CANCELLED"}}`)
		},
		"agent": func(f issueAtWork) *httptest.ResponseRecorder {
			return f.agentSets(t, "CANCELLED", f.lead, "")
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newIssueAtWork(t, true)
			execOrFatal(t, f.h.db, `UPDATE missions SET status='FAILED' WHERE id=?`, f.id)
			if rr := cancel(f); rr.Code != http.StatusOK {
				t.Fatalf("cancel = %d %s", rr.Code, rr.Body)
			}
			if status := f.text(t, `SELECT status FROM missions WHERE id=?`, f.id); status != "CANCELLED" {
				t.Fatalf("issue = %s, want CANCELLED", status)
			}
			f.expectStopped(t, "a-running", "a-queued")
			if rr := f.call(t, f.h.Delete, http.MethodDelete, ``); rr.Code != http.StatusNoContent {
				t.Fatalf("delete = %d %s", rr.Code, rr.Body)
			}
		})
	}
}

func endedStatus(status string) bool { return status == "CANCELLED" || status == "DUPLICATE" }

// Other changes, and DONE, leave the work alone.
func TestIssue_OtherChangesLeaveItsWorkAlone(t *testing.T) {
	for _, body := range []string{`{"priority":"high"}`, `{"status":"REVIEW"}`} {
		f := newIssueAtWork(t, true)
		// An open task would keep the issue from going to review.
		execOrFatal(t, f.h.db, `UPDATE mission_tasks SET status='COMPLETED' WHERE id='t-next'`)
		if rr := f.call(t, f.h.Update, http.MethodPatch, body); rr.Code != http.StatusOK {
			t.Fatalf("%s = %d %s", body, rr.Code, rr.Body)
		}
		for _, id := range []string{"a-running", "a-queued"} {
			if assignment, behind := f.asked(t, id); assignment || behind {
				t.Errorf("%s stopped %s", body, id)
			}
		}
	}
}

// The agent that cancels an issue still finishes its own turn, so it can say
// what it did. Everybody else on the issue stops.
func TestAgentCancelsIssue_StopsTheOthers(t *testing.T) {
	f := newIssueAtWork(t, true)
	f.recordStart(t, f.runID, f.agent)
	rr := f.agentSets(t, "CANCELLED", f.agent, f.runID)
	if rr.Code != http.StatusOK {
		t.Fatalf("cancel = %d %s", rr.Code, rr.Body)
	}
	f.expectStopped(t, "a-queued")
	if assignment, behind := f.asked(t, "a-running"); assignment || behind {
		t.Error("the agent was cut off while it reported the cancellation")
	}
}

// An agent that names somebody else's run does not save that run.
func TestAgentCancelsIssue_CannotSpareAnotherAgent(t *testing.T) {
	f := newIssueAtWork(t, true)
	f.recordStart(t, f.runID, f.agent)
	if rr := f.agentSets(t, "CANCELLED", f.lead, f.runID); rr.Code != http.StatusForbidden {
		t.Fatalf("cancel in the name of another run = %d %s, want 403", rr.Code, rr.Body)
	}
	if status := f.text(t, `SELECT status FROM missions WHERE id=?`, f.id); status != "IN_PROGRESS" {
		t.Errorf("a refused call left the issue %s", status)
	}
	// Should that check ever let it through, the stop itself does not spare it.
	tx, err := f.h.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback() //nolint:errcheck
	if _, err = stopIssueWorkTx(t.Context(), tx, f.id, issueWorkCaller{agentID: f.lead, runID: f.runID}, time.Now().UTC().Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	f.expectStopped(t, "a-running", "a-queued")
}

// recordStart writes the start of a run as the host does; without it the
// server does not accept the run's id.
func (f issueAtWork) recordStart(t *testing.T, run, agent string) {
	t.Helper()
	execOrFatal(t, f.h.db, `INSERT INTO journal_entries(id,workspace_id,agent_id,trace_id,entry_type,actor_type,summary,payload) VALUES('start-'||?,?,?,?,'run.started','orchestrator','started','{"trigger_type":"ASSIGNMENT","host_admitted":true}')`, run, f.ws, agent, run)
}

// The mission route knows no duplicates, so it needs no time for them.
func TestMissionUpdate_RefusesDuplicate(t *testing.T) {
	f := newIssueAtWork(t, true)
	if rr := f.call(t, NewMissionHandler(f.h.db, nil, nil, f.h.logger).Update, http.MethodPatch, `{"status":"DUPLICATE"}`); rr.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", rr.Code)
	}
}

// After a deletion nothing leads from the issue to its agents, so they are
// stopped with it.
func TestIssue_DeleteStopsItsWork(t *testing.T) {
	for name, remove := range map[string]func(issueAtWork) http.HandlerFunc{
		"issue":   func(f issueAtWork) http.HandlerFunc { return f.h.Delete },
		"mission": func(f issueAtWork) http.HandlerFunc { return NewMissionHandler(f.h.db, nil, nil, f.h.logger).Delete },
	} {
		t.Run(name, func(t *testing.T) {
			f := newIssueAtWork(t, true)
			execOrFatal(t, f.h.db, `UPDATE missions SET status='CANCELLED' WHERE id=?`, f.id)
			if rr := f.call(t, remove(f), http.MethodDelete, ``); rr.Code != http.StatusNoContent && rr.Code != http.StatusOK {
				t.Fatalf("delete = %d %s", rr.Code, rr.Body)
			}
			if left := f.text(t, `SELECT COUNT(*) FROM missions WHERE id=?`, f.id); left != "0" {
				t.Fatal("the issue is still there")
			}
			// The mention was still waiting to be delivered.
			if left := f.text(t, `SELECT COUNT(*) FROM mission_comment_mentions WHERE id='m-call'`); left != "0" {
				t.Error("the waiting mention is still there")
			}
			f.expectStopped(t, "a-running", "a-queued")
		})
	}
}

// Deleting a crew removes its issues, also one that called an agent.
func TestCrewDelete_WithMentionedAgent(t *testing.T) {
	f := newIssueAtWork(t, true)
	rr := httptest.NewRecorder()
	NewCrewHandler(f.h.db, f.h.logger).Delete(rr, crewDeleteReq(f.user, f.ws, f.crew))
	if rr.Code >= 300 {
		t.Fatalf("delete = %d %s", rr.Code, rr.Body)
	}
	if left := f.text(t, `SELECT COUNT(*) FROM missions WHERE id=?`, f.id); left != "0" {
		t.Error("the issue is still there")
	}
}

// A refused deletion changes nothing: neither one of an issue in progress nor
// one whose agent only a stop through the issue can reach.
func TestIssue_RefusedDeleteLeavesItsWorkAlone(t *testing.T) {
	for name, c := range map[string]struct {
		owned  bool
		status string
		want   int
	}{
		"in progress":    {true, "IN_PROGRESS", http.StatusBadRequest},
		"no work record": {false, "CANCELLED", http.StatusConflict},
	} {
		t.Run(name, func(t *testing.T) {
			f := newIssueAtWork(t, c.owned)
			execOrFatal(t, f.h.db, `UPDATE missions SET status=? WHERE id=?`, c.status, f.id)
			if rr := f.call(t, f.h.Delete, http.MethodDelete, ``); rr.Code != c.want {
				t.Fatalf("delete = %d %s, want %d", rr.Code, rr.Body, c.want)
			}
			if got := f.text(t, `SELECT (SELECT COUNT(*) FROM missions WHERE id=?)||' '||(SELECT COUNT(*) FROM assignments WHERE mission_id=? AND cancel_requested_at IS NULL)||' '||(SELECT status FROM mission_tasks WHERE id='t-next')`, f.id, f.id); got != "1 2 PENDING" {
				t.Errorf("a refused delete left %q, want the issue, both assignments and the task as they were", got)
			}
		})
	}
}

// The last check before a start also asks the issue.
func TestAssignmentStart_RefusesWorkOfACancelledIssue(t *testing.T) {
	const cancelled = `UPDATE missions SET status='CANCELLED', completed_at=datetime('now', ?) WHERE identifier='ENG-1'`
	const parent = `UPDATE assignments SET parent_assignment_id='parent' WHERE id='next'`
	for name, c := range map[string]struct {
		setup   func(*testing.T, *sql.DB)
		stopped bool
	}{
		"waited when the issue was cancelled": {func(t *testing.T, db *sql.DB) { execOrFatal(t, db, cancelled, "+1 minute") }, true},
		"asked for after the cancellation":    {func(t *testing.T, db *sql.DB) { execOrFatal(t, db, cancelled, "-1 minute") }, false},
		"handed over by a run stopped with its issue": {func(t *testing.T, db *sql.DB) {
			execOrFatal(t, db, `UPDATE assignments SET cancel_requested_at=datetime('now'), cancel_reason='issue stopped' WHERE id='parent'`)
			execOrFatal(t, db, parent)
		}, true},
		"handed over by a run a person stopped in chat": {func(t *testing.T, db *sql.DB) {
			execOrFatal(t, db, `UPDATE assignments SET cancel_requested_at=datetime('now'), cancel_reason='stopped by a person' WHERE id='parent'`)
			execOrFatal(t, db, parent)
		}, false},
		"handed over for the same issue": {func(t *testing.T, db *sql.DB) {
			execOrFatal(t, db, `UPDATE assignments SET mission_id=(SELECT mission_id FROM assignments WHERE id='next'), cancel_requested_at=datetime('now'), cancel_reason='issue stopped' WHERE id='parent'`)
			execOrFatal(t, db, parent)
		}, true},
		"handed over for another issue": {func(t *testing.T, db *sql.DB) {
			execOrFatal(t, db, `INSERT INTO missions(id,workspace_id,crew_id,lead_agent_id,trace_id,title,status,mission_type,identifier,completed_at) SELECT 'cancelled-issue',workspace_id,crew_id,lead_agent_id,'trace-cancelled','Cancelled','CANCELLED','issue','ENG-9',datetime('now') FROM missions WHERE identifier='ENG-1'`)
			execOrFatal(t, db, `UPDATE assignments SET mission_id='cancelled-issue', cancel_requested_at=datetime('now'), cancel_reason='issue stopped' WHERE id='parent'`)
			execOrFatal(t, db, parent)
		}, false},
		"issue in progress": {func(*testing.T, *sql.DB) {}, false},
	} {
		t.Run(name, func(t *testing.T) {
			f := setupDelegationFixture(t)
			mission := seedIssue(t, f.db, f.wsID, "crewD", f.lead, "ENG-1", "IN_PROGRESS")
			f.insertRootDispatch(t, "parent", f.lead, f.lead, "RUNNING")
			f.insertRootDispatch(t, "next", f.lead, f.work1, "PENDING")
			execOrFatal(t, f.db, `UPDATE assignments SET mission_id=? WHERE id='next'`, mission)
			ownAssignment(t, f.db, "next", false)
			claimed, err := work.NewStore(f.db).Claim(context.Background(), work.ClaimOptions{LeaseOwner: "test", AgentID: f.work1})
			if err != nil {
				t.Fatal(err)
			}
			c.setup(t, f.db)
			a := dispatch.Assignment{Item: claimed.Item, RunID: claimed.RunID, Attempt: claimed.Attempt, Generation: claimed.Generation}
			// Allow lets the runtime settle the cancel; the mark on the attempt is what keeps the agent from starting.
			if d, err := (assignmentWorkAuthorizer{h: f.h}).Authorize(context.Background(), a); err != nil || d != dispatch.Allow() {
				t.Fatalf("decision = %v %v", d, err)
			}
			var marked bool
			if err := f.db.QueryRow(`SELECT cancel_requested_at IS NOT NULL FROM work_attempts WHERE run_id=?`, claimed.RunID).Scan(&marked); err != nil {
				t.Fatal(err)
			}
			if marked != c.stopped {
				t.Errorf("stopped before the start = %t, want %t", marked, c.stopped)
			}
			if got := f.h.assignmentCancelRequested(context.Background(), "next"); got != c.stopped {
				t.Errorf("the runner sees stopped = %t, want %t", got, c.stopped)
			}
		})
	}
}

// A routine that waits for an approval has nobody left to hear of the
// cancellation, so it ends with the issue. One that is in the middle of a step,
// maybe the very step that cancels the issue, is left to finish that step.
func TestIssue_CancelEndsOnlyItsWaitingRoutine(t *testing.T) {
	f := newIssueAtWork(t, true)
	seedPipelineRow(t, f.h.db, f.ws, "p1", "p1")
	for _, status := range []string{"waiting", "running"} {
		seedRunRow(t, f.h.db, f.ws, "p1", "p1", status, status)
		execOrFatal(t, f.h.db, `INSERT INTO issue_executions(id,mission_id,work_revision,brief_revision,stage,reviewer_agent_id,routine_run_id,created_at,updated_at) VALUES(?,?,0,0,?,?,?,datetime('now'),datetime('now'))`,
			"x-"+status, f.id, map[string]string{"waiting": "accepted", "running": "working"}[status], f.lead, status)
		execOrFatal(t, f.h.db, `INSERT INTO pipeline_waitpoints(token,workspace_id,pipeline_run_id,step_id,kind,timeout_at) VALUES(?,?,?,'ask','approval',datetime('now','+1 day'))`, "w-"+status, f.ws, status)
	}
	if rr := f.agentSets(t, "CANCELLED", f.lead, ""); rr.Code != http.StatusOK {
		t.Fatalf("cancel = %d %s", rr.Code, rr.Body)
	}
	for run, want := range map[string]string{"waiting": "cancelled cancelled", "running": "running pending"} {
		if got := f.text(t, `SELECT r.status||' '||w.status FROM pipeline_runs r JOIN pipeline_waitpoints w ON w.pipeline_run_id=r.id WHERE r.id=?`, run); got != want {
			t.Errorf("%s routine = %q, want %q", run, got, want)
		}
	}
}
