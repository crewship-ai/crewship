package api

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// A person stopped the agent, not the issue: the round waits for a person and
// the issue is in REVIEW. No agent may move it back and start the work again.

// stoppedWorker starts ENG-1 and has its agent stopped at the given time.
// fromResult leaves the stop only in the run's stored result, as after a restart.
func (f startFixture) stoppedWorker(t *testing.T, at string, fromResult bool) {
	t.Helper()
	if code, body := f.start(t, "ENG-1", "first"); code != http.StatusOK {
		t.Fatalf("start = %d %s", code, body)
	}
	round := f.text(t, `SELECT id FROM issue_executions WHERE mission_id=?`, f.issue)
	by, result := "agent_stop", ""
	if fromResult {
		by, result = "", `{"metadata":{"stop_origin":"agent_stop"}}`
	}
	execOrFatal(t, f.h.db, `INSERT INTO assignments(id,workspace_id,chat_id,assigned_by_id,assigned_to_id,task,status,mission_id,issue_execution_id) VALUES('w1',?,?,?,'agent-worker','t','CANCELLED',?,?)`, f.workspace, f.chat, f.agent, f.issue, round)
	execOrFatal(t, f.h.db, `INSERT INTO work_items(id,workspace_id,source,domain_kind,domain_id,agent_id,state,generation,attempts,eligible_at,created_at,updated_at) VALUES('wi',?,'assignment','assignment','w1','agent-worker','cancelled',1,1,?,?,?)`, f.workspace, at, at, at)
	execOrFatal(t, f.h.db, `INSERT INTO work_attempts(run_id,work_id,attempt,generation,lease_owner,lease_expires_at,heartbeat_at,started_at,ended_at,cancel_requested_by,run_result_json) VALUES('r1','wi',1,1,'host',?,?,?,?,?,NULLIF(?,''))`, at, at, at, at, by, result)
	execOrFatal(t, f.h.db, `UPDATE mission_tasks SET status='CANCELLED' WHERE mission_id=?`, f.issue)
	execOrFatal(t, f.h.db, `UPDATE issue_executions SET stage='needs_human',verdict='needs_human' WHERE id=?`, round)
	execOrFatal(t, f.h.db, `UPDATE missions SET status='REVIEW' WHERE id=?`, f.issue)
}

// scheduledRun is a run of the agent's schedule in its own chat.
func (f startFixture) scheduledRun(t *testing.T) startFixture {
	t.Helper()
	execOrFatal(t, f.h.db, `INSERT INTO chats(id,workspace_id,agent_id) VALUES('scheduled-chat',?,?)`, f.workspace, f.agent)
	host := NewInternalHandler(f.h.db, "host", newTestLogger())
	wireTestJournalForHandler(t, f.h.db, host)
	rr := httptest.NewRecorder()
	host.CreateRun(rr, httptest.NewRequest("POST", "/api/v1/internal/runs", jsonBody(map[string]any{"id": "scheduled-run", "workspace_id": f.workspace, "agent_id": f.agent, "chat_id": "scheduled-chat", "trigger_type": "SCHEDULED"})))
	if rr.Code != http.StatusCreated {
		t.Fatalf("scheduled run = %d %s", rr.Code, rr.Body)
	}
	f.chat, f.run = "scheduled-chat", "scheduled-run"
	return f
}

const (
	laterThanEveryRun = "2099-01-01T00:00:00Z"
	beforeEveryRun    = "2026-01-01T00:00:00Z"
	stoppedWords      = "A person stopped the work on ENG-1"
)

func TestSecAgentStartIssue_StopOfTheAgentHolds(t *testing.T) {
	for name, fromResult := range map[string]bool{"in the ledger": false, "only in the result": true} {
		t.Run(name, func(t *testing.T) {
			f := newStartFixture(t)
			f.stoppedWorker(t, laterThanEveryRun, fromResult)
			f.agentStatus(t, "back", "TODO")
			f.refused(t, "ENG-1", "same run", stoppedWords)
			f.agentStatus(t, "around", "BACKLOG", "TODO")
			f.refused(t, "ENG-1", "after more moves", stoppedWords)

			seedChatIssueRun(t, f.h, f.workspace, f.agent, f.user, "other-chat", "other-run")
			other := f
			other.chat, other.run = "other-chat", "other-run"
			other.refused(t, "ENG-1", "another run", stoppedWords)

			// The lead of another agent, and a run that no person asked for.
			execOrFatal(t, f.h.db, `INSERT INTO agents(id,workspace_id,crew_id,name,slug,agent_role) VALUES('agent-second',?,?,'Second','second','AGENT')`, f.workspace, f.crew)
			seedChatIssueRun(t, f.h, f.workspace, "agent-second", f.user, "second-chat", "second-run")
			second := f
			second.agent, second.chat, second.run = "agent-second", "second-chat", "second-run"
			second.refused(t, "ENG-1", "another agent", stoppedWords)
			f.scheduledRun(t).refused(t, "ENG-1", "scheduled", stoppedWords)
		})
	}
}

func TestAgentStartIssue_AMessageAfterTheStopOfTheAgentLiftsIt(t *testing.T) {
	f := newStartFixture(t)
	f.stoppedWorker(t, beforeEveryRun, false)
	f.agentStatus(t, "back", "TODO")
	if code, body := f.start(t, "ENG-1", "asked again"); code != http.StatusOK {
		t.Errorf("start = %d %s", code, body)
	}
}

// A person's own start works at once, and an older stop then binds nobody.
func TestAgentStartIssue_APersonsStartEndsTheStopOfTheAgent(t *testing.T) {
	f := newStartFixture(t)
	f.stoppedWorker(t, laterThanEveryRun, false)
	execOrFatal(t, f.h.db, `UPDATE issue_executions SET created_at='2026-01-01T00:00:00Z'`)
	f.agentStatus(t, "back", "TODO")
	f.asPerson(t, personStart, nil)
	if got := f.text(t, `SELECT status FROM missions WHERE id=?`, f.issue); got != "IN_PROGRESS" {
		t.Fatalf("after a person's start the issue is %s", got)
	}
	execOrFatal(t, f.h.db, `UPDATE issue_executions SET stage='accepted'`)
	execOrFatal(t, f.h.db, `UPDATE mission_tasks SET status='COMPLETED' WHERE mission_id=?`, f.issue)
	execOrFatal(t, f.h.db, `UPDATE missions SET status='TODO' WHERE id=?`, f.issue)
	if code, body := f.start(t, "ENG-1", "later"); code != http.StatusOK {
		t.Errorf("start = %d %s", code, body)
	}
}

// Nothing changes for a scheduled run on an issue that nobody stopped.
func TestAgentStartIssue_AScheduledRunStartsWorkNobodyStopped(t *testing.T) {
	f := newStartFixture(t)
	if code, body := f.scheduledRun(t).start(t, "ENG-1", "scheduled"); code != http.StatusOK {
		t.Errorf("start = %d %s", code, body)
	}
}
