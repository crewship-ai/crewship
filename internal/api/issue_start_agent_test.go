package api

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/backup"
	"github.com/crewship-ai/crewship/internal/runauthority"
)

type startRecorder struct {
	MissionStarter
	mu  sync.Mutex
	ids []string
}

func (s *startRecorder) StartMission(_ context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ids = append(s.ids, id)
	return nil
}

func (s *startRecorder) woken() int {
	time.Sleep(20 * time.Millisecond) // the engine is woken in the background
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.ids)
}

type startFixture struct {
	chatIssueFixture
	engine *startRecorder
	issue  string // mission id of ENG-1, assigned to agent-worker
}

func newStartFixture(t *testing.T) startFixture {
	t.Helper()
	f := startFixture{chatIssueFixture: newChatIssueFixture(t), engine: &startRecorder{}}
	f.h.SetMissionStarter(f.engine)
	// A model whose login the server cannot judge: the verdict is "unknown".
	execOrFatal(t, f.h.db, `UPDATE agents SET cli_adapter='', llm_provider='', llm_model=''`)
	f.issue = f.addIssue(t, "ENG-1", "agent-worker")
	return f
}

func (f startFixture) addIssue(t *testing.T, ident, delegate string) string {
	t.Helper()
	seedIssue(t, f.h.db, f.workspace, f.crew, f.agent, ident, "BACKLOG")
	execOrFatal(t, f.h.db, `UPDATE missions SET assignee_type='agent', assignee_id=?, delegate_agent_id=? WHERE identifier=?`, delegate, delegate, ident)
	return f.text(t, `SELECT id FROM missions WHERE identifier=?`, ident)
}

func (f startFixture) text(t *testing.T, query string, args ...any) (out string) {
	t.Helper()
	if err := f.h.db.QueryRow(query, args...).Scan(&out); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return
}

func (f startFixture) start(t *testing.T, ident, key string) (int, string) {
	t.Helper()
	return f.startAs(t, ident, key, f.run)
}

func (f startFixture) startAs(t *testing.T, ident, key, run string) (int, string) {
	t.Helper()
	rr := chatIssueCall(t, f.h.StartWork, "POST", ident, map[string]any{"workspace_id": f.workspace, "agent_id": f.agent, "author_run_id": run, "operation_key": key})
	return rr.Code, rr.Body.String()
}

// refused asserts that the start said no with the words and changed nothing.
func (f startFixture) refused(t *testing.T, ident, key, words string) {
	t.Helper()
	before := f.text(t, `SELECT status||COALESCE(chat_origin_id,'') FROM missions WHERE identifier=?`, ident)
	rounds := f.text(t, `SELECT COUNT(*) FROM issue_executions`)
	woken := f.engine.woken()
	code, body := f.start(t, ident, key)
	if code < 400 || code >= 500 || !strings.Contains(body, words) {
		t.Errorf("start = %d %s, want a refusal with %q", code, body, words)
	}
	if after := f.text(t, `SELECT status||COALESCE(chat_origin_id,'') FROM missions WHERE identifier=?`, ident); after != before {
		t.Errorf("a refused start changed the issue: %q -> %q", before, after)
	}
	if after := f.text(t, `SELECT COUNT(*) FROM issue_executions`); after != rounds || f.engine.woken() != woken {
		t.Error("a refused start created work")
	}
}

