package main

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/crewship-ai/crewship/internal/cli/clitest"
)

// `crewship chat memory …` against the shapes of internal/api
// chat_memory_saves.go and the sidecar's propose_memory result.

const memChat = "c_mem123"

func memSavesPath() string {
	return "/api/v1/agents/" + cardAgentID + "/chats/" + memChat + "/memory-saves"
}

// memStub answers the agent lookup and a chat history holding one proposal
// (the tool's JSON wrapped in MCP text content, as the adapters persist it).
func memStub(t *testing.T, cmds ...*cobra.Command) *clitest.StubServer {
	t.Helper()
	stub := covSetupCli5(t)
	stub.OnGet("/api/v1/agents", clitest.JSONResponse(200, []map[string]any{{"id": cardAgentID, "slug": "atlas"}}))
	result, _ := json.Marshal(map[string]any{"status": "proposed", "proposal_id": "mp_abc", "end_turn": true, "items": []map[string]any{
		{"text": "The weekly report goes out on Mondays at 8:00.", "destination": "agent", "secret": false},
		{"text": "Pavel prefers tables over prose.", "destination": "you", "secret": false},
		{"text": "the VPN login (looks secret)", "destination": "agent", "secret": true},
	}})
	wrapped, _ := json.Marshal(map[string]any{"content": []map[string]any{{"type": "text", "text": string(result)}}})
	stub.OnGet("/api/v1/chats/"+memChat+"/messages", clitest.JSONResponse(200, map[string]any{"messages": []any{
		map[string]any{"id": "m1", "role": "user", "content": "Remember from this chat"},
		map[string]any{"id": "m2", "role": "assistant", "parts": []any{
			map[string]any{"type": "tool_call", "tool_name": "mcp__crewship-notify__propose_memory", "content": "{}"},
			map[string]any{"type": "tool_result", "content": string(wrapped)},
		}},
	}}))
	for _, c := range cmds {
		c := c
		if err := c.Flags().Set("agent", "atlas"); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Flags().Set("agent", "") })
	}
	return stub
}

func TestChatMemoryProposalCmd_NumbersTheLinesAndHidesSecrets(t *testing.T) {
	memStub(t)
	out := humanOut(t, func() error { return chatMemoryProposalCmd.RunE(chatMemoryProposalCmd, []string{memChat}) })
	for _, want := range []string{"mp_abc", "1. [agent] The weekly report", "2. [you] Pavel prefers", "3. [agent] (looks like a secret"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "VPN login") {
		t.Errorf("a secret line was printed:\n%s", out)
	}
	doc, _ := jsonOut(t, func() error { return chatMemoryProposalCmd.RunE(chatMemoryProposalCmd, []string{memChat}) }).(map[string]any)
	if items, _ := doc["items"].([]any); doc["proposal_id"] != "mp_abc" || len(items) != 3 || doc["message_id"] != "m2" {
		t.Errorf("json = %#v", doc)
	}
}

func TestChatMemorySaveCmd_SendsTheChosenLinesWithTheCardsOperationID(t *testing.T) {
	stub := memStub(t, chatMemorySaveCmd)
	stub.OnGet(memSavesPath(), clitest.JSONResponse(200, map[string]any{"saves": []any{
		map[string]any{"id": "cms_1", "operation_id": "mp_abc", "state": "undone", "counts": map[string]any{}, "items": []any{}},
	}}))
	var sent map[string]any
	stub.OnPost(memSavesPath(), func(_ *http.Request, body []byte) (int, []byte, string) {
		_ = json.Unmarshal(body, &sent)
		out, _ := json.Marshal(map[string]any{"id": "cms_2", "operation_id": "mp_abc~1", "state": "saved", "counts": map[string]any{"agent": 0, "you": 0, "crew": 1},
			"items": []any{map[string]any{"destination": "crew", "entry": "Pavel prefers tables.", "added": true}}})
		return 201, out, "application/json"
	})
	for flag, val := range map[string]string{"only": "2", "to": "2=crew", "edit": "2=Pavel prefers tables."} {
		if err := chatMemorySaveCmd.Flags().Set(flag, val); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		_ = chatMemorySaveCmd.Flags().Set("only", "")
		for _, f := range []string{"to", "edit"} {
			if sv, ok := chatMemorySaveCmd.Flags().Lookup(f).Value.(interface{ Replace([]string) error }); ok {
				_ = sv.Replace(nil)
			}
		}
	})

	out := humanOut(t, func() error { return chatMemorySaveCmd.RunE(chatMemorySaveCmd, []string{memChat}) })
	if !strings.Contains(out, "Saved 1 thing · 1 for the crew (save cms_2)") {
		t.Errorf("output = %s", out)
	}
	// The first save of mp_abc was undone, so this save is a new operation.
	items, _ := sent["items"].([]any)
	if sent["operation_id"] != "mp_abc~1" || len(items) != 1 {
		t.Fatalf("sent = %#v", sent)
	}
	if line := items[0].(map[string]any); line["text"] != "Pavel prefers tables." || line["destination"] != "crew" {
		t.Errorf("line = %#v", line)
	}
}

