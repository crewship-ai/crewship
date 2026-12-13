package ws

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"
)

type submitHandler func(ctx context.Context, user, chat, content string, emit func(ChatEvent)) error

func (f submitHandler) HandleChatMessage(ctx context.Context, user, chat, content string, emit func(ChatEvent), _ ...ChatMessageOption) error {
	return f(ctx, user, chat, content, emit)
}

func newSubmitHub(t *testing.T, handler ChatHandler) *Hub {
	t.Helper()
	return NewHub(slog.New(slog.NewTextHandler(io.Discard, nil)), handler, NopValidatorForTests, NopSessionsForTests)
}

func saved(emit func(ChatEvent), user, id string) {
	emit(ChatEvent{Type: "user_message", Metadata: map[string]any{"author_user_id": user, "message_id": id}})
}

// The caller learns the saved message id while the run keeps going, and the
// run sits in the same registry a socket send uses (so Stop reaches it).
func TestSubmitChatMessage_ReturnsSavedIDAndKeepsRunning(t *testing.T) {
	release := make(chan struct{})
	finished := make(chan struct{})
	hub := newSubmitHub(t, submitHandler(func(ctx context.Context, user, _, _ string, emit func(ChatEvent)) error {
		defer close(finished)
		saved(emit, user, "msg-1")
		<-release
		emit(ChatEvent{Type: "done"})
		return nil
	}))
	res, err := hub.SubmitChatMessage(context.Background(), "u1", "chat-1", "hi", ChatMessageOption{})
	if err != nil || res.MessageID != "msg-1" || res.NotRun {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if !hub.ChatRunActive("u1", "chat-1") {
		t.Fatal("the run must still be registered after the answer")
	}
	if _, err := hub.SubmitChatMessage(context.Background(), "u1", "chat-1", "again", ChatMessageOption{}); !errors.Is(err, ErrRunInProgress) {
		t.Fatalf("second submit err = %v, want ErrRunInProgress", err)
	}
	close(release)
	<-finished
	deadline := time.Now().Add(2 * time.Second)
	for hub.ChatRunActive("u1", "chat-1") {
		if time.Now().After(deadline) {
			t.Fatal("run never left the registry")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A refusal before anything was saved is an error and leaves nothing behind.
func TestSubmitChatMessage_RefusalBeforeSave(t *testing.T) {
	hub := newSubmitHub(t, submitHandler(func(context.Context, string, string, string, func(ChatEvent)) error {
		return ErrAgentBusy
	}))
	res, err := hub.SubmitChatMessage(context.Background(), "u1", "chat-2", "hi", ChatMessageOption{})
	if !errors.Is(err, ErrAgentBusy) || res.MessageID != "" {
		t.Fatalf("res=%+v err=%v", res, err)
	}
}

// Saved but not run (agent busy) answers the id with NotRun.
func TestSubmitChatMessage_SavedNotRun(t *testing.T) {
	hub := newSubmitHub(t, submitHandler(func(context.Context, string, string, string, func(ChatEvent)) error {
		return &MessageNotRun{MessageID: "msg-9", Code: "busy", Err: ErrAgentBusy}
	}))
	res, err := hub.SubmitChatMessage(context.Background(), "u1", "chat-3", "hi", ChatMessageOption{})
	if err != nil || res.MessageID != "msg-9" || !res.NotRun {
		t.Fatalf("res=%+v err=%v", res, err)
	}
}

// The bridge saves and echoes a kept message before it returns
// *MessageNotRun. The echo must not win the answer as "sent": chats/start
// would report a message that never ran as sent (busy agent, B9 wait).
func TestSubmitChatMessage_KeptEchoAnswersNotRun(t *testing.T) {
	for _, code := range []string{"agent_busy", "model_credential_missing"} {
		t.Run(code, func(t *testing.T) {
			hub := newSubmitHub(t, submitHandler(func(_ context.Context, user, _, _ string, emit func(ChatEvent)) error {
				emit(ChatEvent{Type: "user_message", KeptNotRun: true, Metadata: map[string]any{"author_user_id": user, "message_id": "msg-k"}})
				if code == "model_credential_missing" {
					emit(ChatEvent{Type: "error", Metadata: map[string]any{"status": "not_run", "waiting_for_credential": true}})
				}
				return &MessageNotRun{MessageID: "msg-k", Code: code, Err: ErrAgentBusy}
			}))
			res, err := hub.SubmitChatMessage(context.Background(), "u1", "chat-k-"+code, "hi", ChatMessageOption{})
			if err != nil || res.MessageID != "msg-k" || !res.NotRun {
				t.Fatalf("res=%+v err=%v, want msg-k not run", res, err)
			}
		})
	}
}

// A run that fails after the human turn was saved still answers the id: the
// message exists, and the failure is the run's, reported on the channel.
func TestSubmitChatMessage_RunErrorAfterSave(t *testing.T) {
	hub := newSubmitHub(t, submitHandler(func(_ context.Context, user, _, _ string, emit func(ChatEvent)) error {
		saved(emit, user, "msg-2")
		return errors.New("container failed")
	}))
	res, err := hub.SubmitChatMessage(context.Background(), "u1", "chat-4", "hi", ChatMessageOption{})
	if err != nil || res.MessageID != "msg-2" {
		t.Fatalf("res=%+v err=%v", res, err)
	}
}

// The caller's deadline ends the wait, not the run.
func TestSubmitChatMessage_CallerTimeout(t *testing.T) {
	release := make(chan struct{})
	hub := newSubmitHub(t, submitHandler(func(context.Context, string, string, string, func(ChatEvent)) error {
		<-release
		return nil
	}))
	t.Cleanup(func() { close(release) })
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := hub.SubmitChatMessage(ctx, "u1", "chat-5", "hi", ChatMessageOption{}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want deadline", err)
	}
	if !hub.ChatRunActive("u1", "chat-5") {
		t.Fatal("the run must outlive the caller's wait")
	}
}

func TestSubmitChatMessage_NoHandler(t *testing.T) {
	hub := newSubmitHub(t, nil)
	if _, err := hub.SubmitChatMessage(context.Background(), "u1", "c", "hi", ChatMessageOption{}); !errors.Is(err, ErrChatUnavailable) {
		t.Fatalf("err = %v", err)
	}
	var nilHub *Hub
	if _, err := nilHub.SubmitChatMessage(context.Background(), "u1", "c", "hi", ChatMessageOption{}); !errors.Is(err, ErrChatUnavailable) {
		t.Fatalf("nil hub err = %v", err)
	}
}

// A send the handler put in the chat's queue (agent busy elsewhere, sender
// opted in) is a success: the caller learns the queue item, nothing was saved,
// and nothing is announced on the shared channel as a failure.
func TestSubmitChatMessage_QueuedIsSuccess(t *testing.T) {
	hub := newSubmitHub(t, submitHandler(func(context.Context, string, string, string, func(ChatEvent)) error {
		return &MessageQueued{ItemID: "item-7", Position: 1}
	}))
	res, err := hub.SubmitChatMessage(context.Background(), "u1", "chat-q", "hi", ChatMessageOption{QueueIfBusy: true})
	if err != nil || !res.Queued || res.QueuedItemID != "item-7" || res.MessageID != "" || res.NotRun {
		t.Fatalf("res=%+v err=%v, want queued item-7", res, err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for hub.ChatRunActive("u1", "chat-q") {
		if time.Now().After(deadline) {
			t.Fatal("a queued send left a run registered")
		}
		time.Sleep(5 * time.Millisecond)
	}
}
