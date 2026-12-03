package sidecar

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func askPersonCall(t *testing.T, s *Server, arguments string) memoryMCPToolCallResult {
	t.Helper()
	body := `{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"ask_person","arguments":` + arguments + `}}`
	w := notifyTestRequest(s, strings.NewReader(body), "agent-token")
	var got struct {
		Result memoryMCPToolCallResult `json:"result"`
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &got) != nil || len(got.Result.Content) != 1 {
		t.Fatalf("ask_person did not answer as an MCP tool result: %d %s", w.Code, w.Body.String())
	}
	return got.Result
}

func TestAskPersonIsAdvertisedOnTheNotifyServer(t *testing.T) {
	s := newRoutineMCPTestServer(t, nil)
	w := notifyTestRequest(s, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`), "")
	var envelope struct {
		Result struct {
			Tools []memoryMCPToolDescriptor `json:"tools"`
		} `json:"result"`
	}
	if json.Unmarshal(w.Body.Bytes(), &envelope) != nil {
		t.Fatalf("invalid catalog: %s", w.Body.String())
	}
	for _, tool := range envelope.Result.Tools {
		if tool.Name != askPersonToolName {
			continue
		}
		var schema struct {
			Type     string         `json:"type"`
			Required []string       `json:"required"`
			Props    map[string]any `json:"properties"`
		}
		if json.Unmarshal(tool.InputSchema, &schema) != nil || schema.Type != "object" || len(schema.Required) != 2 || schema.Props["options"] == nil || schema.Props["allow_other"] == nil {
			t.Fatalf("ask_person schema invalid: %s", tool.InputSchema)
		}
		if !strings.Contains(tool.Description, "END YOUR TURN") {
			t.Fatalf("description must tell the model to end its turn: %s", tool.Description)
		}
		return
	}
	t.Fatalf("ask_person missing from crewship-notify tools/list: %s", w.Body.String())
}

func TestAskPersonValidatesArgumentsForTheModel(t *testing.T) {
	long := strings.Repeat("x", 81)
	for _, tc := range []struct{ name, args, part string }{
		{"no question", `{"options":[{"label":"A"},{"label":"B"}]}`, "question required"},
		{"one option", `{"question":"Who?","options":[{"label":"A"}]}`, "between 2 and 6"},
		{"seven options", `{"question":"Who?","options":[{"label":"1"},{"label":"2"},{"label":"3"},{"label":"4"},{"label":"5"},{"label":"6"},{"label":"7"}]}`, "between 2 and 6"},
		{"empty label", `{"question":"Who?","options":[{"label":" "},{"label":"B"}]}`, "option 1 has no label"},
		{"long label", `{"question":"Who?","options":[{"label":"A"},{"label":"` + long + `"}]}`, "option 2 label is longer than 80"},
		{"duplicate", `{"question":"Who?","options":[{"label":"A"},{"label":" A"}]}`, "repeats the label"},
		{"two recommended", `{"question":"Who?","options":[{"label":"A","recommended":true},{"label":"B","recommended":true}]}`, "at most one"},
		{"bad shape", `[]`, "invalid arguments"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1) }))
			defer upstream.Close()
			s := newRoutineMCPTestServer(t, &IPCConfig{BaseURL: upstream.URL, Token: "ipc", WorkspaceID: "ws", CrewID: "crew", AgentID: "agent-1", AgentSlug: "scout", AgentToken: "agent-token"})
			got := askPersonCall(t, s, tc.args)
			if !got.IsError || !strings.Contains(got.Content[0].Text, tc.part) || calls.Load() != 0 {
				t.Fatalf("want refusal %q before any IPC call, got %+v (calls=%d)", tc.part, got, calls.Load())
			}
		})
	}
}

// The pause contract: the question is recorded as a TEXT escalation carrying
// the options, the call returns at once (no long poll on /wait), and the
// agent is told to end its turn and expect the answer as the next message.
func TestAskPersonRecordsTheQuestionAndEndsTheTurn(t *testing.T) {
	var created, waited atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/wait") {
			waited.Add(1)
			w.WriteHeader(500)
			return
		}
		if r.Method != "POST" || r.URL.Path != "/api/v1/internal/escalations" || r.Header.Get("X-Internal-Token") != "ipc" {
			t.Errorf("wrong create call: %s %s", r.Method, r.URL)
		}
		created.Add(1)
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if body["type"] != "TEXT" || body["reason"] != "Who should call the 12 SME loans?" || body["workspace_id"] != "ws" || body["crew_id"] != "crew" || body["actor_agent_id"] != "agent-1" || body["from_slug"] != "scout" {
			t.Errorf("unbound or wrong escalation body: %+v", body)
		}
		var meta askPersonMetadata
		if err := json.Unmarshal([]byte(body["metadata"]), &meta); err != nil || meta.Kind != "ask_person" || meta.Version != 1 || len(meta.Options) != 3 || !meta.Options[0].Recommended || meta.Options[1].Label != "Tomáš Krejčí" || !meta.AllowOther {
			t.Errorf("options not carried: %s", body["metadata"])
		}
		if !strings.Contains(body["context"], "1. Jana Nováková (recommended) — Owns SME collections") || !strings.Contains(body["context"], "Or answer in your own words.") {
			t.Errorf("Inbox context does not show the options: %q", body["context"])
		}
		w.WriteHeader(http.StatusCreated)
		io.WriteString(w, `{"escalation_id":"esc-1","status":"PENDING"}`)
	}))
	defer upstream.Close()
	s := newRoutineMCPTestServer(t, &IPCConfig{BaseURL: upstream.URL, Token: "ipc", WorkspaceID: "ws", CrewID: "crew", AgentID: "agent-1", AgentSlug: "scout", AgentToken: "agent-token"})
	got := askPersonCall(t, s, `{"question":" Who should call the 12 SME loans? ","options":[
		{"label":"Jana Nováková","description":"Owns SME collections","recommended":true},
		{"label":"Tomáš Krejčí","description":"Free on Monday and Tuesday"},
		{"label":"Split by region"}],"workspace_id":"spoofed"}`)
	if got.IsError {
		t.Fatalf("ask_person failed: %s", got.Content[0].Text)
	}
	var result map[string]any
	if err := json.Unmarshal([]byte(got.Content[0].Text), &result); err != nil {
		t.Fatal(err)
	}
	if result["status"] != "asked" || result["question_id"] != "esc-1" || result["end_turn"] != true || !strings.Contains(result["next"].(string), "next message in this chat") {
		t.Fatalf("agent not told to end its turn: %+v", result)
	}
	if created.Load() != 1 || waited.Load() != 0 {
		t.Fatalf("created=%d waited=%d; ask_person must not hold the turn open", created.Load(), waited.Load())
	}
}

func TestAskPersonPreservesUpstreamRefusalsAndOptOut(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		var meta askPersonMetadata
		_ = json.Unmarshal([]byte(body["metadata"]), &meta)
		if meta.AllowOther || strings.Contains(body["context"], "own words") {
			t.Errorf("allow_other=false not honoured: %+v", body)
		}
		w.WriteHeader(http.StatusBadRequest)
		io.WriteString(w, `{"error":"from_slug, reason, crew_id, workspace_id, chat_id required"}`)
	}))
	defer upstream.Close()
	s := newRoutineMCPTestServer(t, &IPCConfig{BaseURL: upstream.URL, Token: "ipc", WorkspaceID: "ws", CrewID: "crew", AgentID: "agent-1", AgentSlug: "scout", AgentToken: "agent-token"})
	got := askPersonCall(t, s, `{"question":"Which?","options":[{"label":"A"},{"label":"B"}],"allow_other":false}`)
	if !got.IsError || !strings.Contains(got.Content[0].Text, "chat_id required") {
		t.Fatalf("upstream refusal hidden: %+v", got)
	}
}