func TestChatMemorySaveCmd_RefusesWhatTheCardRefuses(t *testing.T) {
	stub := memStub(t, chatMemorySaveCmd)
	stub.OnGet(memSavesPath(), clitest.JSONResponse(200, map[string]any{"saves": []any{
		map[string]any{"id": "cms_1", "operation_id": "mp_abc", "state": "saved", "counts": map[string]any{"agent": 2}, "items": []any{}},
	}}))
	err := chatMemorySaveCmd.RunE(chatMemorySaveCmd, []string{memChat})
	if err == nil || !strings.Contains(err.Error(), "already saved as cms_1") {
		t.Fatalf("a saved suggestion saves again: %v", err)
	}

	items := []chatMemoryProposalItem{{Text: "a", Destination: "agent"}, {Text: "secret", Destination: "agent", Secret: true}}
	for _, tc := range []struct {
		only       string
		to, edit   []string
		wantErrHas string
	}{
		{only: "2", wantErrHas: "looks like a secret"},
		{only: "4", wantErrHas: "not one of 1–2"},
		{to: []string{"1=everyone"}, wantErrHas: "not agent, you or crew"},
		{to: []string{"crew"}, wantErrHas: "LINE=VALUE"},
		{edit: []string{"1= "}, wantErrHas: "no lines to save"},
	} {
		if _, err := chatMemoryLinesToSave(items, tc.only, tc.to, tc.edit); err == nil || !strings.Contains(err.Error(), tc.wantErrHas) {
			t.Errorf("%+v: err = %v", tc, err)
		}
	}
	lines, err := chatMemoryLinesToSave(items, "", nil, nil)
	if err != nil || len(lines) != 1 || lines[0]["text"] != "a" {
		t.Errorf("default save = %v, %v (secrets are left out)", lines, err)
	}
}

func TestChatMemorySavesAndUndoCmds(t *testing.T) {
	stub := memStub(t, chatMemorySavesCmd, chatMemoryUndoCmd)
	stub.OnGet(memSavesPath(), clitest.JSONResponse(200, map[string]any{"last_saved_at": "2026-12-03T10:05:00Z", "saves": []any{
		map[string]any{"id": "cms_2", "operation_id": "mp_abc~1", "state": "saved", "saved_at": "2026-12-03T10:05:00Z", "counts": map[string]any{"agent": 1, "you": 1}, "items": []any{}},
		map[string]any{"id": "cms_1", "operation_id": "mp_abc", "state": "undone", "undone_at": "2026-12-03T10:01:00Z", "counts": map[string]any{"crew": 1}, "items": []any{}},
	}}))
	stub.OnDelete(memSavesPath()+"/cms_2", clitest.JSONResponse(200, map[string]any{"id": "cms_2", "operation_id": "mp_abc~1", "state": "undone", "counts": map[string]any{}, "items": []any{}}))

	out := humanOut(t, func() error { return chatMemorySavesCmd.RunE(chatMemorySavesCmd, []string{memChat}) })
	for _, want := range []string{"cms_2", "2 things · 1 about the agent, 1 about you", "cms_1", "undone"} {
		if !strings.Contains(out, want) {
			t.Errorf("saves lacks %q:\n%s", want, out)
		}
	}
	doc, _ := jsonOut(t, func() error { return chatMemorySavesCmd.RunE(chatMemorySavesCmd, []string{memChat}) }).(map[string]any)
	if saves, _ := doc["saves"].([]any); len(saves) != 2 || doc["last_saved_at"] != "2026-12-03T10:05:00Z" {
		t.Errorf("json = %#v", doc)
	}

	out = humanOut(t, func() error { return chatMemoryUndoCmd.RunE(chatMemoryUndoCmd, []string{memChat, "cms_2"}) })
	if !strings.Contains(out, "nothing from save cms_2 is in memory") {
		t.Errorf("undo = %s", out)
	}
}

