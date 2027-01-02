package api

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/runauthority"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

// question starts a run of agent first that answers insider's message. With
// about set, the message asks about that page.
func (f *handOnFixture) question(t *testing.T, run, about string) {
	t.Helper()
	db, chat, message := f.h.db, "chat-"+run, "msg-"+run
	now := tsformat.Format(time.Now())
	mustExec(t, db, `INSERT INTO chats(id,workspace_id,agent_id,created_by,visibility) VALUES(?,?,'first','insider','private')`, chat, f.ws)
	mustExec(t, db, `INSERT INTO conversation_messages(id,session_id,agent_id,role,content,ts,author_user_id) VALUES(?,?,'first','user','why?',?,'insider')`, message, chat, now)
	if about != "" {
		mustExec(t, db, `INSERT INTO craft_agent_message_documents(message_id,workspace_id,chat_id,human_user_id,page_id,source,created_at) VALUES(?,?,?,'insider',?,'open_document',?)`, message, f.ws, chat, about, now)
	}
	receipt, err := chataudience.CaptureTrusted(t.Context(), db, chat, "insider", nil)
	if err != nil || receipt == nil {
		t.Fatalf("receipt: %v %v", receipt, err)
	}
	f.as("first").journal(t, run, "run.started", map[string]any{"trigger_type": "USER", "host_admitted": true, "chat_id": chat, "trigger_message_id": message, "human_authority": receipt})
}

// handOn assigns work from this run to agent to and starts it there.
func (f *handOnFixture) handOn(t *testing.T, run, chat, from, to, slug, next string) {
	t.Helper()
	if w := f.assign(t, run, chat, from, slug); w.Code != 201 {
		t.Fatalf("assign from %s: %d %s", run, w.Code, w.Body)
	}
	f.work(t, next, to, f.origin(t, `SELECT chat_origin_id FROM assignments WHERE task=?`, "from "+run))
}

func (f *handOnFixture) pushTo(t *testing.T, slug, by string) *httptest.ResponseRecorder {
	t.Helper()
	return pagesInternalPush(t, f.h, slug, map[string]any{"workspace_id": f.ws, "crew_id": f.crew, "agent_id": by, "panel": "p1", "data": map[string]any{"items": []any{map[string]any{"label": "API", "state": "ok"}}}})
}

// questionHeld reports what of the page's writes and source is refused because
// of a question: all of it, or none.
func (f *handOnFixture) questionHeld(t *testing.T, slug string) bool {
	t.Helper()
	held := map[string]bool{}
	for name, w := range map[string]*httptest.ResponseRecorder{
		"push": f.pushTo(t, slug, f.agent), "push without an agent": f.pushTo(t, slug, ""),
		"read": f.call("read", slug, 0), "save": f.call("save", slug, 99),
	} {
		held[name] = w.Code == 403 && strings.Contains(w.Body.String(), "question_read_only")
	}
	for name, h := range held {
		if h != held["push"] {
			t.Errorf("%s: %s held %v, push held %v", slug, name, h, held["push"])
		}
	}
	return held["push"]
}

// Work a question's answer hands on only reads the page too: after the answer
// ended, and when it is handed on again. Other pages stay writable.
func TestAskInChat_HandedOnWorkIsReadOnly(t *testing.T) {
	for _, tc := range []struct {
		name          string
		about, deeper bool
	}{{"from a question", true, false}, {"handed on twice", true, true}, {"from an ordinary message", false, false}, {"ordinary, handed on twice", false, true}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newHandOnFixture(t)
			f.create(t, "Other")
			seedScheduledRun(t, f.h.db, f.ws, f.crew, f.agent, "setup")
			if w := f.call("init", "other", 0); w.Code != 200 {
				t.Fatalf("init: %d %s", w.Code, w.Body)
			}
			f.end(t, "setup")
			about := ""
			if tc.about {
				about = f.pageID
			}
			f.question(t, "a", about)
			last := "b"
			if tc.deeper {
				f.handOn(t, "a", "chat-a", "first", "second", "second", "b")
				f.as("first").end(t, "a")
				last = "c"
				f.handOn(t, "b", "work-b", "second", f.agent, "lead-pages", last)
				f.as("second").end(t, "b")
			} else {
				f.handOn(t, "a", "chat-a", "first", f.agent, "lead-pages", last)
				f.as("first").end(t, "a")
			}
			if got := f.questionHeld(t, "health"); got != tc.about {
				t.Errorf("held %v, want %v", got, tc.about)
			}
			if f.questionHeld(t, "other") {
				t.Error("another page is held")
			}
			f.end(t, last)
			if f.questionHeld(t, "health") {
				t.Error("held after the work ended")
			}
		})
	}
}

