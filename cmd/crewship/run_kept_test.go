package main

import (
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/cli"
	wsproto "github.com/crewship-ai/crewship/internal/ws"
)

const keptPlaceText = "Your message is saved and runs on its own when a place is free: this crew already runs as many agents as it can at once."

func keptError(t *testing.T, key, text string, waits bool) *cli.WSMessage {
	return chatFrame(t, "error", text, map[string]any{"message_id": "msg_1", "status": "not_run", key: waits})
}

func runBegin(t *testing.T) *cli.WSMessage {
	return frameOf(t, wsproto.ServerMessage{Type: "run_begin", Channel: "session:chat1", Payload: map[string]any{"from_seq": 1}})
}

// waitsFrame is a queue_updated frame that lists msg_1 in list with state, or
// nothing for an empty state.
func waitsFrame(t *testing.T, list, state string) *cli.WSMessage {
	payload := map[string]any{"chat_id": "chat1", "items": []any{}, "credential_waits": []any{}}
	if state != "" {
		payload[list] = []any{map[string]any{"message_id": "msg_1", "state": state}}
	}
	return frameOf(t, wsproto.ServerMessage{Type: wsproto.QueueUpdatedEventType, Channel: "session:chat1", Payload: payload})
}

func echoFrame(t *testing.T, meta map[string]any) *cli.WSMessage {
	return chatFrame(t, "user_message", "hi", meta)
}

// Both ways to run the command end like a queued message: exit 0 and only the
// answer on stdout.
func TestRun_KeptMessageWaitsForItsAnswer(t *testing.T) {
	answer := []*cli.WSMessage{runBegin(t), chatFrame(t, "text", "my answer", nil), chatFrame(t, "done", "", nil)}
	other := []*cli.WSMessage{runBegin(t), chatFrame(t, "text", "OTHER RUN", nil), chatFrame(t, "done", "", nil)}
	join := func(parts ...[]*cli.WSMessage) (out []*cli.WSMessage) {
		for _, p := range parts {
			out = append(out, p...)
		}
		return out
	}
	one := func(f ...*cli.WSMessage) []*cli.WSMessage { return f }
	sent := one(runBegin(t), echoFrame(t, map[string]any{"message_id": "msg_1"}))
	full := keptError(t, "waiting_for_place", keptPlaceText, true)
	for name, frames := range map[string][]*cli.WSMessage{
		"crew is full": join(sent, one(full, waitsFrame(t, "place_waits", "waiting")), other,
			one(waitsFrame(t, "place_waits", "starting")), answer),
		"place lost again": join(sent, one(full, waitsFrame(t, "place_waits", "starting"), waitsFrame(t, "place_waits", "waiting")), other,
			one(waitsFrame(t, "place_waits", "starting")), answer),
		"queued, then no model credential": join(
			one(queuedFrame(t, "cq_1", 1), runBegin(t), echoFrame(t, map[string]any{"message_id": "msg_1", "queue_item_id": "cq_1"}),
				keptError(t, "waiting_for_credential", "Add a model credential.", true), waitsFrame(t, "credential_waits", "waiting")),
			one(waitsFrame(t, "credential_waits", "starting")), answer),
		"place, then no model credential": join(sent, one(full, waitsFrame(t, "place_waits", "starting"), runBegin(t),
			keptError(t, "waiting_for_credential", "Add a model credential.", true)),
			one(waitsFrame(t, "credential_waits", "starting")), answer),
	} {
		raw := make([]string, len(frames))
		for i, f := range frames {
			raw[i] = rawFrame(t, f)
		}
		for mode, run := range map[string]func(url string) error{
			"stream": func(url string) error {
				return runStream(url, "ws-tok", covAgentID, "viktor", "chat1", "hi", true, nil, nil, 0)
			},
			"no stream": func(url string) error {
				return runNoStream(url, "ws-tok", covAgentID, "chat1", "hi", true, nil, nil, 0)
			},
		} {
			t.Run(name+"/"+mode, func(t *testing.T) {
				url, sends := queueSendServer(t, raw)
				setRunQueueIfBusy(true, 10)
				t.Cleanup(func() { setRunQueueIfBusy(false, 0) })
				out, err := captureStdoutCov(t, func() error { return run(url) })
				if err != nil {
					t.Fatalf("the command failed: %v", err)
				}
				if strings.TrimSpace(out) != "my answer" {
					t.Errorf("stdout = %q, want only the answer", out)
				}
				if len(sends()) != 1 {
					t.Errorf("sent %d messages, want 1", len(sends()))
				}
			})
		}
	}
}

// A message that was only saved does not run on its own: that is a failure.
func TestRun_SavedMessageThatDoesNotWaitFails(t *testing.T) {
	url, _ := queueSendServer(t, []string{rawFrame(t, runBegin(t)), rawFrame(t, echoFrame(t, map[string]any{"message_id": "msg_1"})),
		rawFrame(t, keptError(t, "waiting_for_credential", "Send it again.", false))})
	setRunQueueIfBusy(true, 10)
	t.Cleanup(func() { setRunQueueIfBusy(false, 0) })
	_, err := captureStdoutCov(t, func() error {
		return runStream(url, "ws-tok", covAgentID, "viktor", "chat1", "hi", true, nil, nil, 0)
	})
	if err == nil || !strings.Contains(err.Error(), "agent error: Send it again.") {
		t.Fatalf("err = %v, want the agent error", err)
	}
}

func TestQueueWait_KeptMessageEndsWithoutAnAnswer(t *testing.T) {
	grace := queueRemovedGrace
	queueRemovedGrace = 20 * time.Millisecond
	t.Cleanup(func() { queueRemovedGrace = grace })
	for _, reason := range []string{"interrupted", "timeout", "removed", "closed"} {
		t.Run(reason, func(t *testing.T) {
			src := newScriptedSource(t, waitsFrame(t, "place_waits", "waiting"))
			timeout := time.Duration(0)
			interrupt := make(chan os.Signal, 1)
			switch reason {
			case "interrupted":
				interrupt <- os.Interrupt
			case "timeout":
				timeout = 50 * time.Millisecond
			case "removed":
				src = newScriptedSource(t, waitsFrame(t, "place_waits", "waiting"), waitsFrame(t, "place_waits", ""))
			case "closed":
				close(src.frames)
			}
			w := newQueueWait(src, "chat1", timeout, true)
			w.interrupt = interrupt
			defer w.close()
			w.start()
			_, err := w.awaitKept(&keptWaiting{MessageID: "msg_1", Text: keptPlaceText})
			var qe *queuedWaitError
			if !errors.As(err, &qe) || qe.Reason != reason {
				t.Fatalf("err = %v, want reason %s", err, reason)
			}
			if stays := strings.Contains(err.Error(), "still runs on its own"); stays != (reason != "removed") || strings.Contains(err.Error(), "agent error") {
				t.Errorf("text = %q", err)
			}
		})
	}
}
