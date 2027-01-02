package api

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/runauthority"
)

// questionIssue is an issue a person gave to agent "first". Run "a" answers a
// question about the page, run "x" an ordinary message.
type questionIssue struct {
	*handOnFixture
	bound string
}

func newQuestionIssue(t *testing.T, bound bool) *questionIssue {
	t.Helper()
	f := &questionIssue{handOnFixture: newHandOnFixture(t)}
	db := f.h.db
	mustExec(t, db, `UPDATE workspace_members SET role='MANAGER' WHERE user_id='insider' AND workspace_id=?`, f.ws)
	f.question(t, "a", f.pageID)
	f.question(t, "x", "")
	mustExec(t, db, `INSERT INTO missions(id,workspace_id,crew_id,lead_agent_id,trace_id,title,status,number,identifier,mission_type,assignee_type,assignee_id,delegate_agent_id,created_at,updated_at)
 VALUES('m1',?,?,'first','tr1','Issue','TODO',901,'QI-901','issue','agent','first','first',datetime('now'),datetime('now'))`, f.ws, f.crew)
	mustExec(t, db, `INSERT INTO chats(id,agent_id,workspace_id,mode,status) VALUES('m1','first',?,'MISSION','ACTIVE')`, f.ws)
	if bound {
		tx, err := db.BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback() }()
		o, err := runauthority.CaptureWebOrigin(t.Context(), tx, "web_issue", "m1", "insider", f.ws)
		if err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		f.bound = o.ID
		mustExec(t, db, `UPDATE missions SET chat_origin_id=? WHERE id='m1'`, o.ID)
	}
	return f
}

func (f *questionIssue) send(handler http.HandlerFunc, body map[string]any) *httptest.ResponseRecorder {
	body["workspace_id"], body["agent_id"] = f.ws, "first"
	r := httptest.NewRequest(http.MethodPost, "/", jsonBody(body))
	r.SetPathValue("identifier", "QI-901")
	w := httptest.NewRecorder()
	handler(w, r)
	return w
}

func (f *questionIssue) handOff(run string) *httptest.ResponseRecorder {
	body := map[string]any{"operation_id": "op", "revision": 0, "action": "handoff_agent", "target_id": f.agent, "note": "WRITE-THE-PAGE"}
	if run != "" {
		body["author_run_id"] = run
	}
	return f.send(f.issues.Work, body)
}

// wantIssue checks whether work on the issue may write the page, that a
// person's own issue keeps that person's rights, and that another one gets
// nobody's.
func (f *questionIssue) wantIssue(t *testing.T, held bool) {
	t.Helper()
	origin := f.origin(t, `SELECT COALESCE(chat_origin_id,'') FROM missions WHERE id='m1'`)
	if got, err := f.h.pageQuestionRoutine(t.Context(), f.ws, origin, "", f.pageID); err != nil || got != held {
		t.Errorf("work on the issue is held %v (%v), want %v", got, err, held)
	}
	if !held && origin != f.bound {
		t.Errorf("the issue has origin %q, want its own %q", origin, f.bound)
	}
	if f.bound == "" && held {
		if _, err := runauthority.ValidateOrigin(t.Context(), f.h.db, origin, "first", f.ws); !errors.Is(err, runauthority.ErrStartByPerson) || !errors.Is(err, runauthority.ErrUnavailable) {
			t.Errorf("work on the issue without a person: %v", err)
		}
	}
	if f.bound != "" {
		o, err := runauthority.ValidateOriginReceipt(t.Context(), f.h.db, origin, f.ws)
		if err != nil || o.HumanAuthority.Kind != "web_issue" {
			t.Errorf("the issue has other rights: %+v %v", o.HumanAuthority, err)
		}
	}
}

// reattached is the work that starts when the server does.
func (f *questionIssue) reattached(t *testing.T) (id, task, origin string) {
	t.Helper()
	engine := orchestrator.NewMissionEngine(f.h.db, nil, nil, newTestLogger())
	defer engine.Shutdown()
	engine.ReattachInProgressMissions(t.Context())
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if f.h.db.QueryRow(`SELECT id,task,COALESCE(chat_origin_id,'') FROM assignments WHERE mission_id='m1'`).Scan(&id, &task, &origin) == nil {
			return id, task, origin
		}
		if time.Now().After(deadline) {
			t.Fatal("the issue did not start")
		}
	}
}

