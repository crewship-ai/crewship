package main

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/cli"
	wsproto "github.com/crewship-ai/crewship/internal/ws"
)

// refusalFrame is how the server answers a send to a chat of this person that
// is still working: an error on the chat's channel, with the connection open.
func refusalFrame(t *testing.T) *cli.WSMessage {
	return frameOf(t, wsproto.ServerMessage{Type: "error", Channel: "session:chat1",
		Payload: map[string]string{"message": "a message is already being processed", "error": "a message is already being processed"}})
}

// The frame was taken for the reason of a coming close, so the command read on,
// printed the answer to the previous message and exited 0.
func TestRefusedSend_IsNotTheOtherRunsAnswer(t *testing.T) {
	frames := func() *scriptedSource {
		return newScriptedSource(t, refusalFrame(t), chatFrame(t, "text", "OTHER ANSWER", nil), chatFrame(t, "done", "", nil))
	}
	check := func(name string, err error, out string) {
		t.Helper()
		if err == nil || cli.ExitCodeFor(err) != cli.ExitBusy || !strings.Contains(err.Error(), "--queue-if-busy") || !strings.Contains(err.Error(), "was not sent") {
			t.Errorf("%s: %v, want a busy refusal that names --queue-if-busy", name, err)
		}
		if strings.Contains(out, "OTHER ANSWER") {
			t.Errorf("%s printed another run's answer: %q", name, out)
		}
	}
	out, err := captureStdoutCov(t, func() error { return streamEvents(frames(), true, nil, nil) })
	check("stream", err, out)
	res := collectAgentStream(frames(), 5*time.Second)
	check("collect", res.Refused, res.Text)
	if res.GotDone || res.StreamErr == "" {
		t.Errorf("collect: %+v, want a failed send", res)
	}
}

// A chat that already works sends its own frames before the refusal arrives.
func TestQueueWait_ARefusalDropsTheOtherRunsFrames(t *testing.T) {
	for name, refusal := range map[string]*cli.WSMessage{
		"same person": refusalFrame(t),
		"agent busy":  chatFrame(t, wsproto.AgentBusyEventType, "busy", nil),
	} {
		t.Run(name, func(t *testing.T) {
			w := newQueueWait(newScriptedSource(t, chatFrame(t, "text", "OTHER ANSWER", nil), chatFrame(t, "done", "", nil), refusal), "chat1", 0, true)
			defer w.close()
			src, err := awaitTurnBounded(t, w)
			if err != nil {
				t.Fatal(err)
			}
			out, err := captureStdoutCov(t, func() error { return streamEvents(src, true, nil, nil) })
			if err == nil || cli.ExitCodeFor(err) != cli.ExitBusy || strings.Contains(out, "OTHER ANSWER") {
				t.Errorf("error %v, output %q", err, out)
			}
		})
	}
}

// A denied subscription and a closing connection are not a refused send.
func TestSendRefused_LeavesAClosingConnectionAlone(t *testing.T) {
	if err, ok := sendRefused(frameOf(t, wsproto.ServerMessage{Type: "error", Payload: map[string]string{"message": "token expired"}})); ok {
		t.Errorf("a connection error was read as a refused send: %v", err)
	}
	denied := map[string]string{"message": "access denied"}
	if err, ok := sendRefused(frameOf(t, wsproto.ServerMessage{Type: "error", Channel: "session:chat1", Payload: denied})); ok {
		t.Errorf("a denied subscription was read as a refused send: %v", err)
	}
	denied["code"] = wsproto.SendRefusedCode
	if err, ok := sendRefused(frameOf(t, wsproto.ServerMessage{Type: "error", Channel: "session:chat1", Payload: denied})); !ok || !strings.Contains(err.Error(), "access denied") || cli.ExitCodeFor(err) == cli.ExitBusy {
		t.Errorf("refused send: %v %v", err, ok)
	}
}

func TestRunCmdRunE_AFullCrewIsNotAFullServer(t *testing.T) {
	meta := map[string]any{"code": wsproto.ServerCapacityCode, wsproto.CapacityScopeKey: wsproto.CapacityScopeCrew}
	newRunServerCov(t, &wsCapture{}, []cli.ChatEventPayload{{Type: wsproto.AgentBusyEventType, Content: "This crew is full.", Metadata: meta}}, http.StatusOK, http.StatusOK)
	setFlagCov(t, runCmd, "quiet", "true")
	t.Cleanup(ResetAIFirstLatches)
	_, err := captureStdoutCov(t, func() error { return runCmd.RunE(runCmd, []string{"viktor", "ask it something"}) })
	if err == nil || !strings.Contains(err.Error(), "crew at capacity") || strings.Contains(err.Error(), "server") || cli.ExitCodeFor(err) != cli.ExitBusy {
		t.Fatalf("RunE = %v, want a full crew and exit %d", err, cli.ExitBusy)
	}
	if label, _, _ := describeSessionEvent(wsproto.AgentBusyEventType, "full", meta); label != "crew full" {
		t.Errorf("chat stream label = %q", label)
	}
}
