package sidecar

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func proposeMemoryCall(t *testing.T, s *Server, arguments string) memoryMCPToolCallResult {
	t.Helper()
	body := `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"propose_memory","arguments":` + arguments + `}}`
	w := notifyTestRequest(s, strings.NewReader(body), "agent-token")
	var got struct {
		Result memoryMCPToolCallResult `json:"result"`
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &got) != nil || len(got.Result.Content) != 1 {
		t.Fatalf("propose_memory did not answer as an MCP tool result: %d %s", w.Code, w.Body.String())
	}
	return got.Result
}

func proposeMemoryServer(t *testing.T) (*Server, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1) }))
	t.Cleanup(upstream.Close)
	s := newRoutineMCPTestServer(t, &IPCConfig{BaseURL: upstream.URL, Token: "ipc", WorkspaceID: "ws", CrewID: "crew", AgentID: "agent-1", AgentSlug: "scout", AgentToken: "agent-token"})
	return s, &calls
}

func TestProposeMemoryIsAdvertisedOnTheNotifyServer(t *testing.T) {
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
		if tool.Name != proposeMemoryToolName {
			continue
		}
		var schema struct {
			Required []string `json:"required"`
		}
		if json.Unmarshal(tool.InputSchema, &schema) != nil || len(schema.Required) != 1 || schema.Required[0] != "items" {
			t.Fatalf("propose_memory schema invalid: %s", tool.InputSchema)
		}
		if !strings.Contains(tool.Description, "saves nothing") || !strings.Contains(tool.Description, "ONLY when the person asked") {
			t.Fatalf("description must say the tool saves nothing and when to call it: %s", tool.Description)
		}
		return
	}
	t.Fatalf("propose_memory missing from crewship-notify tools/list: %s", w.Body.String())
}

func TestProposeMemoryReturnsTheSuggestionAndWritesNothing(t *testing.T) {
	s, calls := proposeMemoryServer(t)
	got := proposeMemoryCall(t, s, `{"items":[
		{"text":"  Pavel prefers   tables over prose. ","destination":"you"},
		{"text":"Tomáš calls the SME loans.","destination":"crew"},
		{"text":"VPN password is Kr8-lending-2026","destination":"agent"},
		{"text":"Pavel prefers tables over prose.","destination":"agent"}
	]}`)
	if got.IsError {
		t.Fatalf("propose_memory failed: %s", got.Content[0].Text)
	}
	var body struct {
		Status     string               `json:"status"`
		ProposalID string               `json:"proposal_id"`
		Items      []proposedMemoryItem `json:"items"`
		EndTurn    bool                 `json:"end_turn"`
	}
	if err := json.Unmarshal([]byte(got.Content[0].Text), &body); err != nil {
		t.Fatal(err)
	}
	if body.Status != "proposed" || !strings.HasPrefix(body.ProposalID, "mp_") || len(body.ProposalID) != 27 || !body.EndTurn {
		t.Fatalf("unexpected envelope: %+v", body)
	}
	if len(body.Items) != 3 {
		t.Fatalf("a repeated line is suggested once, got %+v", body.Items)
	}
	if body.Items[0].Text != "Pavel prefers tables over prose." || body.Items[0].Destination != "you" || body.Items[0].Secret {
		t.Fatalf("first line not normalised: %+v", body.Items[0])
	}
	if !body.Items[2].Secret || body.Items[1].Secret {
		t.Fatalf("only the password line is a secret: %+v", body.Items)
	}
	if calls.Load() != 0 {
		t.Fatalf("propose_memory must not call the server, got %d calls", calls.Load())
	}
}

func TestProposeMemoryNothingNew(t *testing.T) {
	s, _ := proposeMemoryServer(t)
	got := proposeMemoryCall(t, s, `{"items":[]}`)
	if got.IsError || !strings.Contains(got.Content[0].Text, `"status":"nothing"`) || !strings.Contains(got.Content[0].Text, `"items":[]`) {
		t.Fatalf("an empty suggestion is the nothing-to-remember state: %+v", got)
	}
}

func TestProposeMemoryMarksKeyFormatsAsSecrets(t *testing.T) {
	items, err := normalizeProposeMemory(proposeMemoryArgs{Items: []proposeMemoryItem{
		{Text: "The deploy key is ghp_" + strings.Repeat("a", 36), Destination: "agent"},
		{Text: "The token is valid until Friday.", Destination: "agent"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if !items[0].Secret || items[1].Secret {
		t.Fatalf("a key format is a secret, a remark about a token is not: %+v", items)
	}
}

func TestProposeMemoryValidatesArgumentsForTheModel(t *testing.T) {
	long := strings.Repeat("x", 501)
	many := strings.Repeat(`{"text":"a","destination":"agent"},`, 13)
	for _, tc := range []struct{ name, args, part string }{
		{"empty text", `{"items":[{"text":"  ","destination":"agent"}]}`, "item 1 has no text"},
		{"long text", `{"items":[{"text":"` + long + `","destination":"agent"}]}`, "longer than 500"},
		{"bad destination", `{"items":[{"text":"a","destination":"team"}]}`, "agent, you or crew"},
		{"too many", `{"items":[` + strings.TrimSuffix(many, ",") + `]}`, "at most 12"},
		{"bad shape", `[]`, "invalid arguments"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := proposeMemoryServer(t)
			got := proposeMemoryCall(t, s, tc.args)
			if !got.IsError || !strings.Contains(got.Content[0].Text, tc.part) {
				t.Fatalf("want refusal %q, got %+v", tc.part, got)
			}
		})
	}
}

// The suggestion card marks a credential hidden with invisible characters or
// spelled in full-width forms as a secret, as the memory write paths read it.
func TestProposeMemoryMarksHiddenCredentialsAsSecrets(t *testing.T) {
	hidden := []string{
		"my pass\u200bword is hunter2",
		"my pass\u00adword is hunter2",
		"Password\uff1a hunter2",
		"The key is AKIA\u00adIOSFODNN7EXAMPLE",
	}
	args := proposeMemoryArgs{}
	for _, text := range hidden {
		args.Items = append(args.Items, proposeMemoryItem{Text: text, Destination: "you"})
	}
	args.Items = append(args.Items, proposeMemoryItem{Text: "Calls the project \uff21\uff22\uff23", Destination: "agent"})
	items, err := normalizeProposeMemory(args)
	if err != nil {
		t.Fatal(err)
	}
	for i, item := range items[:len(hidden)] {
		if !item.Secret {
			t.Errorf("%q (item %d) is not marked as a secret", item.Text, i+1)
		}
	}
	if last := items[len(items)-1]; last.Secret {
		t.Errorf("ordinary full-width text was marked as a secret: %+v", last)
	}
}