func TestAgentStartIssue_StartsTheAssigneeForTheRequester(t *testing.T) {
	f := newStartFixture(t)
	code, body := f.start(t, "ENG-1", "go")
	if code != http.StatusOK || !strings.Contains(body, "IN_PROGRESS") {
		t.Fatalf("start = %d %s", code, body)
	}
	if got := f.text(t, `SELECT status FROM missions WHERE id=?`, f.issue); got != "IN_PROGRESS" {
		t.Errorf("status = %q", got)
	}
	if got := f.text(t, `SELECT assigned_agent_id||' '||status FROM mission_tasks WHERE mission_id=?`, f.issue); got != "agent-worker PENDING" {
		t.Errorf("task = %q, want one for the assignee", got)
	}
	if got := f.text(t, `SELECT delegation_depth||' '||delegated_by_agent_id||' '||delegated_chat_id||' '||stage FROM issue_executions WHERE mission_id=?`, f.issue); got != "1 "+f.agent+" "+f.chat+" working" {
		t.Errorf("round = %q", got)
	}
	if got := f.text(t, `SELECT json_extract(o.human_authority,'$.user_id') FROM missions m JOIN execution_origins o ON o.id=m.chat_origin_id WHERE m.id=?`, f.issue); got != f.user {
		t.Errorf("the work acts for %q, want the requester %q", got, f.user)
	}
	if got := f.text(t, `SELECT actor_type||' '||details FROM mission_activity WHERE mission_id=? AND action='status_changed'`, f.issue); got != "agent BACKLOG → IN_PROGRESS" {
		t.Errorf("activity = %q", got)
	}
	// A retry is the same start; another key finds the work running.
	if code, body := f.start(t, "ENG-1", "go"); code != http.StatusOK || !strings.Contains(body, `"replayed":true`) {
		t.Errorf("retry = %d %s", code, body)
	}
	f.refused(t, "ENG-1", "again", "already running")
	if n := f.engine.woken(); n != 1 {
		t.Errorf("engine woken %d times, want 1", n)
	}
}

func TestAgentStartIssue_RefusalsLeaveTheIssueAlone(t *testing.T) {
	for name, c := range map[string]struct{ setup, words string }{
		"no assignee":    {`UPDATE missions SET assignee_id=NULL, assignee_type=NULL, delegate_agent_id=NULL WHERE identifier='ENG-1'`, "not assigned to an agent"},
		"own issue":      {`UPDATE missions SET delegate_agent_id=lead_agent_id WHERE identifier='ENG-1'`, "assigned to you"},
		"closed":         {`UPDATE missions SET status='DONE' WHERE identifier='ENG-1'`, "is DONE"},
		"held by person": {`UPDATE issue_work SET mode='human' WHERE mission_id=(SELECT id FROM missions WHERE identifier='ENG-1')`, "person works on"},
		"held agent":     {`UPDATE agents SET status='PENDING_REVIEW' WHERE id='agent-worker'`, "PENDING_REVIEW"},
		"switched off":   {`INSERT INTO app_settings(key,value) VALUES('delegation.max_depth','0')`, "switched off"},
		"no login":       {`UPDATE agents SET cli_adapter='CLAUDE_CODE', llm_provider='ANTHROPIC', llm_model='claude-haiku-4-5' WHERE id='agent-worker'`, "no working login"},
		"no rights":      {`UPDATE workspace_members SET role='VIEWER'`, "requester"},
		"other crew":     {`UPDATE agents SET crew_id=(SELECT id FROM crews WHERE id<>agents.crew_id) WHERE id='agent-worker'`, "not connected"},
		"own subject":    {`INSERT INTO assignments(id,workspace_id,chat_id,assigned_by_id,assigned_to_id,task,status,mission_id,issue_execution_id) SELECT 'rev',workspace_id,'operation-chat',lead_agent_id,lead_agent_id,'t','RUNNING',id,'x0' FROM missions WHERE identifier='ENG-1'`, "working on ENG-1 yourself"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newStartFixture(t)
			switch name {
			case "other crew":
				seedSiblingCrewBIssue(t, f.h.db, f.workspace, "BACKLOG")
			case "own subject":
				execOrFatal(t, f.h.db, `INSERT INTO issue_executions(id,mission_id,work_revision,brief_revision,stage,reviewer_agent_id,created_at,updated_at) VALUES('x0',?,0,0,'changes_requested',?,'2026-01-01T00:00:00Z','2026-01-01T00:00:00Z')`, f.issue, f.agent)
			}
			execOrFatal(t, f.h.db, c.setup)
			f.refused(t, "ENG-1", "k", c.words)
		})
	}
	t.Run("blocked", func(t *testing.T) {
		f := newStartFixture(t)
		blocker := f.addIssue(t, "ENG-2", "agent-worker")
		execOrFatal(t, f.h.db, `INSERT INTO mission_relations(id,source_id,target_id,relation_type) VALUES('rel',?,?,'blocks')`, blocker, f.issue)
		f.refused(t, "ENG-1", "k", "waits for ENG-2")
		execOrFatal(t, f.h.db, `UPDATE missions SET status='DONE' WHERE identifier='ENG-2'`)
		if code, body := f.start(t, "ENG-1", "k2"); code != http.StatusOK {
			t.Errorf("unblocked start = %d %s", code, body)
		}
	})
}

