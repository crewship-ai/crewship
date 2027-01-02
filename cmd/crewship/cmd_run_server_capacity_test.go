package main

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/cli"
	wsproto "github.com/crewship-ai/crewship/internal/ws"
)

// F11: an agent_busy frame with code server_capacity means the agent was free
// but the server had no run place. `crewship run` says so, still exits with
// ExitBusy (retry later), and does not blame the agent.
func TestRunCmdRunE_ServerCapacityRejection(t *testing.T) {
	newRunServerCov(t, &wsCapture{}, []cli.ChatEventPayload{{
		Type:     wsproto.AgentBusyEventType,
		Content:  "The server has no free place to run agents right now (its run limit is reached). Please try again in a moment.",
		Metadata: map[string]any{"code": wsproto.ServerCapacityCode},
	}}, http.StatusOK, http.StatusOK)
	setFlagCov(t, runCmd, "quiet", "true")
	t.Cleanup(ResetAIFirstLatches)

	_, err := captureStdoutCov(t, func() error {
		return runCmd.RunE(runCmd, []string{"viktor", "ask it something"})
	})
	if err == nil || !strings.Contains(err.Error(), "server at capacity") || strings.Contains(err.Error(), "agent busy") {
		t.Fatalf("RunE = %v, want a server capacity refusal", err)
	}
	if code := cli.ExitCodeFor(err); code != cli.ExitBusy {
		t.Fatalf("exit code = %d, want ExitBusy (%d)", code, cli.ExitBusy)
	}
}

func TestBusyRefusal_NamesServerOrAgent(t *testing.T) {
	label, notice, err := busyRefusal("", true, false)
	if label != "[server full]" || !strings.Contains(notice, "server") || !strings.Contains(err.Error(), "server at capacity") || cli.ExitCodeFor(err) != cli.ExitBusy {
		t.Fatalf("server full: %q %q %v", label, notice, err)
	}
	label, notice, err = busyRefusal("", false, false)
	if label != "[busy]" || notice != "the agent is busy with another run" || !strings.HasPrefix(err.Error(), "agent busy") || cli.ExitCodeFor(err) != cli.ExitBusy {
		t.Fatalf("agent busy: %q %q %v", label, notice, err)
	}
	if !isServerCapacity(map[string]any{"code": wsproto.ServerCapacityCode}) || isServerCapacity(map[string]any{"chat_id": "c"}) || isServerCapacity(nil) {
		t.Fatal("isServerCapacity misread the frame metadata")
	}
	if label, _, _ := describeSessionEvent(wsproto.AgentBusyEventType, "full", map[string]any{"code": wsproto.ServerCapacityCode}); label != "server full" {
		t.Fatalf("chat stream label = %q, want server full", label)
	}
}

// collectAgentStream (--no-stream, routine iterate) marks the refusal as a
// full server, so its callers can word it.
func TestCollectAgentStream_ServerCapacity(t *testing.T) {
	full := collectAgentStream(newFakeEventSource(nil, cli.ChatEventPayload{
		Type: wsproto.AgentBusyEventType, Content: "server full", Metadata: map[string]any{"code": wsproto.ServerCapacityCode},
	}), time.Second)
	if !full.Busy || !full.ServerFull || full.BusyNotice != "server full" {
		t.Fatalf("server capacity frame: %+v, want Busy and ServerFull", full)
	}
	busy := collectAgentStream(newFakeEventSource(nil, cli.ChatEventPayload{
		Type: wsproto.AgentBusyEventType, Content: "agent busy",
	}), time.Second)
	if !busy.Busy || busy.ServerFull {
		t.Fatalf("agent busy frame: %+v, want Busy without ServerFull", busy)
	}
}
