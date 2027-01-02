package main

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/net/websocket"

	"github.com/crewship-ai/crewship/internal/cli"
	wsproto "github.com/crewship-ai/crewship/internal/ws"
)

// scriptedSource replays frames, then blocks until closed (a live socket).
type scriptedSource struct {
	frames chan *cli.WSMessage
}

func newScriptedSource(t *testing.T, frames ...*cli.WSMessage) *scriptedSource {
	t.Helper()
	s := &scriptedSource{frames: make(chan *cli.WSMessage, len(frames))}
	for _, f := range frames {
		s.frames <- f
	}
	return s
}

func (s *scriptedSource) ReadMessage() (*cli.WSMessage, error) {
	msg, ok := <-s.frames
	if !ok {
		return nil, io.EOF
	}
	return msg, nil
}

func frameOf(t *testing.T, sm wsproto.ServerMessage) *cli.WSMessage {
	t.Helper()
	raw, err := json.Marshal(sm)
	if err != nil {
		t.Fatal(err)
	}
	var msg cli.WSMessage
	if err := json.Unmarshal(raw, &msg); err != nil {
		t.Fatal(err)
	}
	return &msg
}

func chatFrame(t *testing.T, typ, content string, meta map[string]any) *cli.WSMessage {
	return frameOf(t, wsproto.ServerMessage{Type: "chat_event", Channel: "session:chat1",
		Payload: wsproto.ChatEvent{Type: typ, Content: content, Metadata: meta}})
}

func queuedFrame(t *testing.T, item string, pos int) *cli.WSMessage {
	return frameOf(t, wsproto.ServerMessage{Type: wsproto.MessageQueuedFrameType, Channel: "session:chat1",
		Payload: map[string]any{"session_id": "chat1", "item_id": item, "position": pos}})
}

func queueUpdatedFrame(t *testing.T, items ...map[string]any) *cli.WSMessage {
	if items == nil {
		items = []map[string]any{}
	}
	return frameOf(t, wsproto.ServerMessage{Type: wsproto.QueueUpdatedEventType, Channel: "session:chat1",
		Payload: map[string]any{"chat_id": "chat1", "items": items, "paused": false}})
}

func awaitTurnBounded(t *testing.T, w *queueWait) (chatEventSource, error) {
	t.Helper()
	type out struct {
		src chatEventSource
		err error
	}
	done := make(chan out, 1)
	go func() {
		src, err := w.awaitTurn()
		done <- out{src, err}
	}()
	select {
	case o := <-done:
		return o.src, o.err
	case <-time.After(5 * time.Second):
		t.Fatal("awaitTurn did not return")
		return nil, nil
	}
}

func TestQueueWait_QueuedThenOwnTurnSkipsTheBusyRun(t *testing.T) {
	src := newScriptedSource(t,
		chatFrame(t, "text", "busy run ", nil),
		queuedFrame(t, "cq_1", 2),
		chatFrame(t, "text", "still the busy run", nil),
		chatFrame(t, "done", "", nil),
		queueUpdatedFrame(t, map[string]any{"id": "cq_1", "position": 1, "state": "queued"}),
		chatFrame(t, "user_message", "hi", map[string]any{"queue_item_id": "cq_other"}),
		chatFrame(t, "text", "someone else's queued turn", nil),
		chatFrame(t, "done", "", nil),
		chatFrame(t, "user_message", "hi", map[string]any{"queue_item_id": "cq_1"}),
		chatFrame(t, "text", "my answer", nil),
		chatFrame(t, "done", "", nil),
	)
	w := newQueueWait(src, "chat1", 0, true)
	w.interrupt = make(chan os.Signal)
	defer w.close()
	turn, err := awaitTurnBounded(t, w)
	if err != nil {
		t.Fatalf("awaitTurn: %v", err)
	}
	res := collectAgentStream(turn, 5*time.Second)
	if !res.GotDone || res.Text != "my answer" {
		t.Fatalf("collected %+v, want only this send's answer", res)
	}
}

