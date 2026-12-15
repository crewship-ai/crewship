package sidecar

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/crewship-ai/crewship/internal/auth/internaltoken"
)

// GET /attachment/{id} forwards the caller's own run proof and identity to
// the server, never one it chose, and passes the server's answer through
// unchanged. A caller without a verified run token never reaches the server.
func TestChatAttachmentReadForwardsRunProof(t *testing.T) {
	s, key := newRunIdentityServer(t)
	s.ipc.Token = "synthetic-crew-ipc"
	token := internaltoken.DeriveAgentRunToken(key, "ws-1", "agent-peer", "attach-run")
	var calls atomic.Int32
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		q := r.URL.Query()
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/internal/agent-attachments/att-1" ||
			r.Header.Get("X-Internal-Token") != "synthetic-crew-ipc" || r.Header.Get("X-Crewship-Run-Token") != token ||
			q.Get("workspace_id") != "ws-1" || q.Get("agent_id") != "agent-peer" || q.Get("run_id") != "attach-run" {
			t.Errorf("request lost the run's identity: %s %s", r.Method, r.URL.String())
		}
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":"Attachment not found"}`))
	}))
	defer host.Close()
	s.ipc.BaseURL = host.URL

	read := func(id, bearer string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/attachment/"+id, nil)
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		rec := httptest.NewRecorder()
		s.handleChatAttachmentRead(rec, req)
		return rec
	}
	if rec := read("att-1", token); rec.Code != http.StatusNotFound || rec.Body.String() != `{"error":"Attachment not found"}` {
		t.Fatalf("server answer not forwarded: %d %s", rec.Code, rec.Body.String())
	}
	if rec := read("att-1", "forged"); rec.Code != http.StatusForbidden {
		t.Fatalf("forged token: %d", rec.Code)
	}
	if rec := read("att-1", ""); rec.Code != http.StatusForbidden {
		t.Fatalf("no token: %d", rec.Code)
	}
	for _, bad := range []string{"..", "a%2Fb", "a\\b", "a%3Fb", "a&b"} {
		if rec := read(bad, token); rec.Code != http.StatusBadRequest && rec.Code != http.StatusForbidden {
			t.Fatalf("id %q: %d", bad, rec.Code)
		}
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("server reached %d times, want 1 (only the verified call)", got)
	}
}

// GET /attachment/{id}/content streams the server's bytes through unchanged,
// larger than any buffered IPC reply, with the size and digest headers the
// CLI checks, and carries the same run proof as the read.
func TestChatAttachmentContentStreamsWithRunProof(t *testing.T) {
	s, key := newRunIdentityServer(t)
	s.ipc.Token = "synthetic-crew-ipc"
	token := internaltoken.DeriveAgentRunToken(key, "ws-1", "agent-peer", "attach-run")
	payload := bytes.Repeat([]byte{0x50, 0x4b, 0x03, 0x04, 0xff}, 3<<20) // 15 MiB, over the 10 MiB IPC read cap
	var calls atomic.Int32
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		q := r.URL.Query()
		if r.URL.Path != "/api/v1/internal/agent-attachments/att-1/content" ||
			r.Header.Get("X-Internal-Token") != "synthetic-crew-ipc" || r.Header.Get("X-Crewship-Run-Token") != token ||
			q.Get("workspace_id") != "ws-1" || q.Get("agent_id") != "agent-peer" || q.Get("run_id") != "attach-run" {
			t.Errorf("request lost the run's identity: %s", r.URL.String())
		}
		w.Header().Set("X-Crewship-Attachment-Size", "15728640")
		w.Header().Set("X-Crewship-Attachment-Sha256", "abc")
		w.Header().Set("Set-Cookie", "must-not-pass=1")
		_, _ = w.Write(payload)
	}))
	defer host.Close()
	s.ipc.BaseURL = host.URL

	get := func(bearer string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/attachment/att-1/content", nil)
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		rec := httptest.NewRecorder()
		s.handleChatAttachmentContent(rec, req)
		return rec
	}
	rec := get(token)
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), payload) {
		t.Fatalf("stream: %d, %d bytes, want %d", rec.Code, rec.Body.Len(), len(payload))
	}
	if rec.Header().Get("X-Crewship-Attachment-Size") != "15728640" || rec.Header().Get("X-Crewship-Attachment-Sha256") != "abc" {
		t.Errorf("check headers not forwarded: %v", rec.Header())
	}
	if rec.Header().Get("Set-Cookie") != "" {
		t.Errorf("an unlisted header was forwarded")
	}
	if rec := get("forged"); rec.Code != http.StatusForbidden {
		t.Fatalf("forged token: %d", rec.Code)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("server reached %d times, want 1", got)
	}
}
