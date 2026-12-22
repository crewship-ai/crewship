package api

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/auth/internaltoken"
	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/runauthority"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

// delegate lets this person ask one agent in a chat, which hands the work to
// the page's agent: the second run names no person, only where it came from.
func (f *pageProjectPersonFixture) delegate(t *testing.T, id, person, trigger string) (origin string) {
	t.Helper()
	db := f.h.db
	mustExec(t, db, `INSERT OR IGNORE INTO agents(id,workspace_id,crew_id,name,slug) VALUES('asked',?,?,'Asked','asked')`, f.ws, f.crew)
	mustExec(t, db, `INSERT INTO chats(id,workspace_id,agent_id,created_by,visibility) VALUES(?,?,'asked',?,'private')`, "chat-"+id, f.ws, person)
	receipt, err := chataudience.CaptureTrusted(t.Context(), db, "chat-"+id, person, nil)
	if err != nil || receipt == nil {
		t.Fatalf("receipt: %v %v", receipt, err)
	}
	asked := *f
	asked.agent = "asked"
	asked.journal(t, "asked-"+id, "run.started", map[string]any{"trigger_type": "USER", "host_admitted": true, "chat_id": "chat-" + id, "trigger_message_id": "msg-" + id, "human_authority": receipt})
	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	from, err := runauthority.CaptureOrigin(t.Context(), tx, "asked-"+id, "asked", f.ws)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	f.journal(t, id, "run.started", map[string]any{"trigger_type": trigger, "host_admitted": true, "chat_id": "work-" + id, "chat_origin_id": from.ID})
	return from.ID
}

// Work handed from agent to agent stays the work of the person who asked.
func TestPageProjectFollowsThePersonThroughDelegation(t *testing.T) {
	for _, trigger := range []string{"ASSIGNMENT", "PEER_QUERY", "ROUTINE"} {
		for person, want := range map[string]int{"insider": 200, "editor": 200, "outsider": 403, "boss": 403} {
			t.Run(trigger+"/"+person, func(t *testing.T) {
				f := newPageProjectPersonFixture(t)
				f.delegate(t, "r1", person, trigger)
				read, save := f.call("read", "health", 0), f.call("save", "health", 1)
				if read.Code != want || save.Code != want {
					t.Errorf("read %d, save %d, want %d: %s %s", read.Code, save.Code, want, read.Body, save.Body)
				}
				audits := 0
				if want == 200 {
					audits = 1
				}
				if r, w := f.audited(t, person, "read"), f.audited(t, person, "write"); r != audits || w != audits {
					t.Errorf("audited %d reads and %d writes, want %d", r, w, audits)
				}
			})
		}
	}
}

// A request that can no longer be confirmed opens nothing, even for a person
// who may edit; a page made for the request may be finished in it.
func TestPageProjectDelegatedRevocationAndOwnPage(t *testing.T) {
	f := newPageProjectPersonFixture(t)
	f.delegate(t, "r1", "insider", "ASSIGNMENT")
	if w := f.call("read", "health", 0); w.Code != 200 {
		t.Fatalf("crew member's request: %d %s", w.Code, w.Body)
	}
	mustExec(t, f.h.db, `DELETE FROM chats WHERE id='chat-r1'`)
	if w := f.call("read", "health", 0); w.Code != 403 {
		t.Fatalf("after the chat was deleted: %d %s", w.Code, w.Body)
	}
	f.end(t, "r1")
	mustExec(t, f.h.db, `UPDATE journal_entries SET ts=? WHERE trace_id='r1'`, tsformat.Format(time.Now().Add(-10*time.Minute)))
	f.delegate(t, "r2", "outsider", "ASSIGNMENT")
	f.create(t, "Fresh")
	if w := f.call("init", "fresh", 0); w.Code != 200 {
		t.Fatalf("page made for the request: %d %s", w.Code, w.Body)
	}
}

const projectTokenMaster = "synthetic-project-master"

func (f *pageProjectPersonFixture) callAs(t *testing.T, run, operation, slug string, handler func(w *httptest.ResponseRecorder, body string, token string)) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	body := `{"workspace_id":"` + f.ws + `","crew_id":"` + f.crew + `","agent_id":"` + f.agent + `",`
	if operation == "create" {
		body += `"name":"` + slug + `","panels":[{"id":"p1","schema":"status.v1","owner":"crew/eng-pages","producer":"agent/lead-pages","sla_seconds":30,"span":4}]}`
	} else {
		body += `"operation":"` + operation + `","slug":"` + slug + `","expected_revision":0}`
	}
	handler(w, body, internaltoken.DeriveAgentRunToken(internaltoken.DeriveAgentRunKey(projectTokenMaster, f.ws, f.crew), f.ws, f.agent, run))
	return w
}

