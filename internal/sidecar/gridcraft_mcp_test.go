package sidecar

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/crewship-ai/crewship/internal/auth/internaltoken"
)

func TestGridCraftMCPRoutesRequestsThroughRunAuthority(t *testing.T) {
	checkHostedCraftMCPRunAuthority(t, "gridcraft", gridCraftMCPHostPath, func(s *Server) { s.ipc.GridCraftMCPEnabled = true })
}

func TestWordCraftMCPRoutesRequestsThroughRunAuthority(t *testing.T) {
	checkHostedCraftMCPRunAuthority(t, "wordcraft", wordCraftMCPHostPath, func(s *Server) { s.ipc.WordCraftMCPEnabled = true })
}

func checkHostedCraftMCPRunAuthority(t *testing.T, application, hostPath string, enable func(*Server)) {
	t.Helper()
	s, key := newRunIdentityServer(t)
	s.ipc.CraftSheetEnabled = true
	s.ipc.Token = "test-ipc"
	token := internaltoken.DeriveAgentRunToken(key, "ws-1", "agent-boot", "run-boot")
	var forwarded atomic.Int32
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Listing the retained Sheet fallback also sends its existing asynchronous prewarm.
		if r.URL.Path == "/api/v1/internal/craft-native/chat-run" {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		forwarded.Add(1)
		if r.Method != http.MethodPost || r.URL.Path != hostPath ||
			bearerToken(r) != token || r.Header.Get("X-Internal-Token") != "test-ipc" ||
			r.Header.Get(actingAgentSlugHeader) != "boot" || r.Header.Get("X-Invocation-Id") != "" {
			t.Error("the host request did not preserve trusted run authority")
		}
		var req memoryMCPRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error("the host did not receive an MCP request")
			return
		}
		switch req.Method {
		case "initialize":
			w.Header().Set("Mcp-Session-Id", "host-session")
			writeJSONResponse(w, http.StatusOK, memoryMCPResponse{
				JSONRPC: "2.0", ID: req.ID, Result: json.RawMessage(`{"serverInfo":{"name":"` + application + `"}}`),
			})
		case "tools/list":
			if r.Header.Get("Mcp-Session-Id") != "host-session" {
				t.Error("the host did not receive the MCP session")
			}
			writeJSONResponse(w, http.StatusOK, memoryMCPResponse{
				JSONRPC: "2.0", ID: req.ID, Result: json.RawMessage(`{"tools":[]}`),
			})
		default:
			t.Error("the sidecar forwarded a method outside the public surface")
		}
	}))
	defer host.Close()
	s.ipc.BaseURL = host.URL

	handler := s.buildHandler(NewProxy(ProxyConfig{CredStore: NewCredStore(), Allowlist: NewDomainAllowlist(nil), Logger: testLogger()}))
	request := func(method, body, auth, session, origin string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "http://127.0.0.1:9119/mcp/"+application, strings.NewReader(body))
		r.RemoteAddr = "127.0.0.1:12345"
		r.Header.Set("Authorization", "Bearer "+auth)
		r.Header.Set("Mcp-Session-Id", session)
		r.Header.Set("Origin", origin)
		r.Header.Set(actingAgentSlugHeader, "spoofed")
		r.Header.Set("X-Invocation-Id", "spoofed")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}
	const initialize = `{"jsonrpc":"2.0","id":1,"method":"initialize"}`
	if w := request(http.MethodPost, initialize, token, "", ""); w.Code != http.StatusForbidden {
		t.Fatalf("disabled endpoint returned %d", w.Code)
	}
	enable(s)
	for _, tc := range []struct {
		name, auth, origin string
	}{
		{name: "missing token"},
		{name: "invalid token", auth: "agtv2.invalid"},
		{name: "browser origin", auth: token, origin: "https://example.test"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if w := request(http.MethodPost, initialize, tc.auth, "", tc.origin); w.Code != http.StatusForbidden {
				t.Fatalf("refused request returned %d", w.Code)
			}
		})
	}
	if w := request(http.MethodGet, "", token, "", ""); w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("stream request returned %d", w.Code)
	}
	if w := request(http.MethodPost, `{"jsonrpc":"2.0","method":"notifications/initialized"}`, token, "host-session", ""); w.Code != http.StatusAccepted || w.Body.Len() != 0 {
		t.Fatalf("notification returned %d %s", w.Code, w.Body.String())
	}
	if w := request(http.MethodPost, `{"jsonrpc":"2.0","id":1,"method":"crewship.apply"}`, token, "", ""); !strings.Contains(w.Body.String(), `"code":-32601`) {
		t.Fatalf("host-only method returned %s", w.Body.String())
	}
	if forwarded.Load() != 0 {
		t.Fatal("a refused or locally handled request reached the host")
	}
	if w := request(http.MethodPost, initialize, token, "", ""); w.Code != http.StatusOK || w.Header().Get("Mcp-Session-Id") != "host-session" {
		t.Fatalf("initialize returned %d %s", w.Code, w.Body.String())
	}
	if w := request(http.MethodPost, `{"jsonrpc":"2.0","id":"list","method":"tools/list"}`, token, "host-session", ""); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"id":"list","result":{"tools":[]}`) {
		t.Fatalf("tools/list returned %d %s", w.Code, w.Body.String())
	}
	if w, _ := listCraftSheetTools(t, s, token); !strings.Contains(w.Body.String(), `"craft_sheet_read"`) {
		t.Fatal("the read pilot removed the legacy Sheet fallback")
	}
}
