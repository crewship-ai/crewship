package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/chatbridge"
	"github.com/crewship-ai/crewship/internal/pipeline"
	"github.com/crewship-ai/crewship/internal/policy"
)

// handOnFixture lets agents of the page's crew hand work to each other through
// the real doors. Nothing is executed: every agent is busy, so work is queued.
type handOnFixture struct {
	*pageProjectPersonFixture
	assignments *AssignmentHandler
	issues      *InternalIssueHandler
}

func newHandOnFixture(t *testing.T) *handOnFixture {
	t.Helper()
	f := &handOnFixture{pageProjectPersonFixture: newPageProjectPersonFixture(t)}
	db := f.h.db
	lock := chatbridge.NewAgentRunLock()
	lock.TryStart(f.agent)
	for _, agent := range []string{"first", "second"} {
		mustExec(t, db, `INSERT INTO agents(id,workspace_id,crew_id,name,slug,status) VALUES(?,?,?,?,?,'IDLE')`, agent, f.ws, f.crew, agent, agent)
		lock.TryStart(agent)
	}
	f.chat(t, "busy", "first")
	mustExec(t, db, `UPDATE crews SET max_concurrent_agents=1 WHERE id=?`, f.crew)
	mustExec(t, db, `INSERT INTO assignments(id,workspace_id,chat_id,assigned_by_id,assigned_to_id,task,status,created_at) VALUES('busy',?,'busy','first','first','busy','RUNNING',datetime('now'))`, f.ws)
	f.assignments = NewAssignmentHandler(db, nil, nil, "host", newTestLogger())
	f.assignments.SetAgentRunLock(lock)
	t.Cleanup(f.assignments.WaitDispatches)
	f.issues = NewInternalIssueHandler(db, nil, newTestLogger())
	return f
}

func (f *handOnFixture) chat(t *testing.T, id, agent string) {
	t.Helper()
	mustExec(t, f.h.db, `INSERT INTO chats(id,agent_id,workspace_id,mode,status) VALUES(?,?,?,'CHAT','ACTIVE')`, id, agent, f.ws)
}

// as is the fixture with its runs started for another agent.
func (f *handOnFixture) as(agent string) *pageProjectPersonFixture {
	other := *f.pageProjectPersonFixture
	other.agent = agent
	return &other
}

// routineStep starts a step of a routine this person started, on agent first.
func (f *handOnFixture) routineStep(t *testing.T, run, person string) {
	t.Helper()
	f.as("first").step(t, run, "routine-"+run, person)
	f.chat(t, "step-"+run, "first")
}

// assign hands work from this run to the agent with this slug.
func (f *handOnFixture) assign(t *testing.T, run, chat, from, slug string) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	f.assignments.Create(w, httptest.NewRequest(http.MethodPost, "/", jsonBody(map[string]any{"workspace_id": f.ws, "crew_id": f.crew, "chat_id": chat, "actor_agent_id": from, "target_slug": slug, "task": "from " + run, "source_run_id": run})))
	f.assignments.WaitDispatches()
	return w
}

func (f *handOnFixture) origin(t *testing.T, query string, args ...any) (origin string) {
	t.Helper()
	if err := f.h.db.QueryRow(query, args...).Scan(&origin); err != nil {
		t.Fatal(err)
	}
	return origin
}

// work starts the run of the agent that received the work.
func (f *handOnFixture) work(t *testing.T, run, agent, origin string) {
	t.Helper()
	payload := map[string]any{"trigger_type": "ASSIGNMENT", "host_admitted": true, "chat_id": "work-" + run}
	if origin != "" {
		payload["chat_origin_id"] = origin
	}
	f.as(agent).journal(t, run, "run.started", payload)
	f.chat(t, "work-"+run, agent)
}

func (f *handOnFixture) wantPage(t *testing.T, want int) {
	t.Helper()
	read, save := f.call("read", "health", 0), f.call("save", "health", 1)
	if read.Code != want || save.Code != want {
		t.Errorf("read %d, save %d, want %d: %s %s", read.Code, save.Code, want, read.Body, save.Body)
	}
}

// starters are who may start a routine, and what the page's agent then gets. A
// routine nobody started keeps the crew's own authority.
var starters = map[string]int{"insider": 200, "editor": 200, "outsider": 403, "boss": 403, "": 200}

