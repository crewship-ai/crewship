package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// The offset reaches crewshipd only when the caller sent one: without it
// crewshipd answers with the newest lines.
func TestAgentLogsForwardAnOffsetOnlyWhenAsked(t *testing.T) {
	var query string
	sock := newUnixIPCServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/agents/px-agent/logs" {
			query = r.URL.RawQuery
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"logs": []string{"x"}})
	}))
	h, userID, wsID, crewID, agentID := covProxyRig(t, sock)
	crew := "crew_id=" + crewID
	for _, tc := range []struct {
		handler     http.HandlerFunc
		asked, sent string
	}{
		{h.AgentLogs, "", crew + "&limit=100"},
		{h.AgentLogs, "?limit=2000", crew + "&limit=500"},
		{h.AgentLogs, "?offset=0", crew + "&limit=100&offset=0"},
		{h.AgentLogs, "?limit=5&offset=10", crew + "&limit=5&offset=10"},
		{h.AgentDebug, "", crew + "&limit=50"},
	} {
		query = "not asked"
		req := httptest.NewRequest("GET", "/x"+tc.asked, nil)
		req.SetPathValue("agentId", agentID)
		rr := httptest.NewRecorder()
		tc.handler(rr, withWorkspaceUser(req, userID, wsID, "OWNER"))
		if rr.Code != http.StatusOK || query != tc.sent {
			t.Errorf("%q: status %d, crewshipd was asked %q, want %q", tc.asked, rr.Code, query, tc.sent)
		}
	}
}
