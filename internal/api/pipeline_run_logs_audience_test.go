package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A run's log shows journal entries under the audience the journal itself
// applies: what was said in a private chat stays with that chat's readers, the
// run's own lines stay visible to the workspace.
func TestRunLogs_ChatTextFollowsChatAudience(t *testing.T) {
	const marker = "PRIVATE-CHAT-TEXT-7731"
	db := setupTestDB(t)
	owner := seedTestUser(t, db)
	ws := seedTestWorkspace(t, db, owner)
	tokens := map[string]string{}
	for user, role := range map[string]string{"rl-author": "MEMBER", "rl-other": "MEMBER", "rl-viewer": "VIEWER", "rl-manager": "MANAGER", "rl-admin": "ADMIN"} {
		tokens[user] = seedRoleMemberToken(t, db, ws, user, role, strings.ReplaceAll(user, "-", "")+"runlogsaudience00000000")
	}
	execOrFatal(t, db, `INSERT INTO agents(id,workspace_id,name,slug) VALUES('rl-agent',?,'Agent','rl-agent')`, ws)
	execOrFatal(t, db, `INSERT INTO chats(id,workspace_id,agent_id,created_by,visibility) VALUES('rl-chat',?,'rl-agent','rl-author','private')`, ws)
	seedRunsPipeline(t, db, ws, "rl-pipeline", "rl-pipeline")
	seedRunRow(t, db, ws, "rl-pipeline", "rl-pipeline", "rl-run", "completed")
	execOrFatal(t, db, `UPDATE pipeline_runs SET invoking_user_id=? WHERE id='rl-run'`, owner)
	seedRunLogEntry(t, db, "rl-step", ws, "rl-run", "2026-01-01T00:00:01Z", "info", "step finished")
	for id, link := range map[string]struct{ trace, payload string }{
		"rl-by-trace":   {"rl-run", `{}`},
		"rl-by-payload": {"", `{"run_id":"rl-run"}`},
	} {
		execOrFatal(t, db, `INSERT INTO journal_entries(id,workspace_id,ts,entry_type,actor_type,summary,payload,refs,trace_id)
			VALUES(?,?,'2026-01-01T00:00:02Z','chat.agent_response','agent',?,?,'{"chat_id":"rl-chat"}',?)`, id, ws, marker+" "+id, link.payload, link.trace)
	}
	router, err := NewRouter(db, "this-is-a-32-char-test-secret-pad", newTestLogger())
	if err != nil {
		t.Fatal(err)
	}
	for user, sees := range map[string]bool{"rl-author": true, "rl-admin": true, "rl-other": false, "rl-viewer": false, "rl-manager": true} {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/workspaces/"+ws+"/pipeline-runs/rl-run/logs", nil)
		req.Header.Set("Authorization", "Bearer "+tokens[user])
		rr := httptest.NewRecorder()
		router.ServeHTTP(rr, req)
		body := rr.Body.String()
		if rr.Code != http.StatusOK || !strings.Contains(body, "step finished") {
			t.Errorf("%s: run log = %d %s", user, rr.Code, body)
		}
		for _, id := range []string{"rl-by-trace", "rl-by-payload"} {
			if got := strings.Contains(body, marker+" "+id); got != sees {
				t.Errorf("%s: chat text %s visible=%v, want %v", user, id, got, sees)
			}
		}
	}
}