// A person starts a routine, its agent hands the work to a second agent, which
// hands it to the page's agent: that one still reaches only what the person may.
func TestRoutineStarterFollowsTwoHandovers(t *testing.T) {
	for person, want := range starters {
		t.Run("starter "+person, func(t *testing.T) {
			f := newHandOnFixture(t)
			f.routineStep(t, "s1", person)
			if w := f.assign(t, "s1", "step-s1", "first", "second"); w.Code != 201 {
				t.Fatalf("first handover: %d %s", w.Code, w.Body)
			}
			origin := f.origin(t, `SELECT COALESCE(chat_origin_id,'') FROM assignments WHERE task='from s1'`)
			if (origin != "") != (person != "") {
				t.Fatalf("first handover has origin %q", origin)
			}
			f.work(t, "r2", "second", origin)
			if w := f.assign(t, "r2", "work-r2", "second", "lead-pages"); w.Code != 201 {
				t.Fatalf("second handover: %d %s", w.Code, w.Body)
			}
			if next := f.origin(t, `SELECT COALESCE(chat_origin_id,'') FROM assignments WHERE task='from r2'`); next != origin {
				t.Fatalf("second handover has origin %q, want %q", next, origin)
			}
			f.work(t, "r3", f.agent, origin)
			f.wantPage(t, want)
			if person != "" {
				if n := f.audited(t, person, "write"); (n == 1) != (want == 200) {
					t.Errorf("recorded %d writes for %s", n, person)
				}
			}
		})
	}
}

// The same through an issue or a comment the step writes: an agent woken by it
// works for the person who started the routine.
func TestRoutineStarterFollowsIssueAndComment(t *testing.T) {
	for person, want := range starters {
		for _, through := range []string{"issue", "comment", "status comment"} {
			t.Run(through+", starter "+person, func(t *testing.T) {
				f := newHandOnFixture(t)
				f.routineStep(t, "s1", person)
				body := map[string]any{"workspace_id": f.ws, "author_run_id": "s1"}
				w := httptest.NewRecorder()
				query := `SELECT COALESCE(chat_origin_id,'') FROM mission_comments WHERE body='Please help'`
				if through == "issue" {
					body["crew_id"], body["title"], body["author_agent_id"] = f.crew, "Please help", "first"
					f.issues.Create(w, httptest.NewRequest("POST", "/", jsonBody(body)))
					query = `SELECT COALESCE(chat_origin_id,'') FROM missions WHERE title='Please help'`
				} else {
					seedIssue(t, f.h.db, f.ws, f.crew, "first", "PG-1", "TODO")
					body["agent_id"] = "first"
					if through == "comment" {
						body["body"] = "Please help"
						r := httptest.NewRequest("POST", "/", jsonBody(body))
						r.SetPathValue("identifier", "PG-1")
						f.issues.CreateComment(w, r)
					} else {
						body["comment"] = "Please help"
						r := httptest.NewRequest("PATCH", "/", jsonBody(body))
						r.SetPathValue("identifier", "PG-1")
						f.issues.UpdateStatus(w, r)
					}
				}
				if w.Code/100 != 2 {
					t.Fatalf("write: %d %s", w.Code, w.Body)
				}
				origin := f.origin(t, query)
				if (origin != "") != (person != "") {
					t.Fatalf("origin %q", origin)
				}
				f.work(t, "r2", f.agent, origin)
				f.wantPage(t, want)
			})
		}
	}
}

// Once the person cannot be confirmed, work already handed on opens nothing
// and no more can be handed on.
func TestRoutineStarterRevokedEndsHandedOnWork(t *testing.T) {
	for name, change := range map[string]string{
		"access revoked": `UPDATE users SET access_revoked_at='2999-01-01T00:00:00.000000000Z' WHERE id='insider'`,
		"suspended":      `UPDATE users SET suspended_at='2026-12-22T00:00:00Z' WHERE id='insider'`,
		"left":           `DELETE FROM workspace_members WHERE user_id='insider'`,
	} {
		t.Run(name, func(t *testing.T) {
			f := newHandOnFixture(t)
			f.routineStep(t, "s1", "insider")
			if w := f.assign(t, "s1", "step-s1", "first", "lead-pages"); w.Code != 201 {
				t.Fatalf("handover: %d %s", w.Code, w.Body)
			}
			f.work(t, "r2", f.agent, f.origin(t, `SELECT COALESCE(chat_origin_id,'') FROM assignments WHERE task='from s1'`))
			f.wantPage(t, 200)
			mustExec(t, f.h.db, change)
			f.wantPage(t, 403)
			if w := f.assign(t, "s1", "step-s1", "first", "second"); w.Code != 403 {
				t.Errorf("handed on more: %d %s", w.Code, w.Body)
			}
		})
	}
}