// Issues must not be a way around the caps of a direct delegation.
func TestSecAgentStartIssue_KeepsTheDelegationCaps(t *testing.T) {
	t.Run("fan-out", func(t *testing.T) {
		f := newStartFixture(t)
		execOrFatal(t, f.h.db, `INSERT INTO app_settings(key,value) VALUES('delegation.max_fanout','1')`)
		f.addIssue(t, "ENG-2", "agent-worker")
		if code, body := f.start(t, "ENG-1", "one"); code != http.StatusOK {
			t.Fatalf("first start = %d %s", code, body)
		}
		f.refused(t, "ENG-2", "two", "delegation refused")
		// The same number bounds a direct delegation from the same chat.
		if _, _, err := enforceDelegationCaps(t.Context(), f.h.db, agentCaller(f.agent), f.workspace, f.chat); err == nil {
			t.Error("a direct delegation does not count the started issue")
		}
	})
	t.Run("depth", func(t *testing.T) {
		f := newStartFixture(t)
		// The caller itself works on an issue that was handed over at depth 2.
		parent := f.addIssue(t, "ENG-2", f.agent)
		execOrFatal(t, f.h.db, `INSERT INTO issue_executions(id,mission_id,work_revision,brief_revision,stage,reviewer_agent_id,created_at,updated_at,delegation_depth,delegated_by_agent_id) VALUES('x2',?,0,0,'working',?,'2026-01-01T00:00:00Z','2026-01-01T00:00:00Z',2,'agent-worker')`, parent, f.agent)
		execOrFatal(t, f.h.db, `INSERT INTO assignments(id,workspace_id,chat_id,assigned_by_id,assigned_to_id,task,status,mission_id,depth) VALUES('deep',?,?,'agent-worker',?,'t','RUNNING',?,0)`, f.workspace, f.chat, f.agent, parent)
		f.refused(t, "ENG-1", "k", "delegation refused")
	})
}

func TestSecAgentStartIssue_StopByAPersonHolds(t *testing.T) {
	stopAndReopen := func(t *testing.T, f startFixture) {
		t.Helper()
		if code, body := f.start(t, "ENG-1", "first"); code != http.StatusOK {
			t.Fatalf("start = %d %s", code, body)
		}
		issues := NewIssueHandler(f.h.db, nil, nil, newTestLogger())
		req := withWorkspaceUser(httptest.NewRequest("POST", "/x", nil), f.user, f.workspace, "OWNER")
		req.SetPathValue("crewId", f.crew)
		req.SetPathValue("identifier", "ENG-1")
		rr := httptest.NewRecorder()
		issues.Stop(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("stop = %d %s", rr.Code, rr.Body)
		}
		if got := f.text(t, `SELECT actor_type||' '||details FROM mission_activity WHERE mission_id=? ORDER BY seq DESC LIMIT 1`, f.issue); got != "user IN_PROGRESS → CANCELLED" {
			t.Fatalf("the stop is not in the history: %q", got)
		}
		chatIssueJSON(t, chatIssueCall(t, f.h.UpdateStatus, "PATCH", "ENG-1", map[string]any{"workspace_id": f.workspace, "agent_id": f.agent, "author_run_id": f.run, "operation_key": "reopen", "status": "TODO"}), 200)
	}
	t.Run("the same run may not start it again", func(t *testing.T) {
		f := newStartFixture(t)
		stopAndReopen(t, f)
		f.refused(t, "ENG-1", "second", "A person stopped the work on ENG-1")
	})
	t.Run("a new message of a person may", func(t *testing.T) {
		f := newStartFixture(t)
		stopAndReopen(t, f)
		execOrFatal(t, f.h.db, `UPDATE mission_activity SET created_at='2026-01-01T00:00:00Z'`)
		if code, body := f.start(t, "ENG-1", "second"); code != http.StatusOK {
			t.Errorf("start = %d %s", code, body)
		}
	})
}

// agentStatus changes the status the way update_issue does.
func (f startFixture) agentStatus(t *testing.T, key string, statuses ...string) {
	t.Helper()
	for i, status := range statuses {
		chatIssueJSON(t, chatIssueCall(t, f.h.UpdateStatus, "PATCH", "ENG-1", map[string]any{"workspace_id": f.workspace, "agent_id": f.agent, "author_run_id": f.run, "operation_key": fmt.Sprint(key, i), "status": status}), 200)
	}
}

