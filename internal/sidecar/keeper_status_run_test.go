package sidecar

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/crewship-ai/crewship/internal/auth/internaltoken"
)

// The poll names the run that asks, taken from its token, so the server can tell
// it from another run of the same agent.
func TestKeeperStatusNamesTheCallingRun(t *testing.T) {
	c := newCaptureCrewshipd(t, http.StatusOK, map[string]any{"id": "kr_abc123", "decision": "ALLOW"})
	s, key := newRunIdentityServer(t)
	s.ipc.BaseURL, s.ipc.Token = c.server.URL, "test-token"
	r := httptest.NewRequest(http.MethodGet, "/keeper/request/kr_abc123?run_id=spoofed-run", nil)
	r.Header.Set("Authorization", "Bearer "+internaltoken.DeriveAgentRunToken(key, "ws-1", "agent-boot", "run-boot"))
	w := httptest.NewRecorder()
	s.handleKeeperRequestStatus(w, r)
	got, err := url.ParseQuery(c.query)
	if err != nil || w.Code != http.StatusOK || got.Get("agent_id") != "agent-boot" || len(got["run_id"]) != 1 || got.Get("run_id") != "run-boot" {
		t.Errorf("%d asked with %q %v", w.Code, c.query, err)
	}
}