// With two chats of one agent running at once, only the chat that made the
// page may finish it. Without a record of who made it, neither may.
func TestPageProjectMadeInOneOfTwoLiveChats(t *testing.T) {
	f := newPageProjectPersonFixture(t)
	f.h.artifactMasterToken = projectTokenMaster
	mustExec(t, f.h.db, `INSERT INTO users(id,email) VALUES('second','second@example.com')`)
	mustExec(t, f.h.db, `INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('second-member',?,'second','MEMBER')`, f.ws)
	f.run(t, "one", "outsider")
	f.run(t, "two", "second")
	send := func(run, operation, slug string) *httptest.ResponseRecorder {
		return f.callAs(t, run, operation, slug, func(w *httptest.ResponseRecorder, body, token string) {
			r := httptest.NewRequest("POST", "/", strings.NewReader(body))
			r.Header.Set("Authorization", "Bearer "+token)
			r = r.WithContext(crewBoundCtx1222(f.ws, f.crew))
			if operation == "create" {
				f.h.InternalSave(w, r)
				return
			}
			f.h.InternalProject(w, r)
		})
	}
	if w := send("one", "create", "Mine"); w.Code != 201 {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	if n := pageAuthorityCount(t, f.h.db, `SELECT COUNT(*) FROM audit_logs a JOIN pages p ON p.id=a.entity_id WHERE p.slug='mine' AND a.user_id='outsider' AND json_extract(a.metadata,'$.operation')='create' AND json_extract(a.metadata,'$.chat_id')='chat-one'`); n != 1 {
		t.Errorf("creation recorded %d times, want 1", n)
	}
	if w := send("two", "init", "mine"); w.Code != 403 {
		t.Errorf("the other chat: %d %s", w.Code, w.Body)
	}
	if w := send("one", "init", "mine"); w.Code != 200 {
		t.Errorf("the chat that made it: %d %s", w.Code, w.Body)
	}
	f.create(t, "Unrecorded")
	for _, run := range []string{"one", "two"} {
		if w := send(run, "init", "unrecorded"); w.Code != 403 {
			t.Errorf("chat %s, page without a record: %d %s", run, w.Code, w.Body)
		}
	}
}

// step starts one step of a routine; person is who started the routine.
func (f *pageProjectPersonFixture) step(t *testing.T, id, routine, person string) {
	t.Helper()
	metadata := map[string]any{"pipeline_run_id": routine, "step_id": id}
	if person != "" {
		metadata[runauthority.StarterKey] = person
	}
	f.journal(t, id, "run.started", map[string]any{"trigger_type": "ROUTINE", "host_admitted": true, "chat_id": "step-" + id, "metadata": metadata})
}

// A routine a person starts opens a page's source only when that person may
// edit it. A schedule or a webhook has no such person.
func TestPageProjectFollowsThePersonWhoStartedTheRoutine(t *testing.T) {
	for person, want := range map[string]int{"insider": 200, "editor": 200, "outsider": 403, "boss": 403, "": 200} {
		t.Run("starter "+person, func(t *testing.T) {
			f := newPageProjectPersonFixture(t)
			f.step(t, "s1", "routine", person)
			read, save := f.call("read", "health", 0), f.call("save", "health", 1)
			if read.Code != want || save.Code != want {
				t.Errorf("read %d, save %d, want %d: %s %s", read.Code, save.Code, want, read.Body, save.Body)
			}
			if audits := f.audited(t, person, "write"); person != "" && (audits == 1) != (want == 200) {
				t.Errorf("recorded %d writes", audits)
			}
		})
	}
	t.Run("access revoked while it runs", func(t *testing.T) {
		f := newPageProjectPersonFixture(t)
		f.step(t, "s1", "routine", "insider")
		mustExec(t, f.h.db, `UPDATE users SET access_revoked_at='2999-01-01T00:00:00Z' WHERE id='insider'`)
		if w := f.call("read", "health", 0); w.Code != 403 {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
	})
}

// A later step finishes the page an earlier step of the same routine run made;
// another run of the routine does not.
func TestPageProjectMadeInAnEarlierStep(t *testing.T) {
	f := newPageProjectPersonFixture(t)
	f.step(t, "s1", "routine-1", "outsider")
	f.create(t, "Fresh")
	f.end(t, "s1")
	mustExec(t, f.h.db, `UPDATE pages SET created_at=? WHERE slug='fresh'`, tsformat.Format(time.Now().Add(-time.Second)))
	mustExec(t, f.h.db, `UPDATE journal_entries SET ts=? WHERE trace_id='s1' AND entry_type='run.started'`, tsformat.Format(time.Now().Add(-time.Minute)))
	f.step(t, "s2", "routine-1", "outsider")
	if w := f.call("init", "fresh", 0); w.Code != 200 {
		t.Fatalf("the same routine run: %d %s", w.Code, w.Body)
	}
	f.end(t, "s2")
	f.step(t, "s3", "routine-2", "outsider")
	if w := f.call("read", "fresh", 0); w.Code != 403 {
		t.Fatalf("another routine run: %d %s", w.Code, w.Body)
	}
}
