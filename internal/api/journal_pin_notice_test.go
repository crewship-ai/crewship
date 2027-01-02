package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A pin on text from a person's chat is kept, and the reply says it stays there.
func TestSetPriorityTellsThatChatTextStaysInItsChat(t *testing.T) {
	db := setupTestDB(t)
	owner := seedTestUser(t, db)
	ws := seedTestWorkspace(t, db, owner)
	execOrFatal(t, db, `INSERT INTO agents(id,workspace_id,name,slug) VALUES('pn-agent',?,'Agent','pn-agent')`, ws)
	execOrFatal(t, db, `INSERT INTO chats(id,workspace_id,agent_id,created_by) VALUES('pn-person',?,'pn-agent',?)`, ws, owner)
	execOrFatal(t, db, `INSERT INTO chats(id,workspace_id,agent_id,origin) VALUES('pn-cron',?,'pn-agent','CRON')`, ws)
	execOrFatal(t, db, `INSERT INTO journal_entries(id,workspace_id,entry_type,actor_type,summary,refs) VALUES
		('e-person',?,'chat.agent_response','agent','said','{"chat_id":"pn-person"}'),('e-cron',?,'chat.agent_response','agent','said','{"chat_id":"pn-cron"}'),('e-other',?,'mission.comment','agent','note','{}')`, ws, ws, ws)
	h := NewJournalHandler(db, newTestLogger(), noopEmitter{})
	for _, tc := range []struct {
		id, priority string
		notice       bool
	}{{"e-person", "pin", true}, {"e-person", "permanent", true}, {"e-person", "normal", false}, {"e-cron", "pin", false}, {"e-other", "pin", false}} {
		req := withWorkspaceUser(httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"priority":"`+tc.priority+`"}`)), owner, ws, "OWNER")
		req.SetPathValue("id", tc.id)
		rr := httptest.NewRecorder()
		h.SetPriority(rr, req)
		if rr.Code != http.StatusOK || strings.Contains(rr.Body.String(), `"notice"`) != tc.notice {
			t.Errorf("%s %s = %d %s, want notice=%v", tc.id, tc.priority, rr.Code, rr.Body, tc.notice)
		}
	}
}
