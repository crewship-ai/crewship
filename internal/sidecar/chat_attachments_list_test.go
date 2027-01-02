package sidecar

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/crewship-ai/crewship/internal/auth/internaltoken"
)

// GET /attachments forwards the caller's own run proof and identity, plus only
// the search and page parameters, and passes the server's answer through
// unchanged. A caller without a verified run token never reaches the server,
// and a malformed page parameter is refused before it does.
func TestChatAttachmentListForwardsRunProofAndPage(t *testing.T) {
	s, key := newRunIdentityServer(t)
	s.ipc.Token = "synthetic-crew-ipc"
	token := internaltoken.DeriveAgentRunToken(key, "ws-1", "agent-peer", "list-run")
	var calls atomic.Int32
	const answer = `{"scope":"chat","attachments":[],"total":0}`
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		q := r.URL.Query()
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/internal/agent-attachments" ||
			r.Header.Get("X-Internal-Token") != "synthetic-crew-ipc" || r.Header.Get("X-Crewship-Run-Token") != token ||
			q.Get("workspace_id") != "ws-1" || q.Get("agent_id") != "agent-peer" || q.Get("run_id") != "list-run" {
			t.Errorf("request lost the run's identity: %s %s", r.Method, r.URL.String())
		}
		if q.Get("q") != "apartment" || q.Get("limit") != "20" || q.Get("offset") != "40" || q.Has("chat_id") {
			t.Errorf("forwarded query = %v", q)
		}
		_, _ = w.Write([]byte(answer))
	}))
	defer host.Close()
	s.ipc.BaseURL = host.URL

	list := func(query, bearer string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/attachments"+query, nil)
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		rec := httptest.NewRecorder()
		s.handleChatAttachmentList(rec, req)
		return rec
	}
	// chat_id and agent_id from the caller are dropped: the server takes the
	// chat from the run's start and the agent from the token.
	rec := list("?q=+apartment+&limit=20&offset=40&chat_id=other-chat&agent_id=someone", token)
	if rec.Code != http.StatusOK || rec.Body.String() != answer {
		t.Fatalf("server answer not forwarded: %d %s", rec.Code, rec.Body.String())
	}
	if rec := list("", "forged"); rec.Code != http.StatusForbidden {
		t.Fatalf("forged token: %d", rec.Code)
	}
	if rec := list("", ""); rec.Code != http.StatusForbidden {
		t.Fatalf("no token: %d", rec.Code)
	}
	// A search over 200 bytes or not valid UTF-8 is refused here too.
	for _, bad := range []string{"?limit=x", "?offset=-1", "?limit=1e3", "?q=" + strings.Repeat("a", 201), "?q=%FF%FEplan"} {
		if rec := list(bad, token); rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: %d", bad, rec.Code)
		}
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("server reached %d times, want 1 (only the verified call)", got)
	}
}
