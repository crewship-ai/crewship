package main

import (
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/cli"
)

// Two commands send into one chat, and both read its channel. Each prints only
// the answer to its own message.
func TestQueueWait_TwoCommandsInOneChat(t *testing.T) {
	mine, other := map[string]any{"client_message_id": "mine"}, map[string]any{"client_message_id": "other"}
	otherRun := []*cli.WSMessage{runBegin(t), echoFrame(t, other), chatFrame(t, "text", "OTHER ANSWER", nil), chatFrame(t, "done", "", nil)}
	myRun := []*cli.WSMessage{runBegin(t), echoFrame(t, mine), chatFrame(t, "text", "my answer", nil), chatFrame(t, "done", "", nil)}
	queuedRun := []*cli.WSMessage{queuedFrame(t, "cq_1", 1), runBegin(t),
		echoFrame(t, map[string]any{"client_message_id": "mine", "queue_item_id": "cq_1"}), chatFrame(t, "text", "my answer", nil), chatFrame(t, "done", "", nil)}
	otherWaits := chatFrame(t, "error", keptPlaceText, map[string]any{"message_id": "msg_other", "waiting_for_place": true})
	for name, tc := range map[string]struct {
		before, own []*cli.WSMessage
		fails       string
	}{
		"the other one runs, mine is queued":  {otherRun[:3], append([]*cli.WSMessage{}, append(queuedRun[:1:1], append(otherRun[3:4:4], queuedRun[1:]...)...)...), ""},
		"the other one ends, mine runs":       {otherRun, myRun, ""},
		"only the end of the other run":       {otherRun[2:], myRun, ""},
		"the other one waits for a place":     {[]*cli.WSMessage{runBegin(t), echoFrame(t, other), otherWaits}, queuedRun, ""},
		"the other one is refused, mine runs": {[]*cli.WSMessage{runBegin(t), chatFrame(t, "error", "OTHER REFUSAL", other), chatFrame(t, "done", "", nil)}, myRun, ""},
		"mine is refused before it is saved":  {otherRun, []*cli.WSMessage{runBegin(t), chatFrame(t, "error", "the page is not available", mine)}, "the page is not available"},
		"the server names no ids":             {nil, []*cli.WSMessage{runBegin(t), echoFrame(t, nil), chatFrame(t, "text", "my answer", nil), chatFrame(t, "done", "", nil)}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			w := newQueueWait(newScriptedSource(t, append(append([]*cli.WSMessage{}, tc.before...), tc.own...)...), "chat1", 0, true)
			w.sendID = "mine"
			defer w.close()
			turn, err := awaitTurnBounded(t, w)
			if err != nil {
				t.Fatal(err)
			}
			res := collectAgentStream(turn, 5*time.Second)
			if res.StreamErr != tc.fails || res.Kept != nil || tc.fails == "" && (!res.GotDone || res.Text != "my answer") || strings.Contains(res.Text, "OTHER") {
				t.Fatalf("collected %+v", res)
			}
		})
	}
}

// The command names its send by itself; an id the person chose stays.
func TestRunNoStream_NamesItsSend(t *testing.T) {
	for _, chosen := range []string{"", "deploy-42"} {
		url, sent := queueSendServer(t, []string{rawFrame(t, runBegin(t)), rawFrame(t, echoFrame(t, nil)), rawFrame(t, chatFrame(t, "done", "", nil))})
		runExistingChat, runClientMessageID = true, chosen
		t.Cleanup(func() { runExistingChat, runClientMessageID = false, "" })
		_, _ = captureStdoutCov(t, func() error { return runNoStream(url, "ws-tok", covAgentID, "chat1", "hi", true, nil, nil, 0) })
		got := sent()
		if len(got) != 1 {
			t.Fatalf("sends = %v", got)
		}
		id, _ := got[0]["client_message_id"].(string)
		if !validCLIClientMessageID(id) || chosen != "" && id != chosen || chosen == "" && !strings.HasPrefix(id, "cli-") {
			t.Errorf("chosen %q, sent %q", chosen, id)
		}
		if runClientMessageID != chosen {
			t.Errorf("the id %q is left behind", runClientMessageID)
		}
	}
}
