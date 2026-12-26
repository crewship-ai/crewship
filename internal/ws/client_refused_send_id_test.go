package ws

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
)

type refusingReserver struct {
	stubChatHandler
	err error
}

func (h *refusingReserver) ReserveSend(context.Context, string, string, string) (string, *MessageAlreadyAccepted, error) {
	return "", nil, h.err
}
func (h *refusingReserver) ReleaseSend(string) {}

// A client may have several unconfirmed messages in one chat. A refusal that
// does not name its send makes it give back the wrong one, so every refusal
// carries the client_message_id of the send it answers.
func TestHandleSendMessage_RefusalNamesTheSend(t *testing.T) {
	t.Parallel()
	send := sendMessagePayload{ChatID: "s1", Content: "hi", ClientMessageID: "cm-1"}
	tests := []struct {
		name       string
		authorizer ChannelAuthorizer
		handler    ChatHandler
		change     func(*sendMessagePayload)
		running    bool
		wantID     any
	}{
		{name: "denied session", authorizer: denyAllAuthorizer{}, handler: &stubChatHandler{}, wantID: "cm-1"},
		{name: "no chat handler", handler: nil, wantID: "cm-1"},
		{name: "missing content", handler: &stubChatHandler{}, change: func(p *sendMessagePayload) { p.Content = "" }, wantID: "cm-1"},
		{name: "invalid document receipt", handler: &stubChatHandler{}, change: func(p *sendMessagePayload) { p.DocumentChoice = true }, wantID: "cm-1"},
		{name: "first copy still being saved", handler: &refusingReserver{err: ErrSendInProgress}, wantID: "cm-1"},
		{name: "id not reserved", handler: &refusingReserver{err: errors.New("disk full")}, wantID: "cm-1"},
		{name: "run in progress", handler: &stubChatHandler{}, running: true, wantID: "cm-1"},
		{name: "agent busy", handler: &stubChatHandler{err: fmt.Errorf("chat s1: %w", ErrAgentBusy)}, wantID: "cm-1"},
		{name: "refused before it was saved", handler: &stubChatHandler{events: []ChatEvent{{Type: "error", Content: "failed to save message", Metadata: map[string]any{"code": "x"}}}}, wantID: "cm-1"},
		{name: "handler failed silently", handler: &stubChatHandler{err: errors.New("boom")}, wantID: "cm-1"},
		{name: "run failed after it was saved", handler: &stubChatHandler{events: []ChatEvent{{Type: "user_message", Content: "hi"}, {Type: "error", Content: "model failed"}}}, wantID: nil},
		{name: "older client without an id", authorizer: denyAllAuthorizer{}, handler: &stubChatHandler{}, change: func(p *sendMessagePayload) { p.ClientMessageID = "" }, wantID: nil},
		{name: "invalid id is not echoed", handler: &stubChatHandler{}, change: func(p *sendMessagePayload) { p.ClientMessageID = strings.Repeat("<", 9) }, wantID: nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			hub := newRunningHub(t)
			if tc.authorizer != nil {
				hub.SetChannelAuthorizer(tc.authorizer)
			}
			if tc.handler != nil {
				hub.SetChatHandler(tc.handler)
			}
			if tc.running {
				hub.cancelMu.Lock()
				hub.cancelFns["u1:s1"] = func() {}
				hub.cancelMu.Unlock()
			}
			c := newClient(t, hub, "u1")
			payload := send
			if tc.change != nil {
				tc.change(&payload)
			}
			body, _ := json.Marshal(payload)
			c.handleSendMessage(ClientMessage{Type: "send_message", Payload: body})

			for {
				msg := recvFrame(t, c)
				data, _ := msg.Payload.(map[string]any)
				if msg.Type == "chat_event" && (data["type"] == "error" || data["type"] == AgentBusyEventType) {
					data, _ = data["metadata"].(map[string]any)
				} else if msg.Type != "error" {
					continue
				}
				if got := data["client_message_id"]; got != tc.wantID {
					t.Fatalf("client_message_id = %v, want %v in %+v", got, tc.wantID, msg)
				}
				return
			}
		})
	}
}
