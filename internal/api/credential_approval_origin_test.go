package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/database"
	"github.com/crewship-ai/crewship/internal/keeper"
	"github.com/crewship-ai/crewship/internal/pipeline"
	"github.com/crewship-ai/crewship/internal/triggerauthor"
)

// proveOrigin records what the server proves when a run asks for a credential.
func proveOrigin(t *testing.T, db *sql.DB, source, requestID, workspaceID, agentID string, o credentialOrigin) {
	t.Helper()
	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := storeCredentialRequestOrigin(t.Context(), tx, source, requestID, workspaceID, agentID, o); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

// proveOwnerAsked is proveOrigin for a run that the agent's own creator started.
// An agent nobody created was asked by the first user of the workspace.
func proveOwnerAsked(t *testing.T, db *sql.DB, source, requestID, workspaceID, agentID string) {
	t.Helper()
	var user string
	if err := db.QueryRow(`SELECT COALESCE(a.created_by_user_id, (SELECT user_id FROM workspace_members WHERE workspace_id = a.workspace_id ORDER BY rowid LIMIT 1))
		FROM agents a WHERE a.id = ?`, agentID).Scan(&user); err != nil {
		t.Fatal(err)
	}
	proveOrigin(t, db, source, requestID, workspaceID, agentID, startedByPerson(user))
}

func startedByPerson(user string) credentialOrigin {
	return credentialOrigin{state: requesterPerson, userID: user}
}

type approvalWorld struct {
	db          *sql.DB
	h           *QueryHandler
	k           *KeeperHandler
	o           *ApprovalOwnerHandler
	owner, ws   string
	crew, agent string
	n           int
}

// newApprovalWorld has an agent nobody is recorded as having created and one
// person for each part somebody can have in a request.
func newApprovalWorld(t *testing.T) *approvalWorld {
	t.Helper()
	return newApprovalWorldIn(t, setupTestDB(t))
}

func newApprovalWorldIn(t *testing.T, db *sql.DB) *approvalWorld {
	t.Helper()
	ensureEncryptionKey(t)
	w := &approvalWorld{db: db, owner: seedTestUser(t, db)}
	w.ws = seedTestWorkspace(t, db, w.owner)
	w.crew = seedCrewRow(t, db, "ao-crew", w.ws, "Crew", "ao-crew")
	w.agent = seedAgentRow(t, db, "ao-agent", w.ws, w.crew, "Agent", "ao-agent", "AGENT")
	for _, p := range []struct{ id, role string }{
		{"asker", "ADMIN"}, {"answers", "ADMIN"}, {"founder", "ADMIN"}, {"editor", "ADMIN"},
		{"other", "ADMIN"}, {"manager", "MANAGER"}, {"member", "MEMBER"}, {"setter", "ADMIN"},
	} {
		execOrFatal(t, db, `INSERT INTO users(id,email,full_name) VALUES(?,?,?)`, p.id, p.id+"@example.test", p.id)
		execOrFatal(t, db, `INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES(?,?,?,?)`, "m-"+p.id, w.ws, p.id, p.role)
	}
	w.h = NewQueryHandler(db, nil, nil, "", newTestLogger())
	w.k = newKeeperHandler(t, db)
	w.o = NewApprovalOwnerHandler(db, noopEmitter{}, newTestLogger())
	return w
}

// ask makes one waiting request for a critical credential.
func (w *approvalWorld) ask(t *testing.T, source string, o credentialOrigin) string {
	t.Helper()
	w.n++
	cred, id := fmt.Sprintf("ao-cred-%d", w.n), fmt.Sprintf("ao-req-%d", w.n)
	status := "PENDING_APPROVAL"
	if source == originKeeper {
		status = "ACTIVE"
	}
	execOrFatal(t, w.db, `INSERT INTO credentials (id,workspace_id,name,encrypted_value,type,provider,scope,security_level,status,created_by)
		VALUES(?,?,?,'v1:aW52YWxpZA==','SECRET','NONE','WORKSPACE',?,?,?)`, cred, w.ws, cred, int(keeper.SecurityLevelL4), status, w.owner)
	if source == originKeeper {
		execOrFatal(t, w.db, `INSERT INTO keeper_requests(id,request_type,requesting_agent_id,requesting_crew_id,credential_id,intent,decision)
			VALUES(?,'access',?,?,?,'migrate','ESCALATE')`, id, w.agent, w.crew, cred)
	} else {
		execOrFatal(t, w.db, `INSERT INTO escalations(id,workspace_id,crew_id,chat_id,from_agent_id,reason,type,credential_id,status,created_at)
			VALUES(?,?,?,'ao-chat',?,'need a key','CREDENTIAL',?,'PENDING',datetime('now'))`, id, w.ws, w.crew, w.agent, cred)
	}
	proveOrigin(t, w.db, source, id, w.ws, w.agent, o)
	return id
}

// decide approves (or rejects) as a person with the given role.
func (w *approvalWorld) decide(t *testing.T, source, id, user, role string, approve bool) *httptest.ResponseRecorder {
	t.Helper()
	rr := httptest.NewRecorder()
	if source == originKeeper {
		decision := "DENY"
		if approve {
			decision = "ALLOW"
		}
		w.k.HandleResolve(rr, resolveReq(t, w.ws, role, user, id, map[string]any{"decision": decision}))
		return rr
	}
	action := "reject"
	if approve {
		action = "approve"
	}
	req := withWorkspaceUser(httptest.NewRequest("PATCH", "/x", jsonBody(map[string]string{"action": action})), user, w.ws, role)
	req.SetPathValue("escalationId", id)
	w.h.ResolveEscalation(rr, req)
	return rr
}

func (w *approvalWorld) setResponsible(t *testing.T, actor, role, user string) *httptest.ResponseRecorder {
	t.Helper()
	method, body, call := "PUT", `{"user_id":"`+user+`"}`, w.o.Put
	if user == "" {
		method, body, call = "DELETE", "", w.o.Delete
	}
	req := withWorkspaceUser(httptest.NewRequest(method, "/x", strings.NewReader(body)), actor, w.ws, role)
	req.SetPathValue("agentId", w.agent)
	rr := httptest.NewRecorder()
	call(rr, req)
	return rr
}

var approvalSources = []string{originEscalation, originKeeper}

func wantApproval(t *testing.T, what string, rr *httptest.ResponseRecorder, want int) {
	t.Helper()
	if rr.Code != want {
		t.Fatalf("%s: %d %s, want %d", what, rr.Code, rr.Body, want)
	}
}

func TestCredentialApproval_WhoMayApprove(t *testing.T) {
	automatic := credentialOrigin{state: requesterNone, founder: "founder", editor: "editor"}
	for _, source := range approvalSources {
		for _, tc := range []struct {
			who    string
			origin credentialOrigin
			want   int
		}{
			{"asker", startedByPerson("asker"), 403},
			{"answers", startedByPerson("asker"), 403},
			{"other", startedByPerson("asker"), 200},
			{"founder", automatic, 403},
			{"editor", automatic, 403},
			{"answers", automatic, 403},
			{"other", automatic, 200},
			{"other", credentialOrigin{}, 403},
			{"other", startedByPerson(""), 403},
		} {
			t.Run(fmt.Sprintf("%s/%s asks as %s%s", source, tc.who, tc.origin.state, tc.origin.userID), func(t *testing.T) {
				w := newApprovalWorld(t)
				wantApproval(t, "set responsible", w.setResponsible(t, "setter", "ADMIN", "answers"), 200)
				id := w.ask(t, source, tc.origin)
				wantApproval(t, "approve", w.decide(t, source, id, tc.who, "ADMIN", true), tc.want)
				if tc.want == 403 {
					wantApproval(t, "reject after the refusal", w.decide(t, source, id, tc.who, "ADMIN", false), 200)
				}
			})
		}
	}
}

// An ordinary escalation takes an independent Manager; the only Owner of a
// workspace is not the only person who may approve.
func TestCredentialApproval_ManagerMayApproveAnEscalation(t *testing.T) {
	w := newApprovalWorld(t)
	execOrFatal(t, w.db, `UPDATE agents SET created_by_user_id = ? WHERE id = ?`, w.owner, w.agent)
	id := w.ask(t, originEscalation, startedByPerson(w.owner))
	wantApproval(t, "the owner approves", w.decide(t, originEscalation, id, w.owner, "OWNER", true), 403)
	wantApproval(t, "a member rejects", w.decide(t, originEscalation, id, "member", "MEMBER", false), 403)
	wantApproval(t, "a manager approves", w.decide(t, originEscalation, id, "manager", "MANAGER", true), 200)
}

// What was not known when the agent asked cannot be supplied afterwards.
func TestCredentialApproval_ResponsibleSetLaterDoesNotHelpAWaitingRequest(t *testing.T) {
	for _, source := range approvalSources {
		t.Run(source, func(t *testing.T) {
			w := newApprovalWorld(t)
			old := w.ask(t, source, startedByPerson("asker"))
			rr := w.decide(t, source, old, "other", "ADMIN", true)
			wantApproval(t, "approve without a responsible person", rr, 403)
			if !strings.Contains(rr.Body.String(), "responsible for approvals") {
				t.Fatalf("the refusal does not say what to do: %s", rr.Body)
			}
			wantApproval(t, "set", w.setResponsible(t, "setter", "ADMIN", "answers"), 200)
			wantApproval(t, "approve the old request", w.decide(t, source, old, "other", "ADMIN", true), 403)
			wantApproval(t, "reject the old request", w.decide(t, source, old, "other", "ADMIN", false), 200)
			wantApproval(t, "approve a new request", w.decide(t, source, w.ask(t, source, startedByPerson("asker")), "other", "ADMIN", true), 200)
		})
	}
}

// Changing who answers for the agent while a request waits frees nobody.
func TestCredentialApproval_ChangesWhileARequestWaits(t *testing.T) {
	for _, source := range approvalSources {
		t.Run(source, func(t *testing.T) {
			w := newApprovalWorld(t)
			wantApproval(t, "set", w.setResponsible(t, w.owner, "OWNER", "answers"), 200)
			id := w.ask(t, source, startedByPerson("asker"))
			for _, change := range [][2]string{{"setter", "editor"}, {"setter", ""}, {"founder", "editor"}, {"founder", ""}} {
				wantApproval(t, "change", w.setResponsible(t, change[0], "ADMIN", change[1]), 200)
			}
			for _, who := range []string{"answers", "editor", "setter", "founder", "asker"} {
				wantApproval(t, who+" approves", w.decide(t, source, id, who, "ADMIN", true), 403)
			}
			wantApproval(t, "an independent person approves", w.decide(t, source, id, "other", "ADMIN", true), 200)
		})
	}
}

// The rule has to be read in the transaction that decides. A change of the
// responsible person that commits first counts.
func TestCredentialApproval_WaitsForAChangeInProgress(t *testing.T) {
	for _, source := range approvalSources {
		t.Run(source, func(t *testing.T) {
			w := newApprovalWorld(t)
			wantApproval(t, "set", w.setResponsible(t, w.owner, "OWNER", "answers"), 200)
			id := w.ask(t, source, startedByPerson("asker"))
			tx, err := w.db.BeginTx(context.Background(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			if _, err := tx.Exec(`UPDATE agent_approval_owners SET ended_at = '2126-01-01', ended_by_user_id = 'other' WHERE agent_id = ?`, w.agent); err != nil {
				t.Fatal(err)
			}
			done := make(chan *httptest.ResponseRecorder, 1)
			go func() { done <- w.decide(t, source, id, "other", "ADMIN", true) }()
			time.Sleep(150 * time.Millisecond)
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			wantApproval(t, "the person who made the change approves", <-done, 403)
		})
	}
}

// An erased person leaves a request of a person, never one nobody made.
func TestCredentialApproval_ErasedRequester(t *testing.T) {
	for _, source := range approvalSources {
		t.Run(source, func(t *testing.T) {
			w := newApprovalWorld(t)
			wantApproval(t, "set", w.setResponsible(t, "setter", "ADMIN", "answers"), 200)
			id := w.ask(t, source, startedByPerson("asker"))
			execOrFatal(t, w.db, `DELETE FROM workspace_members WHERE user_id = 'asker'`)
			execOrFatal(t, w.db, `DELETE FROM users WHERE id = 'asker'`)
			wantApproval(t, "approve", w.decide(t, source, id, "other", "ADMIN", true), 403)
			wantApproval(t, "reject", w.decide(t, source, id, "other", "ADMIN", false), 200)
		})
	}
}

func TestApprovalOwner_API(t *testing.T) {
	w := newApprovalWorld(t)
	wantApproval(t, "a manager sets", w.setResponsible(t, "manager", "MANAGER", "answers"), 403)
	execOrFatal(t, w.db, `INSERT INTO users(id,email) VALUES('stranger','stranger@example.test')`)
	wantApproval(t, "a stranger", w.setResponsible(t, "setter", "ADMIN", "stranger"), 400)
	wantApproval(t, "set", w.setResponsible(t, "setter", "ADMIN", "manager"), 200)
	wantApproval(t, "set the same again", w.setResponsible(t, "setter", "ADMIN", "manager"), 200)
	if may, err := canEditAgent(t.Context(), w.db, "manager", "MANAGER", w.agent); err != nil || may {
		t.Fatalf("answering for approvals gave the right to edit the agent: %v %v", may, err)
	}
	get := httptest.NewRecorder()
	req := withWorkspaceUser(httptest.NewRequest("GET", "/x", nil), "setter", w.ws, "ADMIN")
	req.SetPathValue("agentId", w.agent)
	if w.o.Get(get, req); get.Code != 200 || !strings.Contains(get.Body.String(), `"user_id":"manager"`) || !strings.Contains(get.Body.String(), `"creator_known":false`) {
		t.Fatalf("get: %d %s", get.Code, get.Body)
	}
	wantApproval(t, "remove", w.setResponsible(t, "setter", "ADMIN", ""), 200)
	var audits, rows int
	if err := w.db.QueryRow(`SELECT (SELECT COUNT(*) FROM audit_logs WHERE entity_id = ?1 AND action LIKE 'approval_owner.%' AND user_id = 'setter'),
		(SELECT COUNT(*) FROM agent_approval_owners WHERE agent_id = ?1)`, w.agent).Scan(&audits, &rows); err != nil || audits != 2 || rows != 1 {
		t.Fatalf("audit records = %d, rows = %d, %v; want 2 and 1", audits, rows, err)
	}
	execOrFatal(t, w.db, `UPDATE agents SET created_by_user_id = 'founder' WHERE id = ?`, w.agent)
	wantApproval(t, "set for an agent with a creator", w.setResponsible(t, "setter", "ADMIN", "answers"), 409)
	req.SetPathValue("agentId", "elsewhere")
	get = httptest.NewRecorder()
	if w.o.Get(get, req); get.Code != http.StatusNotFound {
		t.Fatalf("an unknown agent: %d", get.Code)
	}
}

func (w *approvalWorld) startRun(t *testing.T, run, trigger, extra string) {
	t.Helper()
	execOrFatal(t, w.db, `INSERT INTO journal_entries(id,workspace_id,agent_id,ts,entry_type,severity,actor_type,summary,payload,refs,trace_id)
		VALUES(?,?,?,datetime('now'),'run.started','info','orchestrator','Run started',?,'{}',?)`,
		"je-"+run, w.ws, w.agent, `{"trigger_type":"`+trigger+`","host_admitted":true`+extra+`}`, run)
}

func (w *approvalWorld) origin(t *testing.T, run string) credentialOrigin {
	t.Helper()
	tx, err := w.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	o, err := readRequestOrigin(t.Context(), tx, run, w.agent, w.ws)
	if err != nil {
		t.Fatal(err)
	}
	return o
}

func (w *approvalWorld) save(t *testing.T, kind, id, user string) {
	t.Helper()
	if err := triggerauthor.Save(t.Context(), w.db, kind, id, w.ws, user); err != nil {
		t.Fatal(err)
	}
}

// acceptWork is what a schedule or a webhook of an agent leaves in the queue.
func (w *approvalWorld) acceptWork(t *testing.T, run, source string) {
	t.Helper()
	execOrFatal(t, w.db, `INSERT INTO work_items(id,workspace_id,source,domain_kind,domain_id,agent_id,crew_id,class,input_json,state,generation,eligible_at,created_at,updated_at)
		VALUES(?,?,?,'agent_run',?,?,?,'background','{}','running',1,'2026-01-01','2026-01-01','2026-01-01')`, "w-"+run, w.ws, source, run, w.agent, w.crew)
	execOrFatal(t, w.db, `INSERT INTO work_attempts(run_id,work_id,attempt,generation,lease_owner,lease_expires_at,heartbeat_at,started_at)
		VALUES(?,?,1,1,'test','2126-01-01T00:00:00Z','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z')`, run, "w-"+run)
}

// Only a trigger with both people on record makes a run nobody started, and it
// is the people of the version that the run was accepted with.
func TestCredentialRequestOrigin_OfAutomaticRuns(t *testing.T) {
	w := newApprovalWorld(t)
	for _, tc := range []struct{ trigger, source, kind string }{{"SCHEDULED", "schedule", triggerauthor.AgentSchedule}, {"WEBHOOK", "webhook", triggerauthor.AgentWebhook}} {
		w.acceptWork(t, tc.source+"-unknown", tc.source)
		w.startRun(t, tc.source+"-unknown", tc.trigger, "")
		if got := w.origin(t, tc.source+"-unknown"); got.state != "" {
			t.Errorf("%s nobody saved: %+v", tc.trigger, got)
		}
		w.save(t, tc.kind, w.agent, "founder")
		w.save(t, tc.kind, w.agent, "editor")
		w.acceptWork(t, tc.source+"-known", tc.source)
		w.startRun(t, tc.source+"-known", tc.trigger, "")
		w.save(t, tc.kind, w.agent, "other") // changed after the run was accepted
		if got, want := w.origin(t, tc.source+"-known"), (credentialOrigin{state: requesterNone, founder: "founder", editor: "editor"}); got != want {
			t.Errorf("%s: %+v, want %+v", tc.trigger, got, want)
		}
		w.save(t, tc.kind, w.agent, "") // an agent changed it
		w.acceptWork(t, tc.source+"-agent", tc.source)
		w.startRun(t, tc.source+"-agent", tc.trigger, "")
		if got := w.origin(t, tc.source+"-agent"); got.state != "" {
			t.Errorf("%s saved by an agent: %+v", tc.trigger, got)
		}
	}
	execOrFatal(t, w.db, `UPDATE run_trigger_authors SET editor_user_id = NULL WHERE run_ref = 'w-schedule-known'`)
	if got := w.origin(t, "schedule-known"); got.state != "" {
		t.Errorf("an erased editor became nobody: %+v", got)
	}
	w.startRun(t, "handed", "ASSIGNMENT", "")
	w.startRun(t, "missing", "SCHEDULED", `,"requester_authority_missing":true`)
	for _, run := range []string{"handed", "missing", "never-started", ""} {
		if got := w.origin(t, run); got.state != "" {
			t.Errorf("run %q proves %+v", run, got)
		}
	}
}

func TestCredentialRequestOrigin_OfRoutineRuns(t *testing.T) {
	w := newApprovalWorld(t)
	execOrFatal(t, w.db, `INSERT INTO pipelines(id,workspace_id,slug,name,definition_json,definition_hash) VALUES('pl',?,'pl','Routine','{}','h')`, w.ws)
	want := credentialOrigin{state: requesterNone, founder: "founder", editor: "editor"}
	for via, kind := range map[string]string{"schedule": triggerauthor.RoutineSchedule, "webhook": triggerauthor.RoutineWebhook, "automation": triggerauthor.Automation} {
		w.save(t, kind, "t-"+via, "founder")
		w.save(t, kind, "t-"+via, "editor")
		execOrFatal(t, w.db, `INSERT INTO pipeline_runs(id,workspace_id,pipeline_id,pipeline_slug,status,mode,triggered_via,triggered_by_id,started_at)
			VALUES(?,?,'pl','pl','running','run',?,?,'2026-01-01T00:00:00Z')`, "direct-"+via, w.ws, via, "t-"+via)
		// This one waited first; the trigger changed before it started.
		execOrFatal(t, w.db, `INSERT INTO pending_runs(id,workspace_id,pipeline_id,pipeline_slug,status,fire_at,triggered_via,triggered_by_id,fired_run_id)
			VALUES(?,?,'pl','pl','fired','2026-01-01T00:00:00Z',?,?,?)`, "p-"+via, w.ws, via, "t-"+via, "waited-"+via)
		w.save(t, kind, "t-"+via, "other")
		execOrFatal(t, w.db, `INSERT INTO pipeline_runs(id,workspace_id,pipeline_id,pipeline_slug,status,mode,triggered_via,triggered_by_id,started_at)
			VALUES(?,?,'pl','pl','running','run',?,?,'2026-01-01T00:00:00Z')`, "waited-"+via, w.ws, via, "t-"+via)
		for _, run := range []string{"direct-" + via, "waited-" + via} {
			w.startRun(t, "step-"+run, "ROUTINE", `,"metadata":{"pipeline_run_id":"`+run+`"}`)
			if got := w.origin(t, "step-"+run); got != want {
				t.Errorf("%s: %+v, want %+v", run, got, want)
			}
		}
	}
	w.startRun(t, "step-lost", "ROUTINE", `,"metadata":{"pipeline_run_id":"nowhere"}`)
	if got := w.origin(t, "step-lost"); got.state != "" {
		t.Errorf("an unknown routine run proves %+v", got)
	}
}

// Whoever saves an old trigger again becomes the first person on record, and
// somebody else may change it later. The refusal must not say that the first
// one set the trigger up.
func TestCredentialApproval_OldTriggerSavedAgainThenChanged(t *testing.T) {
	for _, source := range approvalSources {
		w := newApprovalWorld(t)
		wantApproval(t, "set responsible", w.setResponsible(t, "setter", "ADMIN", "answers"), 200)
		w.save(t, triggerauthor.AgentSchedule, w.agent, "asker") // nobody was on record before
		w.save(t, triggerauthor.AgentSchedule, w.agent, "editor")
		w.acceptWork(t, "resaved", "schedule")
		w.startRun(t, "resaved", "SCHEDULED", "")
		id := w.ask(t, source, w.origin(t, "resaved"))
		for user, want := range map[string]string{
			"asker":  "you are the first person recorded as saving what started the run",
			"editor": "you last changed what started the run",
		} {
			rr := w.decide(t, source, id, user, "ADMIN", true)
			wantApproval(t, source+": approve as "+user, rr, 403)
			if !strings.Contains(rr.Body.String(), want) {
				t.Errorf("%s: %s reads %s, want %q", source, user, rr.Body, want)
			}
		}
		var reason string
		if err := w.db.QueryRow(`SELECT reason FROM credential_request_exclusions WHERE source = ? AND request_id = ? AND user_id = 'asker'`, source, id).Scan(&reason); err != nil || reason != excludedTriggerFounder {
			t.Errorf("%s: recorded reason %q, %v", source, reason, err)
		}
		wantApproval(t, source+": approve as somebody else", w.decide(t, source, id, "other", "ADMIN", true), 200)
	}
}

func wantCrewCreatedBy(t *testing.T, db *sql.DB, crew, user string) {
	t.Helper()
	var agents, by int
	if err := db.QueryRow(`SELECT COUNT(*), COUNT(CASE WHEN created_by_user_id = ? THEN 1 END) FROM agents WHERE crew_id = ?`, user, crew).Scan(&agents, &by); err != nil || agents == 0 || by != agents {
		t.Errorf("%d of %d agents name the person who made the crew (%v)", by, agents, err)
	}
}

func wantNoCreator(t *testing.T, db *sql.DB, agent string) {
	t.Helper()
	var creator sql.NullString
	if err := db.QueryRow(`SELECT created_by_user_id FROM agents WHERE id = ?`, agent).Scan(&creator); err != nil || creator.Valid {
		t.Errorf("agent %s names %q as its creator (%v), want nobody", agent, creator.String, err)
	}
}

// An agent that makes an agent is not a person, and nobody is guessed for it.
func TestInternalCreateAgent_NamesNoCreator(t *testing.T) {
	h, ws, _ := newInternalStatusCovHandler(t)
	crew := seedCrewRow(t, h.db, "nc-crew", ws, "Crew", "nc-crew")
	rr := httptest.NewRecorder()
	h.CreateAgent(rr, httptest.NewRequest("POST", "/api/v1/internal/agents?workspace_id="+ws, strings.NewReader(`{"name":"Made by an agent","crew_id":"`+crew+`"}`)))
	if rr.Code/100 != 2 {
		t.Fatalf("create = %d %s", rr.Code, rr.Body)
	}
	var id string
	if err := h.db.QueryRow(`SELECT id FROM agents WHERE crew_id = ?`, crew).Scan(&id); err != nil {
		t.Fatal(err)
	}
	wantNoCreator(t, h.db, id)
}

// Whoever makes a crew from a template also gets its agents' webhook secrets,
// so a run one of them starts names that person.
func wantWebhooksSetUpBy(t *testing.T, db *sql.DB, crew, user string) {
	t.Helper()
	var agents, by int
	if err := db.QueryRow(`SELECT COUNT(*), COUNT(CASE WHEN w.founder_user_id = ?1 AND w.editor_user_id = ?1 THEN 1 END)
		FROM agents a LEFT JOIN trigger_authors w ON w.kind = 'agent_webhook' AND w.trigger_id = a.id WHERE a.crew_id = ?2`, user, crew).Scan(&agents, &by); err != nil || by != agents {
		t.Errorf("%d of %d webhooks name the person who made the crew (%v)", by, agents, err)
	}
}

// supply types the value in, which approves the request.
func (w *approvalWorld) supply(id, user string) *httptest.ResponseRecorder {
	req := withWorkspaceUser(httptest.NewRequest("POST", "/x", jsonBody(map[string]any{"value": "v"})), user, w.ws, "ADMIN")
	req.SetPathValue("escalationId", id)
	rr := httptest.NewRecorder()
	w.h.SupplyEscalationCredential(rr, req)
	return rr
}

func TestCredentialApproval_SupplyFollowsTheSameRule(t *testing.T) {
	w := newApprovalWorld(t)
	execOrFatal(t, w.db, `INSERT INTO chats(id,agent_id,workspace_id,mode,status) VALUES('ao-chat',?,?,'CHAT','ACTIVE')`, w.agent, w.ws)
	ask := func(o credentialOrigin) string {
		id := w.ask(t, originEscalation, o)
		execOrFatal(t, w.db, `UPDATE credentials SET status = ? WHERE id = (SELECT credential_id FROM escalations WHERE id = ?)`, credentialStatusRequested, id)
		return id
	}
	unanswered := ask(startedByPerson("asker"))
	wantApproval(t, "set", w.setResponsible(t, w.owner, "OWNER", "answers"), 200)
	wantApproval(t, "nobody answered when it was asked", w.supply(unanswered, "other"), 403)
	wantApproval(t, "not recorded who asked", w.supply(ask(credentialOrigin{}), "other"), 403)
	automatic := ask(credentialOrigin{state: requesterNone, founder: "founder", editor: "editor"})
	for _, who := range []string{"founder", "editor", "answers"} {
		wantApproval(t, who+" supplies", w.supply(automatic, who), 403)
	}

	// A change of the responsible person that commits first counts.
	id := ask(startedByPerson("asker"))
	wantApproval(t, "who started the run supplies", w.supply(id, "asker"), 403)
	tx, err := w.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE agent_approval_owners SET ended_at = '2126-01-01', ended_by_user_id = 'other' WHERE agent_id = ?`, w.agent); err != nil {
		t.Fatal(err)
	}
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- w.supply(id, "other") }()
	time.Sleep(150 * time.Millisecond)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	wantApproval(t, "the person who made the change supplies", <-done, 403)
	wantApproval(t, "an independent person supplies", w.supply(id, "manager"), 200)
}

// Saving an older trigger without a change is what the refusal advises, so it
// has to record the person.
func TestTriggerAuthors_SavingWithoutAChangeRecordsThePerson(t *testing.T) {
	h, db, owner, ws := scheduleHandlerRig(t)
	h.webhooks = pipeline.NewWebhookStore(db)
	seedPipelineRow(t, db, ws, "ta-pln", "ta-routine")
	execOrFatal(t, db, `INSERT INTO users(id,email) VALUES('second','second@example.test')`)
	execOrFatal(t, db, `INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('m-second',?,'second','ADMIN')`, ws)
	send := func(call http.HandlerFunc, method, idName, id, body, user string) string {
		t.Helper()
		req := asPerson(httptest.NewRequest(method, "/x", strings.NewReader(body)), user, ws, "OWNER")
		req.SetPathValue(idName, id)
		rr := httptest.NewRecorder()
		call(rr, req)
		var out struct {
			ID string `json:"id"`
		}
		if rr.Code/100 != 2 || json.Unmarshal(rr.Body.Bytes(), &out) != nil {
			t.Fatalf("%s %s: %d %s", method, body, rr.Code, rr.Body)
		}
		return out.ID
	}
	want := func(what, kind, id, founder, editor string) {
		t.Helper()
		var f, e sql.NullString
		if err := db.QueryRow(`SELECT founder_user_id, editor_user_id FROM trigger_authors WHERE kind = ? AND trigger_id = ?`, kind, id).Scan(&f, &e); err != nil || f.String != founder || e.String != editor {
			t.Errorf("%s: founder %q editor %q (%v), want %q %q", what, f.String, e.String, err, founder, editor)
		}
	}
	schedule := send(h.CreateSchedule, "POST", "x", "", `{"cron_expr":"0 * * * *","target_pipeline_slug":"ta-routine"}`, owner)
	webhook := send(h.CreateWebhook, "POST", "x", "", `{"name":"Hook","target_pipeline_slug":"ta-routine"}`, owner)
	want("a new schedule", triggerauthor.RoutineSchedule, schedule, owner, owner)
	want("a new webhook", triggerauthor.RoutineWebhook, webhook, owner, owner)
	execOrFatal(t, db, `UPDATE trigger_authors SET editor_user_id = NULL WHERE trigger_id = ?`, schedule) // as the upgrade leaves it
	execOrFatal(t, db, `DELETE FROM trigger_authors WHERE trigger_id = ?`, webhook)
	send(h.UpdateSchedule, "PATCH", "scheduleId", schedule, `{"cron_expr":"0 * * * *"}`, "second")
	send(h.UpdateWebhook, "PATCH", "webhookId", webhook, `{"name":"Hook"}`, "second")
	want("a schedule saved again", triggerauthor.RoutineSchedule, schedule, owner, "second")
	want("a webhook saved again", triggerauthor.RoutineWebhook, webhook, "second", "second")
}

// A rule that cannot be read is no rule that is off.
func TestCredentialApproval_UnreadableRuleApprovesNothing(t *testing.T) {
	for _, source := range approvalSources {
		t.Run(source, func(t *testing.T) {
			w := newApprovalWorld(t)
			wantApproval(t, "set", w.setResponsible(t, w.owner, "OWNER", "answers"), 200)
			id := w.ask(t, source, startedByPerson("asker"))
			execOrFatal(t, w.db, `UPDATE credentials SET security_level = 1`)
			execOrFatal(t, w.db, `ALTER TABLE keeper_governance_settings RENAME COLUMN require_second_approver TO unreadable`)
			wantApproval(t, "approve", w.decide(t, source, id, "other", "ADMIN", true), 500)
			wantApproval(t, "reject", w.decide(t, source, id, "other", "ADMIN", false), 200)
		})
	}
}

// A request for a critical credential that was waiting when the server was
// upgraded: nobody knows who asked, so an independent person may only reject it,
// and both the Inbox and the refusal say why.
func TestCredentialApproval_WaitingRequestAfterTheUpgrade(t *testing.T) {
	resetCapabilityCache()
	opened, err := database.Open("file:" + filepath.Join(t.TempDir(), "upgrade.db"))
	if err != nil {
		t.Fatal(err)
	}
	db := opened.DB
	t.Cleanup(func() { _ = opened.Close() })
	drainBackgroundWork(t)
	if err := database.MigrateBefore(t.Context(), db, newTestLogger(), "credential_approval_origins"); err != nil {
		t.Fatal(err)
	}
	w := newApprovalWorldIn(t, db)
	execOrFatal(t, db, `UPDATE agents SET created_by_user_id = ? WHERE id = ?`, w.owner, w.agent)
	waiting := map[string]string{}
	for _, source := range approvalSources {
		id := w.ask(t, source, credentialOrigin{})
		execOrFatal(t, db, `INSERT INTO inbox_items (id, workspace_id, kind, source_id, target_role, title, body_md, sender_type, sender_id, sender_name, state, priority, blocking, payload_json, created_at, updated_at)
			VALUES (?, ?, 'escalation', ?, 'ADMIN', 'asks', '', 'agent', ?, ?, 'unread', 'high', 1, '{}', datetime('now'), datetime('now'))`, "in-"+id, w.ws, id, w.agent, w.agent)
		waiting[source] = id
	}

	if err := database.Migrate(t.Context(), db, newTestLogger()); err != nil {
		t.Fatal(err)
	}

	for _, source := range approvalSources {
		t.Run(source, func(t *testing.T) {
			id := waiting[source]
			row := getInboxItem(t, NewInboxHandler(db, newTestLogger(), nil), w.owner, w.ws, "in-"+id)
			if !row.SecondApproverRequired || !row.RequesterUnknown {
				t.Errorf("the Inbox does not say that nobody can approve it: %+v", row)
			}
			refused := w.decide(t, source, id, "other", "ADMIN", true)
			wantApproval(t, "approve", refused, 403)
			for _, text := range []string{"not recorded who asked", "Reject it and let the agent ask again"} {
				if !strings.Contains(refused.Body.String(), text) {
					t.Errorf("the refusal does not say %q: %s", text, refused.Body)
				}
			}
			wantApproval(t, "reject", w.decide(t, source, id, "other", "ADMIN", false), 200)
		})
	}
}

// A schedule edited between listing and admission can leave no proven pair
// of authors. Even an unrelated administrator can only reject that request.
func TestCredentialApprovalUncertainScheduleAuthors(t *testing.T) {
	w := newApprovalWorld(t)
	wantApproval(t, "set responsible", w.setResponsible(t, "setter", "ADMIN", "answers"), 200)
	execOrFatal(t, w.db, `INSERT INTO pipelines(id,workspace_id,slug,name,definition_json,definition_hash) VALUES('pl',?,'pl','Routine','{}','h')`, w.ws)
	execOrFatal(t, w.db, `INSERT INTO pipeline_runs(id,workspace_id,pipeline_id,pipeline_slug,status,mode,triggered_via,triggered_by_id,started_at)
 VALUES('run',?,'pl','pl','running','run','schedule','schedule','2026-01-01T00:00:00Z')`, w.ws)
	execOrFatal(t, w.db, `INSERT INTO run_trigger_authors(run_kind,run_ref,workspace_id,kind,trigger_id,founder_user_id,editor_user_id)
 VALUES('routine','run',?,'routine_schedule','schedule',NULL,NULL)`, w.ws)
	w.startRun(t, "step", "ROUTINE", `,"metadata":{"pipeline_run_id":"run"}`)
	for _, source := range approvalSources {
		id := w.ask(t, source, w.origin(t, "step"))
		wantApproval(t, source+" approve", w.decide(t, source, id, "other", "ADMIN", true), 403)
		wantApproval(t, source+" reject", w.decide(t, source, id, "other", "ADMIN", false), 200)
	}
}
