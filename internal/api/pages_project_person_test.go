package api

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/pages"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

type pageProjectPersonFixture struct {
	h                       *PageHandler
	ws, crew, agent, pageID string
}

func newPageProjectPersonFixture(t *testing.T) *pageProjectPersonFixture {
	t.Helper()
	h, ws, crew, agent := pageInternalSaveFixture(t)
	h.SetProjectStore(&pages.ProjectStore{Directory: t.TempDir()})
	mustExec(t, h.db, `UPDATE crews SET autonomy_level='full' WHERE id=?`, crew)
	f := &pageProjectPersonFixture{h: h, ws: ws, crew: crew, agent: agent}
	f.pageID = f.create(t, "Health")
	f.run(t, "setup", "")
	if w := f.call("init", "health", 0); w.Code != 200 {
		t.Fatalf("init: %d %s", w.Code, w.Body)
	}
	mustExec(t, h.db, `DELETE FROM journal_entries WHERE trace_id='setup'`)
	// The page is an hour old: nobody in these tests is still creating it.
	mustExec(t, h.db, `UPDATE pages SET created_at=? WHERE id=?`, tsformat.Format(time.Now().Add(-time.Hour)), f.pageID)
	for id, role := range map[string]string{"outsider": "MEMBER", "insider": "MEMBER", "editor": "MEMBER", "boss": "ADMIN"} {
		pagesSeedUser(t, h, ws, id, id+"@example.com", role)
	}
	pagesJoinCrew(t, h, "insider", crew)
	mustExec(t, h.db, `INSERT INTO page_grants(page_id,subject_type,subject_id,level,granted_by_user_id,granted_at) SELECT ?,'user','editor','write',user_id,? FROM workspace_members WHERE workspace_id=? AND role='OWNER' LIMIT 1`, f.pageID, tsformat.Format(time.Now()), ws)
	return f
}

