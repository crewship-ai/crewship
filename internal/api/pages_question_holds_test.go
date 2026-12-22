package api

import (
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/tsformat"
)

// Deleting the message, or the whole chat, does not end the hold on the run
// that answers it, on work handed on from it, or on a routine it started.
func TestAskInChat_HoldOutlivesTheMessage(t *testing.T) {
	remove := map[string]func(*testing.T, *handOnFixture){
		"the message": func(t *testing.T, f *handOnFixture) {
			mustExec(t, f.h.db, `DELETE FROM conversation_messages WHERE id IN ('msg-a','msg-x')`)
		},
		"the chat": func(t *testing.T, f *handOnFixture) {
			mustExec(t, f.h.db, `DELETE FROM chats WHERE id IN ('chat-a','chat-x')`)
		},
	}
	for name, remove := range remove {
		for _, about := range []bool{true, false} {
			t.Run(name+map[bool]string{true: ", a question", false: ", attached to be worked on"}[about], func(t *testing.T) {
				f := newHandOnFixture(t)
				f.question(t, "a", f.pageID)
				if !about {
					mustExec(t, f.h.db, `INSERT INTO artifact_message_refs(message_id,workspace_id,human_user_id,chat_id,page_id,created_at) VALUES('msg-a',?,'insider','chat-a',?,?)`, f.ws, f.pageID, tsformat.Format(time.Now()))
				}
				held := func(agent, run string) bool {
					t.Helper()
					on, err := f.h.pageQuestionLive(t.Context(), f.ws, f.crew, agent, run, f.pageID)
					if err != nil {
						t.Fatal(err)
					}
					return on
				}
				f.handOn(t, "a", "chat-a", "first", f.agent, "lead-pages", "b")
				origin := f.origin(t, `SELECT chat_origin_id FROM assignments WHERE task=?`, "from a")
				remove(t, f)
				if n := pageAuthorityCount(t, f.h.db, `SELECT COUNT(*) FROM craft_agent_message_documents`); n != 0 {
					t.Fatalf("%d message records left", n)
				}
				if got := held("first", ""); got != about {
					t.Errorf("the answering run: held %v", got)
				}
				f.as("first").end(t, "a")
				if got := held(f.agent, "b"); got != about {
					t.Errorf("work handed on: held %v", got)
				}
				if got, err := f.h.pageQuestionRoutine(t.Context(), f.ws, origin, "", f.pageID); err != nil || got != about {
					t.Errorf("a routine: held %v, %v", got, err)
				}
				f.end(t, "b")
				if held(f.agent, "") || held("first", "") {
					t.Error("held after the work ended")
				}
			})
		}
	}
}

// Deleting a page, its workspace or a chat without a question is not disturbed
// by the record that is kept.
func TestPageQuestionHoldsGoWithTheirPage(t *testing.T) {
	f := newHandOnFixture(t)
	f.question(t, "a", f.pageID)
	f.question(t, "x", "")
	mustExec(t, f.h.db, `DELETE FROM chats WHERE id IN ('chat-a','chat-x')`)
	if n := pageAuthorityCount(t, f.h.db, `SELECT COUNT(*) FROM page_question_holds`); n != 1 {
		t.Fatalf("%d records, want the question's only", n)
	}
	mustExec(t, f.h.db, `DELETE FROM pages WHERE id=?`, f.pageID)
	if n := pageAuthorityCount(t, f.h.db, `SELECT COUNT(*) FROM page_question_holds`); n != 0 {
		t.Fatalf("%d records left", n)
	}
}
