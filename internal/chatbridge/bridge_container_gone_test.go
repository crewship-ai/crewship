package chatbridge

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/conversation"
	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/ws"
)

// goneContainer is the dev2 fault test of 3. 12.: the crew container is
// killed (podman kill, or podman stop after its 30 s grace) while the agent is
// between tool calls. The agent CLI's exec returns 137 with no output of its
// own, and an inspect afterwards finds the container stopped.
type goneContainer struct {
	scriptedContainer
	state string // what ContainerStatus reports after the exec
}

func (c *goneContainer) ContainerStatus(context.Context, string) (*provider.ContainerStatus, error) {
	return &provider.ContainerStatus{ID: "container-abcdef123456", State: c.state}, nil
}

// The partial reply the agent had streamed before the kill: text and a tool
// call whose result never came.
const partialBeforeKill = `{"type":"system","subtype":"init","model":"claude-test"}
{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"Step 1 finished."}}}
{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Bash","id":"t1","input":{"command":"sleep 15; echo step 2"}}]}}
`

func runKilledChat(t *testing.T, state string) (*Bridge, []ws.ChatEvent) {
	t.Helper()
	resolver := &capResolver{info: baseInfo()}
	ctr := &goneContainer{scriptedContainer: scriptedContainer{agentOutput: partialBeforeKill, exitCode: 137}, state: state}
	b := testBridgeWithContainer(t, resolver, ctr)
	var events []ws.ChatEvent
	err := b.HandleChatMessage(context.Background(), "user-1", "killed", "run ten steps", func(e ws.ChatEvent) { events = append(events, e) })
	var exitErr *orchestrator.AdapterExecError
	var outputErr *orchestrator.RunOutputError
	if !errors.As(err, &exitErr) || exitErr.ExitCode != 137 ||
		!errors.As(err, &outputErr) || outputErr.Reason != orchestrator.RunOutputMissing {
		t.Fatalf("want exit 137 and the missing result diagnosis, got %v", err)
	}
	return b, events
}

func lastError(events []ws.ChatEvent) *ws.ChatEvent {
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].Type == "error" {
			return &events[i]
		}
	}
	return nil
}

func TestKilledContainer_ReplyIsSavedWithAReadableReason(t *testing.T) {
	b, events := runKilledChat(t, "stopped")

	ev := lastError(events)
	if ev == nil {
		t.Fatalf("no error event in %+v", events)
	}
	if meta, _ := ev.Metadata.(map[string]any); meta["code"] != "container_stopped" {
		t.Fatalf("metadata = %v, want code container_stopped", ev.Metadata)
	}
	for _, banned := range []string{"137", "CLAUDE_CODE", "journal", "server logs"} {
		if strings.Contains(ev.Content, banned) {
			t.Errorf("the person's sentence %q carries %q", ev.Content, banned)
		}
	}
	if !strings.Contains(ev.Content, "workspace stopped") || !strings.Contains(ev.Content, "Send a message") {
		t.Errorf("sentence %q does not say what happened and what to do", ev.Content)
	}

	// The reload and the next run see the same turn the live page did.
	stored, err := b.convStore.ReadTranscript(t.Context(), "killed")
	if err != nil {
		t.Fatal(err)
	}
	if len(stored) != 2 {
		t.Fatalf("transcript has %d messages, want the question and the failed reply: %+v", len(stored), stored)
	}
	reply := stored[1]
	if reply.Role != conversation.RoleAssistant || !strings.Contains(reply.Content, "Step 1 finished.") {
		t.Fatalf("partial reply not kept: role=%s content=%q", reply.Role, reply.Content)
	}
	var errPart, toolPart bool
	for _, p := range reply.Parts {
		errPart = errPart || (p.Type == "error" && p.Content == ev.Content)
		toolPart = toolPart || p.Type == "tool_call"
	}
	if !errPart || !toolPart {
		t.Fatalf("saved parts lack the tool call (%v) or the error (%v): %+v", toolPart, errPart, reply.Parts)
	}
}

func TestCrashInARunningContainer_IsNotCalledAStop(t *testing.T) {
	b, events := runKilledChat(t, "running")
	ev := lastError(events)
	if ev == nil {
		t.Fatalf("no error event in %+v", events)
	}
	if meta, _ := ev.Metadata.(map[string]any); meta["code"] == "container_stopped" || strings.Contains(ev.Content, "workspace stopped") {
		t.Fatalf("a running container was reported as stopped: %q", ev.Content)
	}
	// Saved all the same: the failure is not lost on reload.
	stored, err := b.convStore.ReadTranscript(t.Context(), "killed")
	if err != nil {
		t.Fatal(err)
	}
	if len(stored) != 2 || stored[1].Role != conversation.RoleAssistant {
		t.Fatalf("failed reply not saved: %+v", stored)
	}
}

func TestClassifyAdapterExecError_ContainerGone(t *testing.T) {
	code, msg, meta := classifyAdapterExecError(&orchestrator.AdapterExecError{Adapter: "CLAUDE_CODE", Binary: "claude", ExitCode: 137, ContainerGone: true})
	if code != "container_stopped" || meta["container_gone"] != true || meta["exit_code"] != 137 {
		t.Fatalf("code=%q meta=%v", code, meta)
	}
	if strings.Contains(msg, "CLAUDE_CODE") || strings.Contains(msg, "137") {
		t.Fatalf("message %q leaks the adapter enum or exit code", msg)
	}
	// Without the evidence, 137 alone stays an unknown cause.
	code, msg, _ = classifyAdapterExecError(&orchestrator.AdapterExecError{Adapter: "CLAUDE_CODE", Binary: "claude", ExitCode: 137})
	if code != "internal" || strings.Contains(msg, "workspace stopped") || strings.Contains(msg, "CLAUDE_CODE") {
		t.Fatalf("code=%q msg=%q", code, msg)
	}
}

// A stop Crewship made because the crew's network was narrowed says so, and
// keeps the container_stopped code every run state reader understands.
func TestNetworkRevocationStopNamesItsCause(t *testing.T) {
	code, msg, meta := classifyAdapterExecError(&orchestrator.AdapterExecError{Adapter: "CLAUDE_CODE", Binary: "claude", ExitCode: 137, ContainerGone: true, StopReason: provider.StopReasonNetworkRevoked})
	if code != "container_stopped" || meta["stop_reason"] != provider.StopReasonNetworkRevoked {
		t.Fatalf("code=%q meta=%v", code, meta)
	}
	if !strings.Contains(msg, "network access was narrowed") || !strings.Contains(msg, "Send a message") {
		t.Fatalf("message: %q", msg)
	}
}