func (f *pageProjectPersonFixture) create(t *testing.T, name string) string {
	t.Helper()
	w := httptest.NewRecorder()
	f.h.InternalSave(w, hostCall(httptest.NewRequest("POST", "/", strings.NewReader(`{"workspace_id":"`+f.ws+`","crew_id":"`+f.crew+`","agent_id":"`+f.agent+`","name":"`+name+`","panels":[{"id":"p1","schema":"status.v1","owner":"crew/eng-pages","producer":"agent/lead-pages","sla_seconds":30,"span":4}]}`))))
	if w.Code != 201 {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	var id string
	if err := f.h.db.QueryRow(`SELECT id FROM pages WHERE slug=?`, slugify(name)).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func (f *pageProjectPersonFixture) call(operation, slug string, revision int64) *httptest.ResponseRecorder {
	body, _ := json.Marshal(map[string]any{"workspace_id": f.ws, "crew_id": f.crew, "agent_id": f.agent, "operation": operation, "slug": slug, "expected_revision": revision})
	r := httptest.NewRequest("POST", "/", bytes.NewReader(body))
	w := httptest.NewRecorder()
	f.h.InternalProject(w, r.WithContext(crewBoundCtx1222(f.ws, f.crew)))
	return w
}

// run starts a chat run of the agent for this person; an empty person is a run
// without one.
func (f *pageProjectPersonFixture) run(t *testing.T, id, person string) {
	t.Helper()
	payload := map[string]any{"trigger_type": "SCHEDULED", "host_admitted": true}
	if person != "" {
		payload = map[string]any{"trigger_type": "USER", "host_admitted": true, "chat_id": "chat-" + id, "trigger_message_id": "msg-" + id,
			"human_authority": map[string]any{"user_id": person, "chat_id": "chat-" + id, "workspace_id": f.ws, "agent_id": f.agent}}
	}
	f.journal(t, id, "run.started", payload)
}

func (f *pageProjectPersonFixture) end(t *testing.T, id string) {
	t.Helper()
	f.journal(t, id, "run.completed", map[string]any{})
}

func (f *pageProjectPersonFixture) journal(t *testing.T, run, entry string, payload map[string]any) {
	t.Helper()
	raw, _ := json.Marshal(payload)
	mustExec(t, f.h.db, `INSERT INTO journal_entries(id,workspace_id,crew_id,agent_id,ts,entry_type,actor_type,summary,payload,trace_id) VALUES(?,?,?,?,?,?,'system','test',?,?)`,
		run+":"+entry, f.ws, f.crew, f.agent, tsformat.Format(time.Now()), entry, string(raw), run)
}

func (f *pageProjectPersonFixture) audited(t *testing.T, person, operation string) int {
	t.Helper()
	return pageAuthorityCount(t, f.h.db, `SELECT COUNT(*) FROM audit_logs WHERE action='artifact.agent_run_accessed' AND entity_id=? AND user_id=? AND json_extract(metadata,'$.operation')=?`, f.pageID, person, operation)
}

// An agent that works for a person opens and changes a page's source only when
// that person may edit the page, and the record names them.
func TestPageProjectFollowsThePersonTheAgentWorksFor(t *testing.T) {
	for _, tc := range []struct {
		person  string
		allowed bool
	}{{"insider", true}, {"editor", true}, {"outsider", false}, {"boss", false}} {
		t.Run(tc.person, func(t *testing.T) {
			f := newPageProjectPersonFixture(t)
			f.run(t, "r1", tc.person)
			read, build := f.call("read", "health", 0), f.call("save", "health", 1)
			want, audits := 403, 0
			if tc.allowed {
				want, audits = 200, 1
			}
			if read.Code != want || build.Code != want {
				t.Errorf("read %d, save %d, want %d: %s %s", read.Code, build.Code, want, read.Body, build.Body)
			}
			if !tc.allowed && strings.Contains(read.Body.String(), "definition") {
				t.Error("the refusal carries the draft")
			}
			if r, w := f.audited(t, tc.person, "read"), f.audited(t, tc.person, "write"); r != audits || w != audits {
				t.Errorf("audited %d reads and %d writes, want %d", r, w, audits)
			}
		})
	}
}

// A run without a person keeps the crew's authority; two people at once are
// both asked about unless the token says whose run is calling.
func TestPageProjectWithoutAPersonAndWithSeveral(t *testing.T) {
	f := newPageProjectPersonFixture(t)
	f.run(t, "scheduled", "")
	if w := f.call("read", "health", 0); w.Code != 200 {
		t.Fatalf("scheduled run: %d %s", w.Code, w.Body)
	}
	f.run(t, "in", "insider")
	if w := f.call("read", "health", 0); w.Code != 200 {
		t.Fatalf("crew member's run: %d %s", w.Code, w.Body)
	}
	f.run(t, "out", "outsider")
	if w := f.call("read", "health", 0); w.Code != 403 || !strings.Contains(w.Body.String(), "person_may_not_edit") {
		t.Fatalf("either person may be calling: %d %s", w.Code, w.Body)
	}
	runs, err := f.h.projectAgentRuns(t.Context(), f.ws, f.agent, "in")
	if err != nil || len(runs) != 1 || runs[0].person != "insider" {
		t.Fatalf("the named run: %v %v", runs, err)
	}
	if runs, err = f.h.projectAgentRuns(t.Context(), f.ws, f.agent, "scheduled"); err != nil || len(runs) != 1 || !runs[0].unattended {
		t.Fatalf("the named scheduled run: %v %v", runs, err)
	}
	f.end(t, "out")
	if w := f.call("read", "health", 0); w.Code != 200 {
		t.Fatalf("after the other run ended: %d %s", w.Code, w.Body)
	}
}

// The person who asked for a page lets the agent finish it in that chat, until
// somebody edits it; another chat is not that chat.
func TestPageProjectFinishesAPageMadeInTheSameChat(t *testing.T) {
	f := newPageProjectPersonFixture(t)
	f.run(t, "maker", "outsider")
	id := f.create(t, "Fresh")
	if w := f.call("init", "fresh", 0); w.Code != 200 {
		t.Fatalf("init in the chat that made it: %d %s", w.Code, w.Body)
	}
	f.end(t, "maker")
	f.run(t, "other", "outsider")
	mustExec(t, f.h.db, `UPDATE journal_entries SET ts=? WHERE trace_id='other'`, tsformat.Format(time.Now().Add(2*time.Second)))
	if w := f.call("read", "fresh", 0); w.Code != 403 {
		t.Fatalf("another chat: %d %s", w.Code, w.Body)
	}
	f.end(t, "other")
	mustExec(t, f.h.db, `DELETE FROM journal_entries WHERE trace_id='maker' AND entry_type='run.completed'`)
	if w := f.call("read", "fresh", 0); w.Code != 200 {
		t.Fatalf("the first chat again: %d %s", w.Code, w.Body)
	}
	mustExec(t, f.h.db, `INSERT INTO page_versions(page_id,seq,spec_json,author_user_id,created_at) SELECT page_id,2,spec_json,'insider',created_at FROM page_versions WHERE page_id=? AND seq=1`, id)
	if w := f.call("read", "fresh", 0); w.Code != 403 {
		t.Fatalf("after a person edited it: %d %s", w.Code, w.Body)
	}
}

// Without its record the source is not opened, and Edit lost during the call
// stops the write.
func TestPageProjectPersonAuditAndRevocation(t *testing.T) {
	f := newPageProjectPersonFixture(t)
	f.run(t, "r1", "editor")
	actor := &projectAgent{WorkspaceID: f.ws, CrewID: f.crew, AgentID: f.agent, OwnerCrewID: f.crew, runs: []projectAgentRun{{id: "r1", person: "editor", chat: "chat-r1"}}}
	rec, err := f.h.loadPage(t.Context(), f.ws, "health")
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := f.h.projectAgentMay(t.Context(), actor, rec); err != nil || !ok {
		t.Fatalf("editor: %v %v", ok, err)
	}
	mustExec(t, f.h.db, `CREATE TRIGGER deny_run_audit BEFORE INSERT ON audit_logs WHEN NEW.action='artifact.agent_run_accessed' BEGIN SELECT RAISE(IGNORE); END`)
	if w := f.call("read", "health", 0); w.Code != 500 || strings.Contains(w.Body.String(), "files") {
		t.Fatalf("read without its record: %d %s", w.Code, w.Body)
	}
	mustExec(t, f.h.db, `DELETE FROM page_grants WHERE page_id=?`, f.pageID)
	if ok, err := f.h.projectAgentMay(t.Context(), actor, rec); err != nil || ok {
		t.Fatalf("after Edit was taken away: %v %v", ok, err)
	}
}
