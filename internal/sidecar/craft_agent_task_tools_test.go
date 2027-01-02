package sidecar

import (
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/auth/internaltoken"
)

// The task's calls go to the same host endpoint as a chat's, under the task's
// own run token; a tool that is not its own never leaves the container.
func TestCraftAgentTaskToolsForwardToTheHost(t *testing.T) {
	s, key := newRunIdentityServer(t)
	token := internaltoken.DeriveAgentRunToken(key, "ws-1", "agent-boot", "run-boot")
	s.ipc.Token = "synthetic-native-ipc"
	calls := 0
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "run-status") {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		calls++
		raw, _ := io.ReadAll(r.Body)
		if r.URL.Path != craftAgentToolsHostPath || r.Header.Get("Authorization") != "Bearer "+token || !strings.Contains(string(raw), `"op":"call"`) || !strings.Contains(string(raw), `"tool":"replace_text"`) {
			t.Errorf("%s %s", r.URL.Path, raw)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"saved","version":2}`)
	}))
	defer host.Close()
	s.ipc.BaseURL = host.URL
	call := func(bearer, method, params string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/mcp/craft-native?tools=document", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"`+method+`","params":`+params+`}`))
		r.Header.Set("Authorization", "Bearer "+bearer)
		w := httptest.NewRecorder()
		s.handleNativeCraftMCP(w, r)
		return w
	}
	if w := call(token, "tools/list", `{}`); w.Code != 200 || !strings.Contains(w.Body.String(), `"craft_call"`) || strings.Contains(w.Body.String(), `"craft_apply"`) || strings.Contains(w.Body.String(), `"craft_create"`) {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	failed, body := documentCreateMCPResult(t, call(token, "tools/call", `{"name":"craft_call","arguments":{"tool":"replace_text","base_version":1,"request_id":"r","params":{"find":"BETA-2","replace":"SAM-9"}}}`))
	if failed || !strings.Contains(string(body), `"saved"`) || calls != 1 {
		t.Fatalf("%v %s, %d calls", failed, body, calls)
	}
	for _, name := range []string{"craft_create", "craft_apply", "other"} {
		if failed, _ := documentCreateMCPResult(t, call(token, "tools/call", `{"name":"`+name+`","arguments":{}}`)); !failed {
			t.Fatal("accepted", name)
		}
	}
	if calls != 1 {
		t.Fatal("a tool the task does not have reached the host")
	}
	if w := call("agtv2.invalid", "tools/list", `{}`); w.Code != http.StatusForbidden {
		t.Fatal("without a live task", w.Code)
	}
}

// A handed-over document has the chat's tools except the one that makes
// another document.
func TestCraftAgentTaskCatalog(t *testing.T) {
	var names []string
	for _, tool := range craftAgentTaskCatalog() {
		names = append(names, tool.Name)
		if tool.Name == "craft_call" && !strings.Contains(tool.Description, "proposed") {
			t.Fatal("craft_call does not explain a proposal")
		}
	}
	slices.Sort(names)
	if !slices.Equal(names, []string{"craft_call", "craft_documents", "craft_tools", "craft_undo"}) {
		t.Fatal(names)
	}
}
