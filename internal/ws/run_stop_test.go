package ws

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/logging"
)

// A person is told that a stop was accepted only once it is stored. A server
// that is going down and cannot store it says so instead.
func TestStopDuringShutdownIsStoredOrRefused(t *testing.T) {
	broken := errors.New("store closed")
	for _, tc := range []struct {
		name     string
		record   func() (bool, error)
		shutdown bool
		taken    bool
	}{
		{"stored while the server goes down", func() (bool, error) { return true, nil }, true, true},
		{"not stored while the server goes down", func() (bool, error) { return false, nil }, true, false},
		{"the run is not known yet while the server goes down", nil, true, false},
		{"the store fails", func() (bool, error) { return false, broken }, false, false},
		{"the store fails while the server goes down", func() (bool, error) { return false, broken }, true, false},
		{"stored", func() (bool, error) { return true, nil }, false, true},
		{"the run is not known yet", nil, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hub := NewHub(logging.New("error", "json", io.Discard), nil, defaultTestValidator(t), NopSessionsForTests)
			server, shutdown := context.WithCancel(context.Background())
			defer shutdown()
			go hub.Run(server)
			waitFor(t, func() bool { return hub.baseRunContext().Done() != nil }, "the hub runs")
			h := &confirmationHandler{started: make(chan context.Context, 1), release: make(chan struct{})}
			hub.SetChatHandler(h)
			c := newClient(t, hub, "u1")
			c.handleSendMessage(ClientMessage{Type: "send_message", Payload: json.RawMessage(`{"session_id":"s1","content":"hello"}`)})
			var run context.Context
			select {
			case run = <-h.started:
			case <-time.After(2 * time.Second):
				t.Fatal("the run did not start")
			}
			if tc.record != nil {
				OnStopRequest(run, tc.record)
			}
			if tc.shutdown {
				shutdown()
				<-run.Done()
				if StopRequested(run) {
					t.Fatal("a shutdown read as a person's stop")
				}
			}
			requestCancel(c, "s1", "stop")
			frames := ""
			for _, f := range drainCancelFrames(c, 50*time.Millisecond) {
				raw, _ := json.Marshal(f)
				frames += string(raw)
			}
			if got := strings.Contains(frames, "cancel_accepted"); got != tc.taken {
				t.Errorf("accepted = %v, want %v: %s", got, tc.taken, frames)
			}
			if got := strings.Contains(frames, CancelReasonNotTaken); got == tc.taken {
				t.Errorf("refused = %v, want %v: %s", got, !tc.taken, frames)
			}
			if got := StopRequested(run); got != tc.taken {
				t.Errorf("the run was stopped = %v, want %v", got, tc.taken)
			}
			close(h.release)
			waitFor(t, func() bool { hub.cancelMu.Lock(); defer hub.cancelMu.Unlock(); return len(hub.runStops) == 0 }, "the run left the registry")
		})
	}
}

// The run left the registry of a server that goes down before its agent ended.
func TestStopAfterTheRunLeftAServerGoingDownIsRefused(t *testing.T) {
	hub := NewHub(logging.New("error", "json", io.Discard), nil, defaultTestValidator(t), NopSessionsForTests)
	hub.SetDetachedChatStopper(func(context.Context, string, string) (bool, string) { return false, "" })
	server, shutdown := context.WithCancel(context.Background())
	go hub.Run(server)
	waitFor(t, func() bool { return hub.baseRunContext().Done() != nil }, "the hub runs")
	c := newClient(t, hub, "u1")
	shutdown()
	requestCancel(c, "s1", "stop")
	var frames string
	for _, f := range drainCancelFrames(c, 200*time.Millisecond) {
		raw, _ := json.Marshal(f)
		frames += string(raw)
	}
	if !strings.Contains(frames, CancelReasonNotTaken) {
		t.Fatalf("frames = %s", frames)
	}
}