func TestQueueWait_NotBusyReplaysEverything(t *testing.T) {
	src := newScriptedSource(t,
		frameOf(t, wsproto.ServerMessage{Type: "run_begin", Channel: "session:chat1", Payload: map[string]any{}}),
		chatFrame(t, "user_message", "hi", map[string]any{"author_user_id": "u1"}),
		chatFrame(t, "text", "answer", nil),
		chatFrame(t, "done", "", nil),
	)
	w := newQueueWait(src, "chat1", 0, true)
	w.interrupt = make(chan os.Signal)
	defer w.close()
	turn, err := awaitTurnBounded(t, w)
	if err != nil {
		t.Fatalf("awaitTurn: %v", err)
	}
	if res := collectAgentStream(turn, 5*time.Second); !res.GotDone || res.Text != "answer" {
		t.Fatalf("collected %+v", res)
	}
}

func TestQueueWait_AgentBusyStillEndsTheSend(t *testing.T) {
	// A server without the queue answers a queue_if_busy send like any other.
	src := newScriptedSource(t, chatFrame(t, wsproto.AgentBusyEventType, "busy", nil))
	w := newQueueWait(src, "chat1", 0, true)
	w.interrupt = make(chan os.Signal)
	defer w.close()
	turn, err := awaitTurnBounded(t, w)
	if err != nil {
		t.Fatalf("awaitTurn: %v", err)
	}
	if res := collectAgentStream(turn, 5*time.Second); !res.Busy {
		t.Fatalf("collected %+v, want Busy", res)
	}
}

func TestQueueWait_InterruptLeavesTheMessageQueued(t *testing.T) {
	src := newScriptedSource(t, queuedFrame(t, "cq_1", 1))
	sig := make(chan os.Signal, 1)
	w := newQueueWait(src, "chat1", 0, true)
	w.interrupt = sig
	defer w.close()
	go func() {
		time.Sleep(50 * time.Millisecond)
		sig <- os.Interrupt
	}()
	_, err := awaitTurnBounded(t, w)
	var qe *queuedWaitError
	if !errors.As(err, &qe) || qe.Reason != "interrupted" {
		t.Fatalf("err = %v, want an interrupted queued wait", err)
	}
	if !strings.Contains(err.Error(), "crewship chat queue remove chat1 cq_1") {
		t.Errorf("error %q does not say how to remove the queued message", err)
	}
}

func TestQueueWait_TimeoutLeavesTheMessageQueued(t *testing.T) {
	src := newScriptedSource(t, queuedFrame(t, "cq_1", 1))
	w := newQueueWait(src, "chat1", 100*time.Millisecond, true)
	w.interrupt = make(chan os.Signal)
	defer w.close()
	_, err := awaitTurnBounded(t, w)
	var qe *queuedWaitError
	if !errors.As(err, &qe) || qe.Reason != "timeout" || !strings.Contains(err.Error(), "stays queued") {
		t.Fatalf("err = %v, want a timeout that keeps the message queued", err)
	}
}

func TestQueueWait_RemovedFromTheQueue(t *testing.T) {
	old := queueRemovedGrace
	queueRemovedGrace = 50 * time.Millisecond
	t.Cleanup(func() { queueRemovedGrace = old })
	src := newScriptedSource(t, queuedFrame(t, "cq_1", 1), queueUpdatedFrame(t))
	w := newQueueWait(src, "chat1", 0, true)
	w.interrupt = make(chan os.Signal)
	defer w.close()
	_, err := awaitTurnBounded(t, w)
	var qe *queuedWaitError
	if !errors.As(err, &qe) || qe.Reason != "removed" {
		t.Fatalf("err = %v, want removed", err)
	}
}

func TestQueueWait_DequeueBeforeEchoIsNotARemoval(t *testing.T) {
	old := queueRemovedGrace
	queueRemovedGrace = 2 * time.Second
	t.Cleanup(func() { queueRemovedGrace = old })
	src := newScriptedSource(t,
		queuedFrame(t, "cq_1", 1),
		queueUpdatedFrame(t),
		chatFrame(t, "user_message", "hi", map[string]any{"queue_item_id": "cq_1"}),
		chatFrame(t, "text", "ok", nil),
		chatFrame(t, "done", "", nil),
	)
	w := newQueueWait(src, "chat1", 0, true)
	w.interrupt = make(chan os.Signal)
	defer w.close()
	turn, err := awaitTurnBounded(t, w)
	if err != nil {
		t.Fatalf("awaitTurn: %v", err)
	}
	if res := collectAgentStream(turn, 5*time.Second); res.Text != "ok" {
		t.Fatalf("collected %+v", res)
	}
}

