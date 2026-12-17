package orchestrator

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"
)

// A private chat turn with files gets exactly one short line in its session
// context — the count and the list command, no name — and the cached system
// prompt does not change with the count.
func TestChatFilesLine_InSessionContextOnly(t *testing.T) {
	if chatFilesLine(0) != "" || chatFilesLine(-1) != "" {
		t.Fatal("no files must add nothing")
	}
	if got := chatFilesLine(1); got != "This chat has 1 file. List it with: crewship agent attachment list" {
		t.Fatalf("one file: %q", got)
	}
	assemble := func(n int) AgentRunRequest {
		o := New(mockContainerForMemory(map[string]string{}), newMemState(), slog.New(slog.NewTextHandler(io.Discard, nil)))
		req := AgentRunRequest{CLIAdapter: "CLAUDE_CODE", AgentSlug: "eva", AgentID: "agent", ContainerID: "c",
			SystemPrompt: "You are Eva.", UserMessage: "what is in my plan?", ChatVisibility: "private", ChatFileCount: n}
		if err := o.assembleSystemPrompt(context.Background(), &req); err != nil {
			t.Fatal(err)
		}
		return req
	}
	with, without := assemble(7), assemble(0)
	line := "This chat has 7 files. List them with: crewship agent attachment list"
	if strings.Count(with.UserMessage, line) != 1 || !strings.HasSuffix(with.UserMessage, "what is in my plan?") {
		t.Fatalf("user turn: %q", with.UserMessage)
	}
	if strings.Contains(without.UserMessage, "This chat has") {
		t.Fatalf("hint without files: %q", without.UserMessage)
	}
	if with.SystemPrompt != without.SystemPrompt {
		t.Fatal("the file count must not change the cached system prompt")
	}
}