// A routine's own assignment step, with no agent in between, also hands on the
// person who started the routine.
func TestRoutineAssignmentStepKeepsItsStarter(t *testing.T) {
	f := newHandOnFixture(t)
	host := NewInternalHandler(f.h.db, "host", newTestLogger())
	mux := http.NewServeMux()
	mux.Handle("POST /api/v1/internal/assignments", host.requireInternal(withHostChatOrigin(http.HandlerFunc(f.assignments.Create))))
	server := httptest.NewServer(mux)
	defer server.Close()
	f.chat(t, "target", "first")
	actions := newCrewshipActions(server.URL, "host", policy.NewResolver(f.h.db), f.h.db, newTestLogger())
	for person := range starters {
		task := "for " + person
		_, err := actions.Do(t.Context(), pipeline.CrewshipRequest{Verb: "assignment.create", WorkspaceID: f.ws, CrewID: f.crew, AgentID: "first", RunID: "run-" + person, StepID: "assign", StartedByUserID: person,
			Args: map[string]any{"target_slug": "second", "task": task, "chat_id": "target"}})
		f.assignments.WaitDispatches()
		if err != nil {
			t.Fatalf("%s: %v", task, err)
		}
		got := f.origin(t, `SELECT COALESCE(json_extract(o.human_authority,'$.user_id'),'') FROM assignments a LEFT JOIN execution_origins o ON o.id=a.chat_origin_id WHERE a.task=?`, task)
		if got != person {
			t.Errorf("%s: handed on for %q", task, got)
		}
	}
}

// "Run now" fires the schedule as saved: inputs sent with the request are not
// read. Whoever calls the run API and merely claims a schedule sends inputs of
// their own, so that run is their own start.
func TestRunNowUsesStoredInputsAndAClaimedScheduleIsAnOwnStart(t *testing.T) {
	f := newChatIssueFixture(t)
	store := pipeline.NewStore(f.h.db)
	now := time.Now()
	recipe, err := store.Save(t.Context(), pipeline.SaveInput{WorkspaceID: f.workspace, Slug: "stored-inputs", Name: "Stored inputs", DefinitionJSON: `{"name":"Stored inputs","inputs":[{"name":"topic","type":"string"}],"steps":[{"id":"say","type":"agent_run","agent_slug":"lead","prompt":"About {{ inputs.topic }}"}]}`, Author: pipeline.AuthorMeta{CrewID: f.crew, AgentID: f.agent, Via: pipeline.AuthoredViaAgent}, SourceRunID: f.run, SourceAgentID: f.agent, LastTestRunAt: &now, LastTestRunPassed: true})
	if err != nil {
		t.Fatal(err)
	}
	schedules := pipeline.NewScheduleStore(f.h.db)
	schedule, err := schedules.Save(t.Context(), pipeline.SaveScheduleInput{WorkspaceID: f.workspace, Name: "Daily", TargetPipelineID: recipe.ID, CronExpr: "0 7 * * *", Timezone: "UTC", Enabled: true, Inputs: map[string]any{"topic": "stored"}})
	if err != nil {
		t.Fatal(err)
	}
	runner := &recordingRunner{output: "done"}
	h := NewPipelineHandler(f.h.db, newTestLogger(), runner, nil)
	h.SetRunStore(pipeline.NewRunStore(f.h.db))
	h.SetScheduleStore(schedules)
	send := func(name string, handler http.HandlerFunc, key, value string, body map[string]any) {
		t.Helper()
		raw, _ := json.Marshal(body)
		r := withWorkspaceUser(httptest.NewRequest("POST", "/", strings.NewReader(string(raw))), f.user, f.workspace, "OWNER")
		r.SetPathValue(key, value)
		w := httptest.NewRecorder()
		handler(w, r)
		if w.Code != 200 {
			t.Fatalf("%s: %d %s", name, w.Code, w.Body)
		}
	}
	send("run now", h.RunSchedule, "scheduleId", schedule.ID, map[string]any{"inputs": map[string]any{"topic": "mine"}})
	if !strings.Contains(runner.last.Prompt, "stored") || strings.Contains(runner.last.Prompt, "mine") {
		t.Errorf("run now used inputs of the request: %q", runner.last.Prompt)
	}
	if runner.last.StartedByUserID != "" {
		t.Errorf("run now is the start of %q", runner.last.StartedByUserID)
	}
	send("claimed schedule", h.Run, "slug", "stored-inputs", map[string]any{"inputs": map[string]any{"topic": "mine"}, "triggered_via": "schedule", "triggered_by_id": schedule.ID})
	if !strings.Contains(runner.last.Prompt, "mine") || runner.last.StartedByUserID != f.user {
		t.Errorf("claimed schedule: prompt %q, started by %q", runner.last.Prompt, runner.last.StartedByUserID)
	}
}