// queueSendServer captures each send_message payload and answers it with
// the given raw frames, keeping the socket open.
func queueSendServer(t *testing.T, answer []string) (string, func() []map[string]any) {
	t.Helper()
	var mu sync.Mutex
	var sent []map[string]any
	mux := http.NewServeMux()
	mux.Handle("/ws", websocket.Handler(func(conn *websocket.Conn) {
		defer conn.Close()
		for {
			var raw []byte
			if err := websocket.Message.Receive(conn, &raw); err != nil {
				return
			}
			var msg cli.WSMessage
			if json.Unmarshal(raw, &msg) != nil || msg.Type != "send_message" {
				continue
			}
			var payload map[string]any
			_ = json.Unmarshal(msg.Payload, &payload)
			mu.Lock()
			sent = append(sent, payload)
			mu.Unlock()
			for _, f := range answer {
				if websocket.Message.Send(conn, f) != nil {
					return
				}
			}
		}
	}))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv.URL, func() []map[string]any {
		mu.Lock()
		defer mu.Unlock()
		return append([]map[string]any(nil), sent...)
	}
}

func rawFrame(t *testing.T, m *cli.WSMessage) string {
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestRunNoStream_QueueIfBusyFlag(t *testing.T) {
	t.Run("off sends no queue_if_busy", func(t *testing.T) {
		url, sent := queueSendServer(t, []string{
			rawFrame(t, chatFrame(t, "text", "hello", nil)),
			rawFrame(t, chatFrame(t, "done", "", nil)),
		})
		setRunQueueIfBusy(false, 0)
		if _, err := captureStdoutCov(t, func() error {
			return runNoStream(url, "ws-tok", covAgentID, "chat1", "hi", true, nil, nil, 0)
		}); err != nil {
			t.Fatalf("runNoStream: %v", err)
		}
		got := sent()
		if len(got) != 1 {
			t.Fatalf("sends = %v", got)
		}
		if _, ok := got[0]["queue_if_busy"]; ok {
			t.Errorf("default send carries queue_if_busy: %v", got[0])
		}
	})
	t.Run("on sends queue_if_busy and waits for the queued turn", func(t *testing.T) {
		url, sent := queueSendServer(t, []string{
			rawFrame(t, queuedFrame(t, "cq_9", 1)),
			rawFrame(t, chatFrame(t, "text", "busy run", nil)),
			rawFrame(t, chatFrame(t, "done", "", nil)),
			rawFrame(t, chatFrame(t, "user_message", "hi", map[string]any{"queue_item_id": "cq_9"})),
			rawFrame(t, chatFrame(t, "text", "queued answer", nil)),
			rawFrame(t, chatFrame(t, "done", "", nil)),
		})
		setRunQueueIfBusy(true, 0)
		t.Cleanup(func() { setRunQueueIfBusy(false, 0) })
		out, err := captureStdoutCov(t, func() error {
			return runNoStream(url, "ws-tok", covAgentID, "chat1", "hi", true, nil, nil, 0)
		})
		if err != nil {
			t.Fatalf("runNoStream: %v", err)
		}
		if strings.TrimSpace(out) != "queued answer" {
			t.Errorf("stdout = %q, want only the queued message's answer", out)
		}
		got := sent()
		if len(got) != 1 || got[0]["queue_if_busy"] != true {
			t.Errorf("sends = %v, want queue_if_busy true", got)
		}
	})
}

func TestRunStream_QueueIfBusyTimeout(t *testing.T) {
	url, _ := queueSendServer(t, []string{rawFrame(t, queuedFrame(t, "cq_9", 3))})
	setRunQueueIfBusy(true, 1)
	t.Cleanup(func() { setRunQueueIfBusy(false, 0) })
	_, err := captureStdoutCov(t, func() error {
		return runStream(url, "ws-tok", covAgentID, "viktor", "chat1", "hi", true, nil, nil, 0)
	})
	var qe *queuedWaitError
	if !errors.As(err, &qe) || qe.Reason != "timeout" || qe.ItemID != "cq_9" {
		t.Fatalf("err = %v, want a queued-wait timeout for cq_9", err)
	}
}

func TestRunCmd_QueueIfBusyRejectsInteractive(t *testing.T) {
	newRunServerCov(t, &wsCapture{}, nil, http.StatusOK, http.StatusOK)
	setFlagCov(t, runCmd, "queue-if-busy", "true")
	setFlagCov(t, runCmd, "interactive", "true")
	err := runCmd.RunE(runCmd, []string{"viktor"})
	if err == nil || !strings.Contains(err.Error(), "--queue-if-busy") {
		t.Fatalf("err = %v", err)
	}
}

func TestChatStartForm_QueueIfBusy(t *testing.T) {
	for _, on := range []bool{false, true} {
		buf, _, err := chatStartForm("req-1", "hello", nil, on)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(buf)
		buf.cleanup()
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(string(body), `name="queue_if_busy"`); got != on {
			t.Errorf("queueIfBusy=%v: form carries queue_if_busy = %v", on, got)
		}
	}
}

func runBeginFrame(t *testing.T) *cli.WSMessage {
	return frameOf(t, wsproto.ServerMessage{Type: "run_begin", Channel: "session:chat1", Payload: map[string]any{}})
}

func TestQueueWait_RefusedBeforeSaveEndsTheSend(t *testing.T) {
	// The agent is free, but the server refuses the send before it saves the
	// user turn (a bad Page context, conflicting_intent, ...): it opens a run
	// on the channel and streams error + done, with no user_message echo.
	// The wait must hand that error to the stream loop instead of holding it
	// until --timeout (or forever).
	for name, frames := range map[string][]*cli.WSMessage{
		"error then done": {runBeginFrame(t), chatFrame(t, "error", "the page is not available", nil), chatFrame(t, "done", "", nil)},
		"done only":       {runBeginFrame(t), chatFrame(t, "done", "", nil)},
	} {
		t.Run(name, func(t *testing.T) {
			w := newQueueWait(newScriptedSource(t, frames...), "chat1", 0, true)
			w.interrupt = make(chan os.Signal)
			defer w.close()
			turn, err := awaitTurnBounded(t, w)
			if err != nil {
				t.Fatalf("awaitTurn: %v", err)
			}
			res := collectAgentStream(turn, 5*time.Second)
			if !res.GotDone && res.StreamErr == "" {
				t.Fatalf("collected %+v, want the refusal", res)
			}
			if name == "error then done" && res.StreamErr != "the page is not available" {
				t.Fatalf("StreamErr = %q, want the server's refusal", res.StreamErr)
			}
		})
	}
}

func TestQueueWait_BusyRunErrorDoesNotDecideTheSend(t *testing.T) {
	// The chat's own busy run fails while this send is undecided: its error
	// and done began before this command subscribed (no run_begin seen), so
	// they say nothing about this send. Neither does a run another queued
	// item opens.
	src := newScriptedSource(t,
		chatFrame(t, "error", "busy run failed", nil),
		chatFrame(t, "done", "", nil),
		runBeginFrame(t),
		chatFrame(t, "user_message", "other", map[string]any{"queue_item_id": "cq_other"}),
		chatFrame(t, "error", "other item failed", nil),
		chatFrame(t, "done", "", nil),
		queuedFrame(t, "cq_1", 1),
		chatFrame(t, "user_message", "hi", map[string]any{"queue_item_id": "cq_1"}),
		chatFrame(t, "text", "my answer", nil),
		chatFrame(t, "done", "", nil),
	)
	w := newQueueWait(src, "chat1", 0, true)
	w.interrupt = make(chan os.Signal)
	defer w.close()
	turn, err := awaitTurnBounded(t, w)
	if err != nil {
		t.Fatalf("awaitTurn: %v", err)
	}
	if res := collectAgentStream(turn, 5*time.Second); !res.GotDone || res.Text != "my answer" || res.StreamErr != "" {
		t.Fatalf("collected %+v, want only this send's answer", res)
	}
}

// `run --chat X --client-message-id ID`: the send carries the id; a repeat
// the server answers as already accepted ends at once, successfully, with
// no stream and nothing run again.
func TestRunNoStream_ClientMessageIDDuplicateEndsWithoutRun(t *testing.T) {
	accepted := frameOf(t, wsproto.ServerMessage{Type: wsproto.MessageAcceptedFrameType, Channel: "session:chat1",
		Payload: map[string]any{"session_id": "chat1", "client_message_id": "cm-cli", "duplicate": true, "status": wsproto.AcceptedStatusSaved, "message_id": "msg-1"}})
	url, sent := queueSendServer(t, []string{
		rawFrame(t, chatFrame(t, "text", "another run's text", nil)),
		rawFrame(t, accepted),
	})
	runClientMessageID = "cm-cli"
	t.Cleanup(func() { runClientMessageID = "" })
	out, err := captureStdoutCov(t, func() error {
		return runNoStream(url, "ws-tok", covAgentID, "chat1", "hi", true, nil, nil, 0)
	})
	if err != nil {
		t.Fatalf("runNoStream: %v", err)
	}
	if strings.TrimSpace(out) != "" {
		t.Errorf("stdout = %q, want nothing (nothing ran)", out)
	}
	got := sent()
	if len(got) != 1 || got[0]["client_message_id"] != "cm-cli" {
		t.Fatalf("sends = %v, want one send with the client_message_id", got)
	}
	if _, ok := got[0]["queue_if_busy"]; ok {
		t.Errorf("--client-message-id alone sent queue_if_busy: %v", got[0])
	}
}

// A repeat whose original was queued and then removed is an error: nothing
// ran, and it says so.
func TestRunStream_ClientMessageIDDuplicateRemoved(t *testing.T) {
	accepted := frameOf(t, wsproto.ServerMessage{Type: wsproto.MessageAcceptedFrameType, Channel: "session:chat1",
		Payload: map[string]any{"session_id": "chat1", "client_message_id": "cm-gone", "duplicate": true, "status": wsproto.AcceptedStatusRemoved, "item_id": "cq_1"}})
	url, _ := queueSendServer(t, []string{rawFrame(t, accepted)})
	runClientMessageID = "cm-gone"
	t.Cleanup(func() { runClientMessageID = "" })
	_, err := captureStdoutCov(t, func() error {
		return runStream(url, "ws-tok", covAgentID, "viktor", "chat1", "hi", true, nil, nil, 0)
	})
	if err == nil || !strings.Contains(err.Error(), "removed") {
		t.Fatalf("err = %v, want the removed original named", err)
	}
}

// A repeat whose original still waits in the queue (message_queued with
// duplicate) waits for that original's turn like any queued send.
func TestQueueWait_DuplicateStillQueuedWaitsForTheOriginal(t *testing.T) {
	dup := frameOf(t, wsproto.ServerMessage{Type: wsproto.MessageQueuedFrameType, Channel: "session:chat1",
		Payload: map[string]any{"session_id": "chat1", "item_id": "cq_7", "position": 1, "duplicate": true}})
	src := newScriptedSource(t,
		dup,
		chatFrame(t, "user_message", "hi", map[string]any{"queue_item_id": "cq_7"}),
		chatFrame(t, "text", "the original's answer", nil),
		chatFrame(t, "done", "", nil),
	)
	w := newQueueWait(src, "chat1", 0, true)
	w.interrupt = make(chan os.Signal)
	defer w.close()
	turn, err := awaitTurnBounded(t, w)
	if err != nil {
		t.Fatalf("awaitTurn: %v", err)
	}
	if res := collectAgentStream(turn, 5*time.Second); res.Text != "the original's answer" {
		t.Fatalf("collected %+v", res)
	}
}

func TestRunCmd_ClientMessageIDNeedsChat(t *testing.T) {
	newRunServerCov(t, &wsCapture{}, nil, http.StatusOK, http.StatusOK)
	setFlagCov(t, runCmd, "client-message-id", "cm-1")
	err := runCmd.RunE(runCmd, []string{"viktor"})
	if err == nil || !strings.Contains(err.Error(), "--chat") {
		t.Fatalf("err = %v, want --client-message-id to need --chat", err)
	}
}

func TestValidCLIClientMessageID(t *testing.T) {
	for id, want := range map[string]bool{
		"cm-1": true, "web:01HZX.abc_DEF-9": true, strings.Repeat("a", 128): true,
		"": false, strings.Repeat("a", 129): false, "has space": false, "ünicode": false,
	} {
		if got := validCLIClientMessageID(id); got != want {
			t.Errorf("validCLIClientMessageID(%q) = %v, want %v", id, got, want)
		}
	}
}
