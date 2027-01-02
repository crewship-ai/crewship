package ws

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"
)

type stoppedHandler struct {
	event ChatEvent
	err   error
}

func (h stoppedHandler) HandleChatMessage(_ context.Context, user, _, _ string, emit func(ChatEvent), _ ...ChatMessageOption) error {
	emit(ChatEvent{Type: "user_message", Content: "hi", Metadata: map[string]any{"message_id": "m1", "author_user_id": user}})
	emit(h.event)
	return h.err
}

// A stop can come from anywhere: the agent's page, the CLI, another tab. Whoever
// has the chat open is told what a reload would show, and never an error.
func TestOpenChatLearnsOfAStopFromElsewhere(t *testing.T) {
	saved := ChatEvent{Type: "message_saved", Metadata: map[string]any{"message_id": "a1", "interrupted": true}}
	left := ChatEvent{Type: "done", Metadata: map[string]any{"reason": "detached_still_running"}}
	for _, tc := range []struct {
		name  string
		event ChatEvent
		err   error
		state bool
	}{
		{"the agent's page", saved, fmt.Errorf("run agent: %w", ErrRunStopped), true},
		{"the chat's own stop", saved, fmt.Errorf("run agent: %w", ErrRunCancelled), true},
		{"a stop that failed", left, ErrStopRefused, true},
		{"an ordinary end", ChatEvent{Type: "done"}, nil, false},
		{"a real failure", ChatEvent{Type: "text", Content: "x"}, errors.New("broken"), false},
	} {
		for _, way := range []string{"socket", "server"} {
			t.Run(tc.name+"/"+way, func(t *testing.T) {
				hub := newRunningHub(t)
				hub.SetChannelAuthorizer(allowAllAuthorizer{})
				provider := &fakeRunStateProvider{revision: 3, status: "stopped"}
				hub.SetRunStateProvider(provider)
				hub.SetChatHandler(stoppedHandler{event: tc.event, err: tc.err})
				watcher := newClient(t, hub, "u2")
				watcher.subscribe("session:c1")
				sender := newClient(t, hub, "u1")
				if way == "socket" {
					body, _ := json.Marshal(map[string]any{"session_id": "c1", "content": "hi"})
					sender.handleSendMessage(ClientMessage{Type: "send_message", Payload: body})
				} else if _, err := hub.SubmitChatMessage(t.Context(), "u1", "c1", "hi", ChatMessageOption{}); err != nil {
					t.Fatal(err)
				}
				clients := []*Client{watcher}
				if way == "socket" {
					clients = append(clients, sender)
				}
				for i, c := range clients {
					var states, failures int
					quiet := time.After(400 * time.Millisecond)
					for reading := true; reading; {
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
								states++
								if msg.Payload["status"] != "stopped" {
									t.Fatalf("told %+v", msg.Payload)
								}
							}
							if msg.Type == "chat_event" && msg.Payload["type"] == "error" {
								failures++
							}
						case <-quiet:
							reading = false
						}
					}
					if (states == 1) != tc.state || states > 1 || (failures > 0) != (tc.name == "a real failure") {
						t.Fatalf("client %d: %d states, %d errors", i, states, failures)
					}
				}
			})
		}
	}
}
