package chatbridge

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/ws"
)

// opencodeGrantInfo is the dev3 agent: OPENCODE on ANTHROPIC /
// claude-haiku-4-5, paid by an agent grant of an API_KEY delivered as
// ANTHROPIC_API_KEY.
func opencodeGrantInfo(value string) *ChatInfo {
	info := queueChatInfo()
	info.CLIAdapter = "OPENCODE"
	info.LLMProvider = "ANTHROPIC"
	info.LLMModel = "claude-haiku-4-5"
	info.Credentials = []orchestrator.Credential{{
		ID: "cred-anthropic", EnvVarName: "ANTHROPIC_API_KEY", PlainValue: value, Type: "API_KEY", Provider: "ANTHROPIC",
		AgentIDs: []string{info.AgentID}, AgentGrants: map[string]string{info.AgentID: ""},
	}}
	return info
}

func TestCredentialGate_OpenCodeAgentGrantAPIKeyRuns(t *testing.T) {
	b, store, _, ctr, _ := queueBridge(t, opencodeGrantInfo("sk-ant-api03-x"))
	err := b.HandleChatMessage(context.Background(), "user-1", queueChat, "hi", func(ws.ChatEvent) {}, ws.ChatMessageOption{DeferOnMissingCredential: true})
	var kept *ws.MessageNotRun
	if errors.As(err, &kept) && kept.Code == notRunCredentialCode {
		t.Fatalf("an agent-granted API key was refused: %v", err)
	}
	if ctr.starts.Load() != 1 {
		t.Fatalf("%d starts, want 1", ctr.starts.Load())
	}
	if waits, _ := store.ChatWaits(context.Background(), queueChat); len(waits) != 0 {
		t.Fatalf("a wait was recorded for a ready agent: %+v", waits)
	}
}

// The gap is the agent's own credential, so the note must not blame the crew.
func TestCredentialGate_CopyDoesNotBlameCrew(t *testing.T) {
	b, _, _, ctr, _ := queueBridge(t, opencodeGrantInfo("sk-ant-oat01-x"))
	var text string
	err := b.HandleChatMessage(context.Background(), "user-1", queueChat, "hi", func(e ws.ChatEvent) {
		if e.Type == "error" {
			text = e.Content
		}
	}, ws.ChatMessageOption{DeferOnMissingCredential: true})
	var kept *ws.MessageNotRun
	if !errors.As(err, &kept) || kept.Code != notRunCredentialCode {
		t.Fatalf("a subscription token as an OpenCode key must wait: %v", err)
	}
	if ctr.starts.Load() != 0 {
		t.Fatal("a run started without a usable credential")
	}
	if text == "" || strings.Contains(text, "crew") {
		t.Fatalf("note = %q", text)
	}
}