func (f startFixture) asPerson(t *testing.T, handle func(*IssueHandler) http.HandlerFunc, body any) {
	t.Helper()
	req := withWorkspaceUser(httptest.NewRequest("POST", "/x", jsonBody(body)), f.user, f.workspace, "OWNER")
	req.SetPathValue("crewId", f.crew)
	req.SetPathValue("identifier", "ENG-1")
	rr := httptest.NewRecorder()
	handle(NewIssueHandler(f.h.db, nil, nil, newTestLogger()))(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("person: %d %s", rr.Code, rr.Body)
	}
}

func personStop(h *IssueHandler) http.HandlerFunc  { return h.Stop }
func personStart(h *IssueHandler) http.HandlerFunc { return h.Start }
func personBulk(h *IssueHandler) http.HandlerFunc  { return h.BulkUpdate }

// An agent cannot wash a person's stop away by cancelling the issue itself.
func TestSecAgentStartIssue_StopOutlivesAgentStatusChanges(t *testing.T) {
	bulk := func(f startFixture, status string) map[string]any {
		return map[string]any{"ids": []string{f.issue}, "updates": map[string]any{"status": status}}
	}
	for name, path := range map[string][]string{
		"todo":                {"TODO", "CANCELLED", "TODO"},
		"backlog":             {"BACKLOG", "CANCELLED", "BACKLOG"},
		"twice, mixed":        {"TODO", "CANCELLED", "BACKLOG", "CANCELLED", "TODO"},
		"only reopened by it": {"BACKLOG", "TODO"},
	} {
		for how, stop := range map[string]func(t *testing.T, f startFixture){
			"stop": func(t *testing.T, f startFixture) { f.asPerson(t, personStop, nil) },
			"bulk": func(t *testing.T, f startFixture) { f.asPerson(t, personBulk, bulk(f, "CANCELLED")) },
			"mission": func(t *testing.T, f startFixture) {
				f.asPerson(t, func(h *IssueHandler) http.HandlerFunc {
					return func(w http.ResponseWriter, r *http.Request) {
						r.SetPathValue("missionId", f.issue)
						NewMissionHandler(h.db, nil, nil, h.logger).Update(w, r)
					}
				}, map[string]any{"status": "CANCELLED"})
			},
		} {
			t.Run(name+"/"+how, func(t *testing.T) {
				f := newStartFixture(t)
				if code, body := f.start(t, "ENG-1", "first"); code != http.StatusOK {
					t.Fatalf("start = %d %s", code, body)
				}
				stop(t, f)
				execOrFatal(t, f.h.db, `UPDATE issue_executions SET stage='superseded'`)
				f.agentStatus(t, "wash", path...)
				f.refused(t, "ENG-1", "second", "A person stopped the work on ENG-1")
				// A message written after the stop still lifts it.
				execOrFatal(t, f.h.db, `UPDATE mission_activity SET created_at='2026-01-01T00:00:00Z'`)
				execOrFatal(t, f.h.db, `UPDATE issue_executions SET created_at='2025-12-31T00:00:00Z'`)
				if code, body := f.start(t, "ENG-1", "third"); code != http.StatusOK {
					t.Errorf("start after a new message = %d %s", code, body)
				}
			})
		}
	}
}

// Once the person moved on, an old stop refuses nothing.
func TestAgentStartIssue_APersonLiftsTheirOwnStop(t *testing.T) {
	for name, lift := range map[string]func(t *testing.T, f startFixture){
		"reopened it": func(t *testing.T, f startFixture) {
			f.asPerson(t, personBulk, map[string]any{"ids": []string{f.issue}, "updates": map[string]any{"status": "TODO"}})
		},
		"started it": func(t *testing.T, f startFixture) {
			f.agentStatus(t, "reopen", "TODO")
			execOrFatal(t, f.h.db, `UPDATE mission_activity SET created_at=strftime('%Y-%m-%dT%H:%M:%SZ','now','-5 seconds')`)
			f.asPerson(t, personStart, nil)
			execOrFatal(t, f.h.db, `UPDATE issue_executions SET stage='accepted'`)
			execOrFatal(t, f.h.db, `UPDATE missions SET status='TODO' WHERE id=?`, f.issue)
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newStartFixture(t)
			f.asPerson(t, personStart, nil)
			execOrFatal(t, f.h.db, `UPDATE issue_executions SET created_at='2026-01-01T00:00:00Z'`)
			f.asPerson(t, personStop, nil)
			execOrFatal(t, f.h.db, `UPDATE issue_executions SET stage='superseded'`)
			lift(t, f)
			if code, body := f.start(t, "ENG-1", "k"); code != http.StatusOK {
				t.Errorf("start = %d %s", code, body)
			}
		})
	}
}