// What an agent writes into an issue while a question about the page is answered
// is in the brief of whoever works on it next, so that work does not write the
// page. From an ordinary message the issue stays as it is.
func TestQuestionIssue_AgentText(t *testing.T) {
	doors := map[string]func(*testing.T, *questionIssue, string) *httptest.ResponseRecorder{
		"handoff": func(_ *testing.T, f *questionIssue, run string) *httptest.ResponseRecorder { return f.handOff(run) },
		"handoff to a person": func(_ *testing.T, f *questionIssue, run string) *httptest.ResponseRecorder {
			return f.send(f.issues.Work, map[string]any{"operation_id": "op", "revision": 0, "action": "handoff_human", "target_id": "insider", "note": "note", "author_run_id": run})
		},
		"comment": func(_ *testing.T, f *questionIssue, run string) *httptest.ResponseRecorder {
			return f.send(f.issues.CreateComment, map[string]any{"body": "text", "author_run_id": run, "operation_key": "k"})
		},
		"update with a comment": func(_ *testing.T, f *questionIssue, run string) *httptest.ResponseRecorder {
			return f.send(f.issues.UpdateStatus, map[string]any{"comment": "text", "author_run_id": run, "operation_key": "k"})
		},
		"assignment": func(t *testing.T, f *questionIssue, run string) *httptest.ResponseRecorder {
			// Work on the issue that came from the run.
			f.as("first").journal(t, "on-issue", "run.started", map[string]any{"trigger_type": "ASSIGNMENT", "host_admitted": true, "chat_id": "m1", "chat_origin_id": f.capture(t, run)})
			return f.assign(t, "on-issue", "m1", "first", "second")
		},
	}
	for name, write := range doors {
		for _, bound := range []bool{true, false} {
			for _, run := range []string{"a", "x"} {
				t.Run(name+"/"+run+map[bool]string{true: "/bound", false: "/unbound"}[bound], func(t *testing.T) {
					f := newQuestionIssue(t, bound)
					if w := write(t, f, run); w.Code >= 300 {
						t.Fatalf("%d %s", w.Code, w.Body)
					}
					f.wantIssue(t, run == "a")
				})
			}
		}
	}
	// A change of a field carries no text.
	f := newQuestionIssue(t, true)
	if w := f.send(f.issues.UpdateStatus, map[string]any{"status": "IN_PROGRESS", "priority": "high", "author_run_id": "a", "operation_key": "k"}); w.Code != http.StatusOK {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	f.wantIssue(t, false)
}

// The result of work from a question, written into the issue when it ends.
func TestQuestionIssue_ResultOfWork(t *testing.T) {
	for run, held := range map[string]bool{"a": true, "x": false} {
		f := newQuestionIssue(t, true)
		mustExec(t, f.h.db, `INSERT INTO assignments(id,workspace_id,chat_id,mission_id,assigned_by_id,assigned_to_id,task,status,created_at,chat_origin_id) VALUES('done',?,'m1','m1','first','first','t','COMPLETED',datetime('now'),?)`, f.ws, f.capture(t, run))
		if written, err := orchestrator.WriteAssignmentResultComment(t.Context(), f.h.db, "done", f.ws, "m1", "first", "c1", "result", "2026-12-22T10:00:00Z"); err != nil || !written {
			t.Fatalf("written %v, %v", written, err)
		}
		f.wantIssue(t, held)
	}
}

// A handed off issue that nobody started, but that an agent of an earlier
// version moved to In progress, starts when the server does. An agent can no
// longer leave an issue like that.
func TestQuestionIssue_HandoffStartedByTheServer(t *testing.T) {
	f := newQuestionIssue(t, true)
	if w := f.handOff("a"); w.Code != http.StatusOK {
		t.Fatalf("handoff: %d %s", w.Code, w.Body)
	}
	if w := f.send(f.issues.UpdateStatus, map[string]any{"status": "IN_PROGRESS", "author_run_id": "a", "operation_key": "k"}); w.Code != http.StatusConflict {
		t.Fatalf("a move that starts no work: %d %s", w.Code, w.Body)
	}
	mustExec(t, f.h.db, `UPDATE missions SET status='IN_PROGRESS' WHERE id='m1'`)
	_, task, origin := f.reattached(t)
	if !strings.Contains(task, "WRITE-THE-PAGE") {
		t.Fatalf("the brief has no note: %s", task)
	}
	f.end(t, "a")
	f.work(t, "next", f.agent, origin)
	if w := f.pushTo(t, "health", f.agent); !strings.Contains(w.Body.String(), "question_read_only") {
		t.Errorf("the next agent's push: %d %s", w.Code, w.Body)
	}
}

// A handoff names the live run of the agent that makes it.
func TestQuestionIssue_HandoffNeedsTheRun(t *testing.T) {
	f := newQuestionIssue(t, true)
	f.work(t, "others", "second", "")
	f.work(t, "ended", "first", "")
	f.as("first").end(t, "ended")
	for run, code := range map[string]string{"": errCodeHandoffRunRequired, "made-up": "run_authority_unavailable", "others": "run_identity_mismatch", "ended": "run_identity_mismatch"} {
		w := f.handOff(run)
		if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), code) {
			t.Errorf("run %q: %d %s, want %s", run, w.Code, w.Body, code)
		}
		if run == "" && !strings.Contains(w.Body.String(), "restart-agents") {
			t.Errorf("the refusal does not say what to do: %s", w.Body)
		}
	}
	if n := pageAuthorityCount(t, f.h.db, `SELECT (SELECT COUNT(*) FROM mission_comments WHERE mission_id='m1')+(SELECT COUNT(*) FROM mission_tasks WHERE mission_id='m1')`); n != 0 {
		t.Errorf("a refused handoff wrote %d rows", n)
	}
	// Work no person asked for hands off as before.
	f.work(t, "own", "first", "")
	if w := f.handOff("own"); w.Code != http.StatusOK {
		t.Fatalf("own work: %d %s", w.Code, w.Body)
	}
	f.wantIssue(t, false)
}

