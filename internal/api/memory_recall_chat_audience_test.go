package api

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/episodic"
)

// An agent answers many people. What it said in one person's chat must not
// come back through memory recall, for the next person's run or for a crew
// member searching the crew's memory.
func TestMemoryRecallLeavesPersonalChatTextOut(t *testing.T) {
	db := setupTestDB(t)
	author := seedTestUser(t, db)
	ws := seedTestWorkspace(t, db, author)
	seedRecallChatText(t, db, ws, author)
	// Only what proves to come from everybody's work is recalled.
	want := "crew-note mission-reply routine-reply"

	for _, q := range []episodic.Query{
		{Scope: episodic.ScopeOwn, AgentID: "rc-agent"},
		{Scope: episodic.ScopeCrewShared, CrewID: "rc-crew"},
	} {
		q.WorkspaceID, q.QueryText, q.K = ws, "zebra", 20
		hits, err := episodic.HybridRecall(context.Background(), db, nil, q)
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]bool{}
		for _, h := range hits {
			got[h.EntryID] = true
		}
		for _, id := range strings.Fields(want) {
			if !got[id] {
				t.Errorf("%s: %s missing from recall", q.Scope, id)
			}
		}
		if len(got) != len(strings.Fields(want)) {
			t.Errorf("%s: recalled %v, want only %s", q.Scope, got, want)
		}
	}

	h := NewMemoryHybridSearchHandler(db, newTestLogger())
	h.SetEmbedder(stubHybridEmbedder{})
	req := withWorkspaceUser(httptest.NewRequest(http.MethodPost, "/api/v1/memory/search",
		strings.NewReader(`{"query":"zebra","scope":"crew_shared","crew_id":"rc-crew","limit":20}`)), "rc-reader", ws, "VIEWER")
	rr := httptest.NewRecorder()
	h.Search(rr, req)
	if rr.Code != http.StatusForbidden || strings.Contains(rr.Body.String(), "zebra") {
		t.Errorf("a viewer searches the crew memory: %d %s", rr.Code, rr.Body.String())
	}
	req = withWorkspaceUser(httptest.NewRequest(http.MethodPost, "/api/v1/memory/search",
		strings.NewReader(`{"query":"zebra","scope":"crew_shared","crew_id":"rc-crew","limit":20}`)), author, ws, "OWNER")
	execOrFatal(t, db, `INSERT INTO crew_members(id,crew_id,user_id) VALUES('rc-cm-author','rc-crew',?)`, author)
	rr = httptest.NewRecorder()
	h.Search(rr, req)
	if rr.Code != http.StatusOK || strings.Contains(rr.Body.String(), "personal-reply") || !strings.Contains(rr.Body.String(), "crew-note") {
		t.Errorf("crew memory search = %d %s", rr.Code, rr.Body.String())
	}
}

func seedRecallChatText(t *testing.T, db *sql.DB, ws, author string) {
	t.Helper()
	execOrFatal(t, db, `INSERT INTO users(id,email,full_name) VALUES('rc-reader','rc-reader@example.com','Reader')`)
	execOrFatal(t, db, `INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('rc-m',?,'rc-reader','VIEWER')`, ws)
	execOrFatal(t, db, `INSERT INTO crews(id,workspace_id,name,slug) VALUES('rc-crew',?,'Crew','rc-crew')`, ws)
	execOrFatal(t, db, `INSERT INTO crew_members(id,crew_id,user_id) VALUES('rc-cm','rc-crew','rc-reader')`)
	execOrFatal(t, db, `INSERT INTO agents(id,workspace_id,crew_id,name,slug) VALUES('rc-agent',?,'rc-crew','Agent','rc-agent')`, ws)
	execOrFatal(t, db, `INSERT INTO chats(id,workspace_id,agent_id,created_by,visibility) VALUES('rc-private',?,'rc-agent',?,'private')`, ws, author)
	execOrFatal(t, db, `INSERT INTO chats(id,workspace_id,agent_id,visibility,origin) VALUES('rc-routine',?,'rc-agent','private','ROUTINE')`, ws)
	execOrFatal(t, db, `INSERT INTO missions(id,workspace_id,crew_id,lead_agent_id,trace_id,title,authored_via,created_by_user_id,created_at) VALUES
		('rc-mission',?,'rc-crew','rc-agent','rc-trace','Mission','user_api',?,'2099-01-01T00:00:00Z'),
		('rc-unsaid',?,'rc-crew','rc-agent','rc-trace-2','Mission',NULL,NULL,'2099-01-01T00:00:00Z')`, ws, author, ws)
	shared := seedSharedChat(t, db, ws)
	for _, e := range []struct{ id, kind, chat string }{
		{"personal-reply", "chat.agent_response", "rc-private"},
		{"personal-output", "exec.output_chunk", "rc-private"},
		{"deleted-reply", "chat.agent_response", "rc-gone"},
		{"unsaid-routine-reply", "chat.agent_response", "rc-routine"},
		{"routine-reply", "chat.agent_response", shared},
		{"mission-reply", "chat.agent_response", "rc-mission"},
		{"unsaid-mission-reply", "chat.agent_response", "rc-unsaid"},
		{"no-chat", "exec.output_chunk", ""},
		{"unsaid-note", "summary.generated", ""},
		{"crew-note", "summary.generated", shared},
	} {
		execOrFatal(t, db, `INSERT INTO journal_entries(id,workspace_id,crew_id,agent_id,ts,entry_type,actor_type,summary,payload,refs) VALUES(?,?,'rc-crew','rc-agent',?,?,'agent',?,'{}',json_object('chat_id',?))`,
			e.id, ws, time.Now().UTC().Format("2006-01-02T15:04:05.000Z"), e.kind, "zebra "+e.id, e.chat)
	}
	execOrFatal(t, db, `UPDATE journal_entries SET payload='{"pipeline_id":"rc-routine"}' WHERE id IN ('crew-note','unsaid-note')`)
}
