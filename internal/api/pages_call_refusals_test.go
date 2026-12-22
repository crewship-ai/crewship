package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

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