// An agent that mentions another one in an issue with text from a question
// brings that text along; a person who does it asks for the work themselves.
func TestQuestionIssue_Mention(t *testing.T) {
	for author, held := range map[string]bool{"agent": true, "user": false} {
		f := newQuestionIssue(t, true)
		if w := f.handOff("a"); w.Code != http.StatusOK {
			t.Fatalf("handoff: %d %s", w.Code, w.Body)
		}
		id := map[string]string{"agent": "first", "user": "insider"}[author]
		mustExec(t, f.h.db, `INSERT INTO mission_comments(id,mission_id,author_type,author_id,body,created_at,updated_at,chat_origin_id) VALUES('said','m1',?,?,'@second',datetime('now'),datetime('now'),?)`, author, id, f.capture(t, "x"))
		run, err := f.assignments.DispatchMention(t.Context(), mentionDispatchRequest{WorkspaceID: f.ws, MissionID: "m1", Identifier: "QI-901", IssueTitle: "Issue", IssueCrewID: f.crew, CommentID: "said", CommentBody: "@second", AuthorType: author, AuthorID: id, AuthorName: id, TargetAgentID: "second"})
		if err != nil {
			t.Fatal(err)
		}
		f.assignments.WaitDispatches()
		origin := f.origin(t, `SELECT COALESCE(chat_origin_id,'') FROM assignments WHERE id=?`, run)
		if got, err := f.h.pageQuestionRoutine(t.Context(), f.ws, origin, "", f.pageID); err != nil || got != held {
			t.Errorf("mentioned by %s: held %v (%v), want %v", author, got, err, held)
		}
	}
}

// An issue nobody asked for has work of its own. A comment from a question about
// a page does not make that work the asker's: it waits for a person, who starts
// it with their own rights.
func TestQuestionIssue_CommentGivesNoRights(t *testing.T) {
	for _, commented := range []bool{false, true} {
		f := newQuestionIssue(t, false)
		db := f.h.db
		mustExec(t, db, `INSERT INTO mission_tasks(id,mission_id,assigned_agent_id,title,description,status,task_order,depends_on,created_at,updated_at) VALUES('t1','m1',?,'T','OTHER-WORK','PENDING',1,'[]',datetime('now'),datetime('now'))`, f.agent)
		if commented {
			for _, key := range []string{"c1", "c2"} {
				if w := f.send(f.issues.CreateComment, map[string]any{"body": "text", "author_run_id": "a", "operation_key": key}); w.Code >= 300 {
					t.Fatalf("comment: %d %s", w.Code, w.Body)
				}
			}
		}
		if w := f.send(f.issues.UpdateStatus, map[string]any{"status": "IN_PROGRESS", "author_run_id": "a", "operation_key": "k"}); w.Code != http.StatusOK {
			t.Fatalf("status: %d %s", w.Code, w.Body)
		}
		id, task, origin := f.reattached(t)
		if !strings.Contains(task, "OTHER-WORK") {
			t.Fatalf("the brief has no work: %s", task)
		}
		if !commented {
			if origin != "" {
				t.Errorf("work nobody asked for has origin %q", origin)
			}
			continue
		}
		mustExec(t, db, `UPDATE assignments SET status='RUNNING' WHERE id=?`, id)
		// Without its work item the assignment runs here, not in the dispatcher.
		mustExec(t, db, `UPDATE work_items SET domain_id='elsewhere' WHERE domain_id=?`, id)
		f.assignments.runAssignment(t.Context(), id, createAssignmentBody{WorkspaceID: f.ws, CrewID: f.crew, ChatID: "m1", TargetSlug: f.agent, Task: task}, targetAgentInfo{ID: f.agent, Slug: f.agent})
		var status, reason string
		if err := db.QueryRow(`SELECT status,COALESCE(error_message,'') FROM assignments WHERE id=?`, id).Scan(&status, &reason); err != nil {
			t.Fatal(err)
		}
		if status != "FAILED" || !strings.HasPrefix(reason, "an agent wrote into this issue") || !strings.Contains(reason, "A person can start it") {
			t.Errorf("the work is %s: %q", status, reason)
		}
	}
}