func TestChatMemorySaveOperationID_MatchesTheCard(t *testing.T) {
	if got := chatMemorySaveOperationID("mp_abc", 0); got != "mp_abc" {
		t.Errorf("first = %q", got)
	}
	if got := chatMemorySaveOperationID("mp_abc", 2); got != "mp_abc~2" || !chatMemoryIsSaveOf(got, "mp_abc") || chatMemoryIsSaveOf("mp_abcd", "mp_abc") {
		t.Errorf("after undo = %q", got)
	}
	if got := chatMemorySaveOperationID(strings.Repeat("x", 64), 1); len(got) > 64 {
		t.Errorf("an operation id over 64 characters: %d", len(got))
	}
}

func TestAwaitChatEventAccepted(t *testing.T) {
	src := newFakeEventSource(io.EOF, cli.ChatEventPayload{Type: "user_message", Content: "Remember from this chat"})
	if ok, err := awaitChatEventAccepted(src, memChat, time.Second); !ok || err != nil {
		t.Fatalf("accepted = %v, %v", ok, err)
	}
	src = newFakeEventSource(io.EOF, cli.ChatEventPayload{Type: "error", Content: "Remember from this chat is not available for this agent"})
	if _, err := awaitChatEventAccepted(src, memChat, time.Second); err == nil || !strings.Contains(err.Error(), "not available") {
		t.Fatalf("refused = %v", err)
	}
	src = newFakeEventSource(nil)
	if ok, err := awaitChatEventAccepted(src, memChat, 20*time.Millisecond); ok || err != nil {
		t.Fatalf("no answer = %v, %v", ok, err)
	}
}

// The suggestion's lines are the agent's words and the saves come from the
// server: neither drives the terminal with escape sequences.
func TestChatMemoryProposalAndSavesReachTheTerminalWithoutControls(t *testing.T) {
	stub := covSetupCli5(t)
	stub.OnGet("/api/v1/agents", clitest.JSONResponse(200, []map[string]any{{"id": cardAgentID, "slug": "atlas"}}))
	result, _ := json.Marshal(map[string]any{"status": "proposed", "proposal_id": "mp_esc" + terminalEscapes, "end_turn": true, "items": []map[string]any{
		{"text": "Reports go out" + terminalEscapes + " on Mondays.", "destination": "agent" + terminalEscapes, "secret": false},
	}})
	stub.OnGet("/api/v1/chats/"+memChat+"/messages", clitest.JSONResponse(200, map[string]any{"messages": []any{
		map[string]any{"id": "m2", "role": "assistant", "parts": []any{map[string]any{"type": "tool_result", "content": string(result)}}},
	}}))
	stub.OnGet(memSavesPath(), clitest.JSONResponse(200, map[string]any{"saves": []any{
		map[string]any{"id": "cms_1" + terminalEscapes, "operation_id": "mp_esc", "state": "saved" + terminalEscapes, "saved_at": "2026-12-03T10:05:00Z" + terminalEscapes, "counts": map[string]any{"agent": 1}, "items": []any{}},
	}}))
	stub.OnDelete(memSavesPath()+"/cms_1", clitest.JSONResponse(200, map[string]any{"id": "cms_1" + terminalEscapes, "state": "undone", "counts": map[string]any{}, "items": []any{}}))
	for _, c := range []*cobra.Command{chatMemorySavesCmd, chatMemoryUndoCmd} {
		setFlag(t, c, "agent", "atlas")
	}

	out := humanOut(t, func() error { return chatMemoryProposalCmd.RunE(chatMemoryProposalCmd, []string{memChat}) })
	assertNoTerminalControls(t, out, "mp_esc", "Reports go out", "on Mondays.")
	out = humanOut(t, func() error { return chatMemorySavesCmd.RunE(chatMemorySavesCmd, []string{memChat}) })
	assertNoTerminalControls(t, out, "cms_1", "saved", "1 thing")
	out = humanOut(t, func() error { return chatMemoryUndoCmd.RunE(chatMemoryUndoCmd, []string{memChat, "cms_1"}) })
	assertNoTerminalControls(t, out, "nothing from save cms_1")
}