// The agent's other work goes on when its call says which run makes it. A call
// that does not could be either, so it is held.
func TestAskInChat_UnrelatedWorkBesideHandedOnWork(t *testing.T) {
	f := newHandOnFixture(t)
	f.h.artifactMasterToken = projectTokenMaster
	f.question(t, "a", f.pageID)
	f.handOn(t, "a", "chat-a", "first", f.agent, "lead-pages", "b")
	f.as("first").end(t, "a")
	f.question(t, "x", "")
	f.handOn(t, "x", "chat-x", "first", f.agent, "lead-pages", "y")
	read := func(run string) *httptest.ResponseRecorder {
		return f.callAs(t, run, "read", "health", func(w *httptest.ResponseRecorder, body, token string) {
			r := httptest.NewRequest("POST", "/", strings.NewReader(body))
			r.Header.Set("Authorization", "Bearer "+token)
			f.h.InternalProject(w, r.WithContext(crewBoundCtx1222(f.ws, f.crew)))
		})
	}
	if w := read("y"); w.Code != 200 {
		t.Errorf("unrelated run: %d %s", w.Code, w.Body)
	}
	if w := read("b"); w.Code != 403 || !strings.Contains(w.Body.String(), "question_read_only") {
		t.Errorf("run from the question: %d %s", w.Code, w.Body)
	}
	if !f.questionHeld(t, "health") {
		t.Error("a call without a run is not held")
	}
	f.end(t, "y")
	if w := read("y"); w.Code != 403 {
		t.Errorf("a finished run vouched for the call: %d %s", w.Code, w.Body)
	}
	f.end(t, "b")
	if f.questionHeld(t, "health") {
		t.Error("held after the work ended")
	}
}

// A routine the answer starts does not write the page either, though it is the
// panel's producer; the same routine started otherwise does.
func TestAskInChat_RoutineFromAQuestionIsReadOnly(t *testing.T) {
	f := newHandOnFixture(t)
	f.question(t, "a", f.pageID)
	f.question(t, "x", "")
	origin := func(run string) string {
		tx, err := f.h.db.BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback() }()
		o, err := runauthority.CaptureOrigin(t.Context(), tx, run, "first", f.ws)
		if err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		return o.ID
	}
	asked, other := origin("a"), origin("x")
	f.as("first").end(t, "a")
	f.as("first").end(t, "x")
	mustExec(t, f.h.db, `INSERT INTO pipelines(id,workspace_id,slug,name,definition_json,definition_hash) VALUES('pl',?,'fill','Fill','{}','hash')`, f.ws)
	mustExec(t, f.h.db, `UPDATE page_panels SET producer_kind='routine',producer_ref='fill' WHERE page_id=?`, f.pageID)
	push := func(run, origin string) *httptest.ResponseRecorder {
		body := jsonBody(map[string]any{"workspace_id": f.ws, "crew_id": f.crew, "agent_id": "", "author_run_id": run, "panel": "p1", "data": map[string]any{"items": []any{map[string]any{"label": "API", "state": "ok"}}}})
		r := httptest.NewRequest("PUT", "/", body)
		r.SetPathValue("page", "health")
		w := httptest.NewRecorder()
		f.h.PushDataInternal(w, hostCall(r.WithContext(runauthority.WithOriginID(r.Context(), origin))))
		return w
	}
	for _, tc := range []struct {
		name, recorded, sent string
		held                 bool
	}{{"recorded on the run", asked, "", true}, {"nested, sent by the host", "", asked, true}, {"other origin", other, other, false}, {"no origin", "", "", false}} {
		t.Run(tc.name, func(t *testing.T) {
			run := "prn-" + strings.ReplaceAll(tc.name, " ", "-")
			if !strings.HasPrefix(tc.name, "nested") {
				mustExec(t, f.h.db, `INSERT INTO pipeline_runs(id,workspace_id,pipeline_id,pipeline_slug,status,started_at,chat_origin_id) VALUES(?,?,'pl','fill','running',?,NULLIF(?,''))`, run, f.ws, tsformat.Format(time.Now()), tc.recorded)
			}
			w := push(run, tc.sent)
			if held := w.Code == 403 && strings.Contains(w.Body.String(), "question_read_only"); held != tc.held {
				t.Errorf("held %v, want %v: %d %s", held, tc.held, w.Code, w.Body)
			}
		})
	}
}

// Looking for handed-on work ends at a page nobody asked about, and for one
// with a question reads only the runs that started recently.
func TestAskInChat_HandedOnLookupPlan(t *testing.T) {
	h, _, _, ws, _ := newPagesFixture(t)
	rows, err := h.db.Query(`EXPLAIN QUERY PLAN `+pageQuestionHandedOnSQL, ws, "q-page", craftMessageDocumentOpen, "q-agent", "q-agent", "q-agent", "crew-lookout", 900, "")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	text, at := "", -1
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		text += detail + "\n"
	}
	for _, step := range []string{
		"SEARCH craft_agent_message_documents USING INDEX craft_agent_message_documents_page (page_id=?)",
		"SCAN asked",
		"SEARCH s USING INDEX idx_journal_ws_type_ts (workspace_id=? AND entry_type=? AND ts>?)",
		"SEARCH o USING INDEX sqlite_autoindex_execution_origins_1 (id=?)",
		"SEARCH q USING INDEX sqlite_autoindex_execution_origins_1 (id=?)",
		"SEARCH d USING INDEX",
	} {
		next := strings.Index(text, step)
		if next <= at {
			t.Fatalf("step %q is missing or out of order:\n%s", step, text)
		}
		at = next
	}
	for _, table := range []string{"s", "o", "q", "d", "e", "c", "r", "a", "journal_entries", "agents"} {
		if strings.Contains(text, "SCAN "+table+"\n") {
			t.Errorf("reads all of %s:\n%s", table, text)
		}
	}
}
