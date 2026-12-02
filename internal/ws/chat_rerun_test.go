package ws

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/auth"
)

// rerunHandler admits (or refuses) a rerun the way the chat bridge does.
type rerunHandler struct {
	refuse  error
	release chan struct{}
	got     chan ChatMessageOption
}

func (h *rerunHandler) HandleChatMessage(ctx context.Context, _, _, _ string, streamFn func(ChatEvent), opts ...ChatMessageOption) error {
	opt := opts[0]
	h.got <- opt
	if h.refuse != nil {
		streamFn(ChatEvent{Type: "error", Content: "private refusal text"})
		return h.refuse
	}
	opt.Rerun.Admit(RerunAdmission{RunID: "run-2", TriggerMessageID: "msg-u", SupersededMessageIDs: []string{"msg-a"}, Revision: "5:sup"})
	streamFn(ChatEvent{Type: "text", Content: "new version"})
	if h.release != nil {
		select {
		case <-h.release:
		case <-ctx.Done():
			return ErrRunCancelled
		}
	}
	streamFn(ChatEvent{Type: "done"})
	return nil
}

func nextChatEvent(t *testing.T, c *Client, wait ...time.Duration) string {
	t.Helper()
	limit := 2 * time.Second
	if len(wait) > 0 {
		limit = wait[0]
	}
	deadline := time.After(limit)
	for {
		select {
		case raw := <-c.send:
			var msg ServerMessage
			_ = json.Unmarshal(raw, &msg)
			if msg.Type == "chat_event" {
				return chatEventPayloadType(msg)
			}
		case <-deadline:
			return ""
		}
	}
}

func TestStartChatRerun_AdmissionStreamsAndStopReachesIt(t *testing.T) {
	hub := newRunningHub(t)
	hub.SetChannelAuthorizer(allowAllAuthorizer{})
	handler := &rerunHandler{release: make(chan struct{}), got: make(chan ChatMessageOption, 1)}
	hub.SetChatHandler(handler)
	viewer := newClient(t, hub, "u1")
	viewer.subscribe("session:s1")

	results, err := hub.StartChatRerun(context.Background(), "u1", "s1", "", RerunRequest{Kind: RerunAnswerAgain, TurnID: "msg-a"}, auth.OriginalCredential{})
	if err != nil {
		t.Fatal(err)
	}
	opt := <-handler.got
	if opt.Rerun == nil || opt.Rerun.Kind != RerunAnswerAgain || opt.Rerun.TurnID != "msg-a" || opt.Metadata != nil {
		t.Fatalf("handler options = %+v", opt)
	}
	res := <-results
	if res.Admission == nil || res.Admission.RunID != "run-2" {
		t.Fatalf("result = %+v", res)
	}
	if got := nextChatEvent(t, viewer); got != "text" {
		t.Fatalf("admitted rerun must stream on the session channel, got %q", got)
	}
	// A second start while this one runs is refused as run_active.
	if _, err := hub.StartChatRerun(context.Background(), "u1", "s1", "", RerunRequest{Kind: RerunAnswerAgain}, auth.OriginalCredential{}); err == nil {
		t.Fatal("second rerun during a run must be refused")
	} else {
		var refusal *RerunRefusal
		if !errors.As(err, &refusal) || refusal.Reason != RerunRunActive {
			t.Fatalf("second rerun: %v", err)
		}
	}
	// The person's Stop (cancel_message) reaches the rerun run.
	viewer.handleCancelMessage(ClientMessage{Type: "cancel_message", Payload: json.RawMessage(`{"session_id":"s1"}`)})
	if got := nextChatEvent(t, viewer); got != "done" {
		t.Fatalf("stopped rerun must end with done, got %q", got)
	}
	waitFor(t, func() bool {
		hub.cancelMu.Lock()
		defer hub.cancelMu.Unlock()
		_, live := hub.cancelFns["u1:s1"]
		return !live
	}, "rerun cancel key released")
}

func TestStartChatRerun_RefusalIsPrivate(t *testing.T) {
	hub := newRunningHub(t)
	hub.SetChannelAuthorizer(allowAllAuthorizer{})
	refusal := &RerunRefusal{Reason: RerunNotLastTurn, Message: "not last"}
	hub.SetChatHandler(&rerunHandler{refuse: refusal, got: make(chan ChatMessageOption, 1)})
	viewer := newClient(t, hub, "u2")
	viewer.subscribe("session:s1")

	results, err := hub.StartChatRerun(context.Background(), "u1", "s1", "", RerunRequest{Kind: RerunAnswerAgain}, auth.OriginalCredential{})
	if err != nil {
		t.Fatal(err)
	}
	res := <-results
	if res.Admission != nil || !errors.Is(res.Err, refusal) || res.Message != "private refusal text" {
		t.Fatalf("result = %+v", res)
	}
	if got := nextChatEvent(t, viewer, 300*time.Millisecond); got != "" {
		t.Fatalf("a refused rerun must not reach the session channel, got %q", got)
	}
}

func TestStartChatRerun_DeniedWithoutChannelAccess(t *testing.T) {
	hub := newRunningHub(t)
	hub.SetChatHandler(&rerunHandler{got: make(chan ChatMessageOption, 1)})
	if _, err := hub.StartChatRerun(context.Background(), "u1", "s1", "", RerunRequest{}, auth.OriginalCredential{}); !errors.Is(err, ErrRerunForbidden) {
		t.Fatalf("no authorizer: %v", err)
	}
	var nilHub *Hub
	if _, err := nilHub.StartChatRerun(context.Background(), "u1", "s1", "", RerunRequest{}, auth.OriginalCredential{}); !errors.Is(err, ErrRerunUnavailable) {
		t.Fatalf("nil hub: %v", err)
	}
}