// A guest cannot lift a stop, and a stop stays when its author becomes a guest.
func TestSecAgentStartIssue_AGuestDoesNotLiftAStop(t *testing.T) {
	f := newStartFixture(t)
	execOrFatal(t, f.h.db, `INSERT INTO users(id,email,full_name) VALUES('guest','guest@example.test','Guest')`)
	execOrFatal(t, f.h.db, `INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('wm-guest',?,'guest','MEMBER')`, f.workspace)
	moved := func(actorType, actor, from, to string) {
		t.Helper()
		tx, err := f.h.db.BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback() //nolint:errcheck
		if _, err := persistIssueActivityTx(t.Context(), tx, issueEvent{MissionID: f.issue, ActorType: actorType, ActorID: actor, Action: actionStatusChanged, Details: from + " → " + to, From: from, To: to}); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	moved("user", "guest", "BACKLOG", "CANCELLED")
	execOrFatal(t, f.h.db, `UPDATE workspace_members SET access_mode='restricted' WHERE id='wm-guest'`)
	moved("agent", f.agent, "CANCELLED", "TODO")
	f.refused(t, "ENG-1", "stopped by one who is a guest now", "A person stopped the work on ENG-1")
	moved("user", "guest", "TODO", "BACKLOG")
	f.refused(t, "ENG-1", "moved by a guest", "A person stopped the work on ENG-1")
	moved("user", f.user, "BACKLOG", "TODO")
	if code, body := f.start(t, "ENG-1", "moved by a member"); code != http.StatusOK {
		t.Errorf("start = %d %s", code, body)
	}
}

// A backup keeps who handed a round over. Without it an agent's round looks
// like a person's own start after a restore and lifts the stop.
func TestSecAgentStartIssue_StopAndDepthSurviveARestore(t *testing.T) {
	f := newStartFixture(t)
	if code, body := f.start(t, "ENG-1", "first"); code != http.StatusOK {
		t.Fatalf("start = %d %s", code, body)
	}
	f.asPerson(t, personStop, nil)
	f.agentStatus(t, "reopen", "TODO")
	// The agent's round of a later message, two levels down.
	execOrFatal(t, f.h.db, `INSERT INTO assignments(id,workspace_id,chat_id,assigned_by_id,assigned_to_id,task,status) VALUES('handing',?,?,?,?,'t','COMPLETED')`, f.workspace, f.chat, f.agent, f.agent)
	execOrFatal(t, f.h.db, `UPDATE issue_executions SET stage='accepted',created_at='2999-01-01T00:00:00Z',delegation_depth=2,delegated_parent_id='handing'`)
	for name, fork := range map[string]bool{"in place": false, "as a new workspace": true} {
		t.Run(name, func(t *testing.T) {
			dump, err := backup.DumpWorkspace(t.Context(), f.h.db, f.workspace)
			if err != nil {
				t.Fatal(err)
			}
			target := setupTestDB(t)
			if fork {
				if err := backup.RemapIDs(t.Context(), target, dump); err != nil {
					t.Fatal(err)
				}
			}
			if err := backup.RestoreDump(t.Context(), target, dump); err != nil {
				t.Fatal(err)
			}
			in := &issueWorkStart{}
			var depth int
			var agent, chat, parent bool
			if err := target.QueryRow(`SELECT m.id,m.workspace_id,x.delegation_depth,
				EXISTS(SELECT 1 FROM agents WHERE id=x.delegated_by_agent_id AND workspace_id=m.workspace_id),
				EXISTS(SELECT 1 FROM chats WHERE id=x.delegated_chat_id AND workspace_id=m.workspace_id),
				EXISTS(SELECT 1 FROM assignments WHERE id=x.delegated_parent_id AND workspace_id=m.workspace_id)
				FROM issue_executions x JOIN missions m ON m.id=x.mission_id WHERE m.identifier='ENG-1'`).Scan(&in.MissionID, &in.WorkspaceID, &depth, &agent, &chat, &parent); err != nil {
				t.Fatal(err)
			}
			if fork == (in.MissionID == f.issue) {
				t.Fatalf("issue id %s, source %s", in.MissionID, f.issue)
			}
			if depth != 2 || !agent || !chat || !parent {
				t.Errorf("round: depth %d, agent %v, chat %v, parent %v; want 2 and links to the restored rows", depth, agent, chat, parent)
			}
			tx, err := target.BeginTx(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback() //nolint:errcheck
			if stopped, err := stoppedByPerson(t.Context(), tx, in, "a later run", false); err != nil || !stopped {
				t.Errorf("stopped = %v, %v; the stop is gone after the restore", stopped, err)
			}
		})
	}
}

// What a guest wrote is never the correction an agent hands over.
func TestSecAgentStartIssue_AGuestsCommentIsNotTheCorrection(t *testing.T) {
	f := newStartFixture(t)
	execOrFatal(t, f.h.db, `INSERT INTO users(id,email,full_name) VALUES('guest','guest@example.test','Guest')`)
	execOrFatal(t, f.h.db, `INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('wm-guest',?,'guest','MEMBER')`, f.workspace)
	execOrFatal(t, f.h.db, `INSERT INTO mission_tasks(id,mission_id,title,status,task_order,depends_on,created_at,updated_at) VALUES('done',?,'Done','COMPLETED',1,'[]','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z')`, f.issue)
	say := func(user, text, at string) {
		tx, err := f.h.db.BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback() //nolint:errcheck
		origin, err := runauthority.CaptureWebOrigin(t.Context(), tx, "web_issue", f.issue, user, f.workspace)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(`INSERT INTO mission_comments(id,mission_id,author_type,author_id,body,created_at,updated_at,chat_origin_id) VALUES(?,?,'user',?,?,?,?,?)`, user+at, f.issue, user, text, at, at, origin.ID); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	say(f.user, "OWNERTEXT", "2026-01-02T00:00:00Z")
	say("guest", "GUESTTEXT", "2026-01-03T00:00:00Z")
	execOrFatal(t, f.h.db, `UPDATE workspace_members SET access_mode='restricted' WHERE id='wm-guest'`)
	if code, body := f.start(t, "ENG-1", "k"); code != http.StatusOK {
		t.Fatalf("start = %d %s", code, body)
	}
	if got := f.text(t, `SELECT COALESCE(description,'') FROM mission_tasks WHERE mission_id=? AND id<>'done'`, f.issue); !strings.Contains(got, "OWNERTEXT") || strings.Contains(got, "GUESTTEXT") {
		t.Errorf("corrective task = %q", got)
	}
}

// A status change alone must not show work that nobody does.
func TestInternalIssueUpdate_InProgressOfAnotherAgentNeedsAStart(t *testing.T) {
	f := newStartFixture(t)
	set := func(key string, extra map[string]any) (int, string) {
		body := map[string]any{"workspace_id": f.workspace, "agent_id": f.agent, "author_run_id": f.run, "operation_key": key, "status": "IN_PROGRESS"}
		for k, v := range extra {
			body[k] = v
		}
		rr := chatIssueCall(t, f.h.UpdateStatus, "PATCH", "ENG-1", body)
		return rr.Code, rr.Body.String()
	}
	if code, body := set("a", nil); code != http.StatusConflict || !strings.Contains(body, "start_issue") {
		t.Errorf("idle hand-over = %d %s, want 409 naming start_issue", code, body)
	}
	if got := f.text(t, `SELECT status FROM missions WHERE id=?`, f.issue); got != "BACKLOG" {
		t.Errorf("status = %q, want it unchanged", got)
	}
	// Its own issue, also when it takes it over in the same call.
	if code, body := set("b", map[string]any{"assignee_id": f.agent, "assignee_type": "agent"}); code != http.StatusOK {
		t.Errorf("own issue = %d %s", code, body)
	}
}
