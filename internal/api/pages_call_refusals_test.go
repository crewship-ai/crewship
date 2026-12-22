package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

// A refused save, project call or push is in the journal once, however often the
// script repeats it. Only a refused panel is also a message for the owner.
func TestPagesRefusedCallsAreJournaledOnce(t *testing.T) {
	for _, tc := range []struct {
		code, agent string
		prepare     func(*testing.T, *pageProjectPersonFixture)
		calls       string
	}{
		{errCodeNoLiveRun, "a-page", func(*testing.T, *pageProjectPersonFixture) {}, "project,push,save"},
		{errCodeAgentNotInCrew, "", func(t *testing.T, f *pageProjectPersonFixture) {
			mustExec(t, f.h.db, `INSERT INTO crews(id,workspace_id,name,slug) VALUES('elsewhere',?,'Elsewhere','elsewhere')`, f.ws)
			f.agent = seedAgentRow(t, f.h.db, "stranger", f.ws, "elsewhere", "Stranger", "stranger", "LEAD")
		}, "project,push,save"},
	} {
		t.Run(tc.code, func(t *testing.T) {
			f := newLiveRunFixture(t)
			spy := &pagesJournalSpy{}
			f.h.SetJournal(spy)
			tc.prepare(t, f)
			for range 3 {
				for name, w := range map[string]*httptest.ResponseRecorder{
					"push":    f.containerCall(f.h.PushDataInternal, "health", "", livePushBody),
					"save":    f.containerCall(f.h.InternalSave, "", "", livePageBody("Refused")),
					"project": f.containerCall(f.h.InternalProject, "", "", `"operation":"read","slug":"health"`),
				} {
					if w.Code != http.StatusForbidden && w.Code != http.StatusBadRequest {
						t.Errorf("%s: %d %s", name, w.Code, w.Body)
					}
				}
			}
			calls := []string{}
			for _, e := range spy.entries {
				if e.Type != journalPageCallRefused {
					continue
				}
				if e.Payload["code"] != tc.code || e.AgentID != tc.agent || e.CrewID != f.crew {
					t.Errorf("entry %+v", e)
				}
				if strings.Contains(strings.ToLower(e.Summary), "health") {
					t.Errorf("the page is named: %q", e.Summary)
				}
				calls = append(calls, e.Payload["call"].(string))
			}
			got := map[string]bool{}
			for _, c := range calls {
				got[c] = true
			}
			if len(calls) != len(got) || len(calls) != strings.Count(tc.calls, ",")+1 {
				t.Errorf("journaled %v, want each of %s once", calls, tc.calls)
			}
		})
	}
}

func (f *pageProjectPersonFixture) refusedEntries(spy *pagesJournalSpy, code string) int {
	n := 0
	for _, e := range spy.entries {
		if e.Type == journalPageCallRefused && e.Payload["code"] == code {
			n++
		}
	}
	return n
}

