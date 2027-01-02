package ws

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"
)

// An open page learns the id of the run that works before the run says anything.
func TestAnnounceRunReachesOnlyOpenPagesOfARunningChat(t *testing.T) {
	hub := newRunningHub(t)
	hub.SetChannelAuthorizer(allowAllAuthorizer{})
	page, other := newClient(t, hub, "u1"), newClient(t, hub, "u1")
	page.subscribe("session:c1")
	other.subscribe("session:c2")
	states := func(c *Client) (got []map[string]any) {
		for {
			select {
			case raw := <-c.send:
				var msg struct {
					Type    string         `json:"type"`
					Payload map[string]any `json:"payload"`
				}
				if err := json.Unmarshal(raw, &msg); err != nil {
					t.Fatal(err)
				}
				if msg.Type == "run_state" {
					got = append(got, msg.Payload)
				}
			case <-time.After(200 * time.Millisecond):
				return got
			}
		}
	}
	hub.AnnounceRun("c1", "r0")
	if got := states(page); len(got) != 0 {
		t.Fatalf("announced a run that does not stream: %v", got)
	}
	run := hub.BeginSessionRun("c1")
	hub.AnnounceRun("c1", "r1")
	run.Emit(ChatEvent{Type: "done"})
	run.End()
	hub.AnnounceRun("c1", "r1")
	got := states(page)
	if len(got) != 1 || got[0]["status"] != "running" || got[0]["run_id"] != "r1" || got[0]["session_id"] != "c1" {
		t.Fatalf("run states = %v, want one naming r1", got)
	}
	if _, has := got[0]["revision"]; has {
		t.Fatal("a revision would make the page reload after the run")
	}
	if got := states(other); len(got) != 0 {
		t.Fatalf("another chat heard %v", got)
	}
}

// failingStart records its run and then cannot start the agent.
type failingStart struct{ hub *Hub }

func (h failingStart) HandleChatMessage(_ context.Context, _, chatID, _ string, emit func(ChatEvent), _ ...ChatMessageOption) error {
	emit(ChatEvent{Type: "user_message"})
	h.hub.AnnounceRun(chatID, "r1")
	emit(ChatEvent{Type: "error", Content: "the agent could not start"})
	return errors.New("exec failed")
}

// The id of a run that then fails to start must not outlive it: the page hears
// the end after the id, and nothing names the run as running again.
func TestAnnouncedRunThatCannotStartEnds(t *testing.T) {
	hub := newRunningHub(t)
	hub.SetChannelAuthorizer(allowAllAuthorizer{})
	hub.SetChatHandler(failingStart{hub})
	page := newClient(t, hub, "u1")
	page.subscribe("session:c1")
	page.handleSendMessage(ClientMessage{Type: "send_message", Payload: json.RawMessage(`{"session_id":"c1","content":"hi"}`)})
	var got []string
	for done := false; !done; {
		select {
		case raw := <-page.send:
			var msg struct {
				Type    string         `json:"type"`
				Payload map[string]any `json:"payload"`
			}
			if err := json.Unmarshal(raw, &msg); err != nil {
				t.Fatal(err)
			}
			if msg.Type == "run_state" {
				got = append(got, "state "+msg.Payload["status"].(string))
			}
			if kind, _ := msg.Payload["type"].(string); msg.Type == "chat_event" && (kind == "error" || kind == "done") {
				got = append(got, kind)
			}
		case <-time.After(300 * time.Millisecond):
			done = true
		}
	}
	if len(got) < 3 || got[0] != "state running" || got[len(got)-1] != "done" {
		t.Fatalf("the page heard %v", got)
	}
	for _, frame := range got[1:] {
		if frame == "state running" {
			t.Fatalf("named as running again: %v", got)
		}
	}
	if hub.SessionRunActive("c1") {
		t.Fatal("the chat still streams")
	}
}
