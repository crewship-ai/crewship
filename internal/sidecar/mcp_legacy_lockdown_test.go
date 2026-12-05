package sidecar

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// The legacy gateway routes (/mcp/tools, /mcp/call, /mcp/status) used to
// answer any process in the crew container. They now require the acting
// agent's token, and disappear entirely when the v1 gateway is on.

func legacyRequest(t *testing.T, h http.Handler, method, path, token, body string) int {
	t.Helper()
	req := httptest.NewRequest(method, "http://127.0.0.1:9119"+path, strings.NewReader(body))
	req.RemoteAddr = "127.0.0.1:40000"
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w.Code
}

func TestMCPLegacyRoutes_RequireActingIdentity(t *testing.T) {
	h := newGatewayHarness(t, func(c *ServerConfig) { c.MCPGatewayV1 = false })
	handler := h.s.buildHandler(nil)
	routes := []struct{ method, path, body string }{
		{http.MethodGet, "/mcp/tools", ""},
		{http.MethodPost, "/mcp/call", `{"server":"s","tool":"t"}`},
		{http.MethodGet, "/mcp/status", ""},
	}
	for _, rt := range routes {
		for name, tok := range map[string]string{"missing": "", "forged": "agtv2.forged"} {
			if code := legacyRequest(t, handler, rt.method, rt.path, tok, rt.body); code != http.StatusUnauthorized {
				t.Errorf("%s %s with %s token: status %d, want 401", rt.method, rt.path, name, code)
			}
		}
	}
	valid := h.token("agent-a", "run-1")
	if code := legacyRequest(t, handler, http.MethodGet, "/mcp/tools", valid, ""); code != http.StatusOK {
		t.Errorf("/mcp/tools with a valid run token: %d, want 200", code)
	}
	if code := legacyRequest(t, handler, http.MethodGet, "/mcp/status", valid, ""); code != http.StatusOK {
		t.Errorf("/mcp/status with a valid run token: %d, want 200", code)
	}
	// Authenticated but no legacy gateway configured: the handler's own 503.
	if code := legacyRequest(t, handler, http.MethodPost, "/mcp/call", valid, `{"server":"s","tool":"t"}`); code != http.StatusServiceUnavailable {
		t.Errorf("/mcp/call with a valid run token: %d, want 503", code)
	}
	// The boot agent's per-agent token is an acting identity too.
	if code := legacyRequest(t, handler, http.MethodGet, "/mcp/tools", h.s.ipc.AgentToken, ""); code != http.StatusOK {
		t.Errorf("/mcp/tools with the boot agent token: %d, want 200", code)
	}
}

func TestMCPLegacyRoutes_GoneWhenV1On(t *testing.T) {
	h := newGatewayHarness(t)
	handler := h.s.buildHandler(nil)
	valid := h.token("agent-a", "run-1")
	for _, rt := range []struct{ method, path string }{
		{http.MethodGet, "/mcp/tools"}, {http.MethodPost, "/mcp/call"}, {http.MethodGet, "/mcp/status"},
	} {
		if code := legacyRequest(t, handler, rt.method, rt.path, valid, `{"server":"s","tool":"t"}`); code != http.StatusNotFound {
			t.Errorf("%s %s with v1 on: %d, want 404", rt.method, rt.path, code)
		}
	}
}

// The legacy gateway no longer drops an audit entry when its queue is full:
// after a bounded wait the entry is delivered synchronously instead.
func TestMCPLegacyGateway_FullAuditQueueDoesNotDrop(t *testing.T) {
	var (
		mu  sync.Mutex
		got []map[string]any
	)
	audit := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		got = append(got, body)
		mu.Unlock()
		w.WriteHeader(http.StatusCreated)
	}))
	defer audit.Close()
	g := &MCPGateway{
		ipc:          &IPCConfig{BaseURL: audit.URL, Token: "t", WorkspaceID: "ws", AgentID: "a"},
		logger:       newTestLogger(),
		auditCh:      make(chan auditEntry), // no worker: always "full"
		auditHTTP:    &http.Client{Timeout: 5 * time.Second},
		auditBaseURL: audit.URL,
		shutdownCh:   make(chan struct{}),
	}
	start := time.Now()
	g.enqueueAudit(auditEntry{serverID: "srv", serverName: "s", toolName: "tool", status: "success"})
	if time.Since(start) < legacyAuditEnqueueWait {
		t.Fatal("full queue did not wait before falling back")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 1 || got[0]["tool_name"] != "tool" {
		t.Fatalf("audit entry dropped on a full queue: %v", got)
	}
}
