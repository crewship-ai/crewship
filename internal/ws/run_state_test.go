package ws

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"
)

// Chat recovery (PRD 6.0 O2/O5): every authorized resume is answered with one
// run_state frame, also when nothing is replayed. These tests pin that a run
// which finished between the client's history read and its resume is
// announced with its revision, that a live run reads "running" and arrives
// after its replay, and that a denied resume says nothing at all.

type fakeRunStateProvider struct {
	mu       sync.Mutex
	revision int64
	status   string
	calls    []bool
}

func (p *fakeRunStateProvider) ChatRunState(_ context.Context, chatID string, active bool) (any, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls = append(p.calls, active)
	status := p.status
	if active {
		status = "running"
	}
	return map[string]any{"session_id": chatID, "status": status, "revision": p.revision, "partial_saved": false}, nil
}

func resumeFrame(t *testing.T, chatID string, lastSeq int64) ClientMessage {
	t.Helper()
	body, _ := json.Marshal(resumePayload{ChatID: chatID, LastSeq: lastSeq})
	return ClientMessage{Type: "resume", Payload: body}
}

// readFrames drains c until a run_state frame arrives (returned last) or the
// deadline passes.
func readUntilRunState(t *testing.T, c *Client) []ServerMessage {
	t.Helper()
	var got []ServerMessage
	deadline := time.After(2 * time.Second)
	for {
		select {
		case raw := <-c.send:
			var msg ServerMessage
			if err := json.Unmarshal(raw, &msg); err != nil {
				t.Fatalf("decode frame: %v", err)
			}
			got = append(got, msg)
			if msg.Type == "run_state" {
				return got
			}
		case <-deadline:
			t.Fatalf("no run_state frame; got %+v", got)
		}
	}
}

func runStatePayload(t *testing.T, msg ServerMessage) map[string]any {
	t.Helper()
	p, ok := msg.Payload.(map[string]any)
	if !ok {
		t.Fatalf("run_state payload = %T, want object", msg.Payload)
	}
	return p
}

func TestResume_FinishedRunAnswersRunStateWithRevision(t *testing.T) {
	t.Parallel()
	hub := newRunningHub(t)
	hub.SetChannelAuthorizer(allowAllAuthorizer{})
	provider := &fakeRunStateProvider{revision: 4, status: "completed"}
	hub.SetRunStateProvider(provider)

	// A run streamed and finished before this client resumed: the history it
	// read may predate the persisted reply.
	run := hub.BeginSessionRun("c1")
	run.Emit(ChatEvent{Type: "text", Content: "hello"})
	run.Emit(ChatEvent{Type: "done"})
	run.End()

	c := newClient(t, hub, "u1")
	c.handleResume(resumeFrame(t, "c1", 0))
	frames := readUntilRunState(t, c)
	if len(frames) != 1 {
		t.Fatalf("frames = %+v, want only run_state (a finished run is never replayed)", frames)
	}
	state := runStatePayload(t, frames[0])
	if state["status"] != "completed" || state["revision"] != float64(4) || state["session_id"] != "c1" {
		t.Fatalf("run_state = %+v, want completed at revision 4 for c1", state)
	}
	if frames[0].Channel != "session:c1" {
		t.Fatalf("run_state channel = %q", frames[0].Channel)
	}
	if len(provider.calls) != 1 || provider.calls[0] {
		t.Fatalf("provider calls = %v, want one call with active=false", provider.calls)
	}
}

func TestResume_NoRunEverAnswersRunState(t *testing.T) {
	t.Parallel()
	hub := newRunningHub(t)
	hub.SetChannelAuthorizer(allowAllAuthorizer{})
	hub.SetRunStateProvider(&fakeRunStateProvider{status: "idle"})

	c := newClient(t, hub, "u1")
	c.handleResume(resumeFrame(t, "fresh", 0))
	frames := readUntilRunState(t, c)
	if got := runStatePayload(t, frames[len(frames)-1])["status"]; got != "idle" {
		t.Fatalf("status = %v, want idle", got)
	}
}

func TestResume_RunningRunReplaysThenAnswersRunning(t *testing.T) {
	t.Parallel()
	hub := newRunningHub(t)
	hub.SetChannelAuthorizer(allowAllAuthorizer{})
	hub.SetRunStateProvider(&fakeRunStateProvider{revision: 2, status: "completed"})

	run := hub.BeginSessionRun("c2")
	defer run.End()
	run.Emit(ChatEvent{Type: "text", Content: "partial"})

	c := newClient(t, hub, "u1")
	c.handleResume(resumeFrame(t, "c2", 0))
	frames := readUntilRunState(t, c)
	if len(frames) < 3 {
		t.Fatalf("frames = %+v, want run_begin, the text and then run_state", frames)
	}
	if frames[0].Type != "run_begin" || frames[1].Type != "chat_event" {
		t.Fatalf("replay order = %s, %s", frames[0].Type, frames[1].Type)
	}
	if got := runStatePayload(t, frames[len(frames)-1])["status"]; got != "running" {
		t.Fatalf("status = %v, want running", got)
	}
}

func TestResume_WithoutProviderStillAnswers(t *testing.T) {
	t.Parallel()
	hub := newRunningHub(t)
	hub.SetChannelAuthorizer(allowAllAuthorizer{})
	c := newClient(t, hub, "u1")

	c.handleResume(resumeFrame(t, "c3", 0))
	if got := runStatePayload(t, readUntilRunState(t, c)[0])["status"]; got != "idle" {
		t.Fatalf("status = %v, want idle", got)
	}

	run := hub.BeginSessionRun("c3")
	defer run.End()
	c.handleResume(resumeFrame(t, "c3", 0))
	frames := readUntilRunState(t, c)
	if got := runStatePayload(t, frames[len(frames)-1])["status"]; got != "running" {
		t.Fatalf("status = %v, want running", got)
	}
}

func TestResume_DeniedSendsNoRunState(t *testing.T) {
	t.Parallel()
	hub := newRunningHub(t)
	hub.SetChannelAuthorizer(denyAllAuthorizer{})
	provider := &fakeRunStateProvider{revision: 9, status: "completed"}
	hub.SetRunStateProvider(provider)
	c := newClient(t, hub, "intruder")

	c.handleResume(resumeFrame(t, "secret", 0))
	select {
	case raw := <-c.send:
		t.Fatalf("denied resume answered %s; it must not reveal anything about the chat", raw)
	case <-time.After(200 * time.Millisecond):
	}
	if len(provider.calls) != 0 {
		t.Fatalf("provider was consulted for a denied resume")
	}
}