func TestAskInChat_RefusedSourceIsJournaled(t *testing.T) {
	f := newHandOnFixture(t)
	spy := &pagesJournalSpy{}
	f.h.SetJournal(spy)
	f.question(t, "a", f.pageID)
	for range 3 {
		if w := f.as("first").call("read", "health", 0); w.Code != http.StatusForbidden {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
	}
	if n := f.refusedEntries(spy, "question_read_only"); n != 1 {
		t.Errorf("%d entries, want one", n)
	}
}

// The question may come between the check before the work and the save.
func TestAskInChat_QuestionDuringADraftSave(t *testing.T) {
	for _, about := range []bool{true, false} {
		f := newPageProjectPersonFixture(t)
		spy := &pagesJournalSpy{}
		f.h.SetJournal(spy)
		f.run(t, "person", "insider")
		revision := func() int64 {
			return int64(pageAuthorityCount(t, f.h.db, `SELECT revision FROM page_project_drafts WHERE page_id=?`, f.pageID))
		}
		before, reached := revision(), false
		f.h.SetClockForTesting(pagesClockFunc(func() {
			if reached || !about {
				return
			}
			reached = true
			mustExec(t, f.h.db, `INSERT INTO chats(id,workspace_id,agent_id,created_by) VALUES('chat-person',?,?,'insider')`, f.ws, f.agent)
			mustExec(t, f.h.db, `INSERT INTO conversation_messages(id,session_id,agent_id,role,content,ts,author_user_id) VALUES('msg-person','chat-person',?,'user','why?',?,'insider')`, f.agent, tsformat.Format(time.Now()))
			mustExec(t, f.h.db, `INSERT INTO craft_agent_message_documents(message_id,workspace_id,chat_id,human_user_id,page_id,source,created_at) VALUES('msg-person',?,'chat-person','insider',?,?,?)`,
				f.ws, f.pageID, craftMessageDocumentOpen, tsformat.Format(time.Now()))
		}))
		w := f.call("save", "health", before)
		if about && (!reached || w.Code != 403 || !strings.Contains(w.Body.String(), "question_read_only") || revision() != before || f.refusedEntries(spy, "question_read_only") != 1) {
			t.Errorf("reached %v, revision %d to %d: %d %s", reached, before, revision(), w.Code, w.Body)
		}
		if !about && (w.Code != 200 || revision() != before+1) {
			t.Errorf("without a question: %d %s", w.Code, w.Body)
		}
	}
}

// refusalJournal calls emit for each entry, as a journal with its own database
// connection would.
type refusalJournal struct {
	pagesJournalSpy
	emit func(context.Context) error
}

func (j *refusalJournal) Emit(ctx context.Context, e journal.Entry) (string, error) {
	if err := j.emit(ctx); err != nil {
		return "", err
	}
	return j.pagesJournalSpy.Emit(ctx, e)
}

// A refusal found in the write transaction is recorded after its rollback.
func TestPagesRefusalIsJournaledOutsideTheTransaction(t *testing.T) {
	f := newLiveRunFixture(t)
	spy := &refusalJournal{emit: func(ctx context.Context) error {
		ctx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		conn, err := f.h.db.Conn(ctx)
		if err != nil {
			return err
		}
		defer conn.Close()
		if _, err := conn.ExecContext(ctx, `PRAGMA busy_timeout=50`); err != nil {
			return err
		}
		defer func() { _, _ = conn.ExecContext(context.Background(), `PRAGMA busy_timeout=5000`) }()
		_, err = conn.ExecContext(ctx, `UPDATE pages SET slug=slug`)
		return err
	}}
	f.h.SetJournal(spy)
	f.run(t, "person", "insider")
	reached := false
	f.h.SetClockForTesting(pagesClockFunc(func() {
		if !reached {
			reached = true
			f.end(t, "person")
		}
	}))
	w := f.containerCall(f.h.InternalSave, "", "", livePageBody("Late"))
	if !reached || w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), errCodeNoLiveRun) {
		t.Fatalf("reached %v: %d %s", reached, w.Code, w.Body)
	}
	if n := f.refusedEntries(&spy.pagesJournalSpy, errCodeNoLiveRun); n != 1 {
		t.Errorf("%d entries, want one: the journal waited for the save's own transaction", n)
	}
}

// A refusal the journal did not take is recorded the next time.
func TestPagesRefusalIsJournaledAgainAfterAFailure(t *testing.T) {
	f := newLiveRunFixture(t)
	fail := errors.New("journal unavailable")
	spy := &refusalJournal{emit: func(context.Context) error { return fail }}
	f.h.SetJournal(spy)
	call := func() int {
		if w := f.containerCall(f.h.InternalSave, "", "", livePageBody("Refused")); w.Code != http.StatusForbidden {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
		return f.refusedEntries(&spy.pagesJournalSpy, errCodeNoLiveRun)
	}
	if n := call(); n != 0 {
		t.Fatalf("%d entries from a failing journal", n)
	}
	fail = nil
	if n := call(); n != 1 {
		t.Errorf("%d entries after the journal recovered, want one", n)
	}
	if n := call(); n != 1 {
		t.Errorf("%d entries after another refusal, want one", n)
	}
}
