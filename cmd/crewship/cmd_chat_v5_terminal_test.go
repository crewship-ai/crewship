package main

import (
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/cli/clitest"
)

// Text that other people or an agent wrote (a chat summary, a queued
// message, a stopped-by name, card fields) reaches the terminal without
// control characters: an escape sequence in it must not drive the terminal
// (rewrite the screen, set the clipboard, fake a link).

const terminalEscapes = "\x1b]52;c;ZXZpbA==\x07\x1b[2J\x1b]8;;https://example.invalid\x07"

func assertNoTerminalControls(t *testing.T, out string, want ...string) {
	t.Helper()
	if strings.ContainsAny(out, "\x1b\x07") {
		t.Errorf("output carries terminal control characters: %q", out)
	}
	for _, w := range want {
		if !strings.Contains(out, w) {
			t.Errorf("output lacks %q:\n%s", w, out)
		}
	}
}

func TestChatContextCmd_SummaryReachesTheTerminalWithoutControls(t *testing.T) {
	stub := covSetupCli5(t)
	stub.OnGet("/api/v1/agents", clitest.JSONResponse(200, []map[string]any{{"id": cardAgentID, "slug": "atlas"}}))
	stub.OnGet("/api/v1/chats/c_abc123/messages", clitest.JSONResponse(200, map[string]any{"chat_id": "c_abc123", "messages": []any{}, "revision": 3}))
	stub.OnGet("/api/v1/agents/"+cardAgentID+"/chats/c_abc123/context-summary", clitest.JSONResponse(200, map[string]any{
		"available": true, "run_id": "run_1", "summarized_messages": 12, "summary": "Earlier the team agreed" + terminalEscapes + " on Friday.",
	}))
	setFlag(t, chatContextCmd, "agent", "atlas")

	out := humanOut(t, func() error { return chatContextCmd.RunE(chatContextCmd, []string{"c_abc123"}) })
	assertNoTerminalControls(t, out, "Earlier the team agreed", "on Friday.")
}

func TestChatStateCmd_StoppedByReachesTheTerminalWithoutControls(t *testing.T) {
	stub := covSetupCli5(t)
	stub.OnGet("/api/v1/chats/c_abc123/messages", clitest.JSONResponse(200, map[string]any{
		"chat_id": "c_abc123", "messages": []any{}, "revision": 7,
		"run_state": map[string]any{"status": "stopped", "run_id": "run_9", "revision": 7,
			"interrupt_cause": "stopped_by_person", "stopped_by": "user_1" + terminalEscapes},
	}))

	out := humanOut(t, func() error { return chatStateCmd.RunE(chatStateCmd, []string{"c_abc123"}) })
	assertNoTerminalControls(t, out, "by user user_1", "run_9")
}

func TestAgentCardCmd_FieldsReachTheTerminalWithoutControls(t *testing.T) {
	stub := covSetupCli5(t)
	stub.OnGet("/api/v1/agents", clitest.JSONResponse(200, []map[string]any{{"id": cardAgentID, "slug": "atlas"}}))
	stub.OnGet("/api/v1/agents/"+cardAgentID+"/card", clitest.JSONResponse(200, map[string]any{
		"agent_id": cardAgentID, "adapter": "claude_code", "model": "sonnet" + terminalEscapes, "provider": "ANTHROPIC",
		"runtime_version": "2.1.0" + terminalEscapes, "tool_profile": "standard" + terminalEscapes,
		"tools":  []map[string]any{{"name": "github" + terminalEscapes, "display_name": "GitHub", "scope": "crew"}},
		"memory": map[string]any{"state": "available", "count": 4},
		"skills": []map[string]any{{"name": "pricing" + terminalEscapes, "display_name": "Pricing", "slug": "pricing", "enabled": true}},
	}))

	out := humanOut(t, func() error { return agentCardCmd.RunE(agentCardCmd, []string{"atlas"}) })
	assertNoTerminalControls(t, out, "sonnet", "github", "pricing")
}

func TestRoutineCostEstimateCmd_StepsReachTheTerminalWithoutControls(t *testing.T) {
	stub := covSetupCli5(t)
	stub.OnGet("/api/v1/workspaces/"+covWSCli5+"/pipelines/weekly/cost-estimate", clitest.JSONResponse(200, map[string]any{
		"estimate_usd": nil, "basis": "no runs yet" + terminalEscapes, "unknown_steps": []string{"summarise" + terminalEscapes},
	}))

	out := humanOut(t, func() error { return routineCostEstimateCmd.RunE(routineCostEstimateCmd, []string{"weekly"}) })
	assertNoTerminalControls(t, out, "no runs yet", "summarise")
}

func TestChatQueueRows_ReachTheTerminalWithoutControls(t *testing.T) {
	var q chatQueueState
	q.Items = append(q.Items, struct {
		ID           string `json:"id" yaml:"id"`
		UserID       string `json:"user_id" yaml:"user_id"`
		Content      string `json:"content" yaml:"content"`
		Attachments  []any  `json:"attachments" yaml:"attachments"`
		Position     int    `json:"position" yaml:"position"`
		State        string `json:"state" yaml:"state"`
		CreatedAt    string `json:"created_at" yaml:"created_at"`
		NotRunReason string `json:"not_run_reason,omitempty" yaml:"not_run_reason,omitempty"`
	}{ID: "q_1", UserID: "user_2" + terminalEscapes, Content: "ship it" + terminalEscapes + " today", Position: 1, State: "queued"})
	rows := chatQueueRows(q)
	if len(rows) != 1 {
		t.Fatalf("rows = %v", rows)
	}
	assertNoTerminalControls(t, strings.Join(rows[0], "|"), "q_1", "user_2", "ship it")
}
