package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/websocket"

	"github.com/crewship-ai/crewship/internal/auth"
	"github.com/crewship-ai/crewship/internal/chatbridge"
	"github.com/crewship-ai/crewship/internal/ws"
)

// resumeFunc is a chat handler that gives a resumed message its run.
type resumeFunc func(ctx context.Context, content string, emit func(ws.ChatEvent)) error

func (f resumeFunc) HandleChatMessage(ctx context.Context, _, _, content string, emit func(ws.ChatEvent), _ ...ws.ChatMessageOption) error {
	return f(ctx, content, emit)
}

const resumeStopChat = "chat-stop"

// resumeStopRig is resumeTestRig with a hub that takes sockets. stop presses Stop
// as user-1 and returns the server's answer.
func resumeStopRig(t *testing.T) (h *ProvisioningHandler, hub *ws.Hub, job *ProvisionJob, stop func() (cancelled bool, reason string)) {
	t.Helper()
	h, _, crewID, _ := resumeTestRig(t, "")
	validator, err := auth.NewJWTValidator("synthetic-resume-stop-test-secret")
	if err != nil {
		t.Fatal(err)
	}
	hub = ws.NewHub(newTestLogger(), nil, validator, ws.NopSessionsForTests)
	hub.SetChannelAuthorizer(resumeAskChannelAuth{})
	h.wsHub = hub
	hub.SetDeferredChatStopper(h.stopDeferredMessages)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); hub.Run(ctx) }()
	server := httptest.NewServer(http.HandlerFunc(hub.HandleUpgrade))
	t.Cleanup(func() { server.Close(); cancel(); <-done })
	conn, err := websocket.Dial("ws"+strings.TrimPrefix(server.URL, "http"), "", server.URL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	ticket, err := validator.IssueWSTicket("user-1", "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := websocket.JSON.Send(conn, map[string]any{"type": "auth", "token": ticket}); err != nil {
		t.Fatal(err)
	}
	job = covJob(crewID)
	h.jobs[crewID] = job
	return h, hub, job, func() (bool, string) {
		t.Helper()
		if err := websocket.JSON.Send(conn, map[string]any{"type": "cancel_message", "payload": map[string]any{"session_id": resumeStopChat, "request_id": "stop-1"}}); err != nil {
			t.Fatal(err)
		}
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		for {
			var f struct {
				Type    string `json:"type"`
				Payload struct {
					Cancelled bool   `json:"cancelled"`
					Reason    string `json:"reason"`
				} `json:"payload"`
			}
			if err := websocket.JSON.Receive(conn, &f); err != nil {
				t.Fatalf("no answer to the stop: %v", err)
			}
			if f.Type == "cancel_result" {
				return f.Payload.Cancelled, f.Payload.Reason
			}
		}
	}
}

func deferredMessage(user, content string) chatbridge.PendingChatMessage {
	return chatbridge.PendingChatMessage{UserID: user, ChatID: resumeStopChat, Content: content}
}

// wantStreamEnd reads the chat until its "done". By then its author can send again.
func wantStreamEnd(t *testing.T, hub *ws.Hub, obs *ws.Observer) {
	t.Helper()
	for {
		switch ev := nextChatEvent(t, obs); ev.Type {
		case "done":
			if hub.ChatRunActive("user-1", resumeStopChat) {
				t.Error("the stream has ended, but the next message would be refused")
			}
			return
		case "error":
			t.Fatalf("a stop is shown as an error: %q", ev.Content)
		}
	}
}

// stoppedRun is how the bridge returns from a run that a person stopped.
var stoppedRun = errors.Join(ws.ErrRunCancelled, context.Canceled)

// The first message of a new crew runs once its environment is built. Stop ends
// that run like any other.
func TestResumedMessageCanBeStopped(t *testing.T) {
	h, hub, job, stop := resumeStopRig(t)
	obs := hub.AddObserver("session:"+resumeStopChat, "user-1", 16)
	defer hub.RemoveObserver("session:"+resumeStopChat, obs)
	working := make(chan struct{})
	h.chatResumer = resumeFunc(func(ctx context.Context, _ string, emit func(ws.ChatEvent)) error {
		emit(ws.ChatEvent{Type: "text", Content: "working"})
		close(working)
		select {
		case <-ctx.Done():
			return stoppedRun
		case <-time.After(8 * time.Second):
			return errors.New("the stop never reached the run")
		}
	})
	job.Status = "completed"
	h.AttachPendingMessage(job.CrewID, deferredMessage("user-1", "first"))
	<-working
	if cancelled, reason := stop(); !cancelled {
		t.Fatalf("stop not confirmed: %q", reason)
	}
	wantStreamEnd(t, hub, obs)
}

// A stop that comes while the environment is still being built leaves nothing
// that starts by itself later. Somebody else's message stays.
func TestStopDuringBuildWithdrawsTheMessage(t *testing.T) {
	h, hub, job, stop := resumeStopRig(t)
	obs := hub.AddObserver("session:"+resumeStopChat, "user-1", 16)
	defer hub.RemoveObserver("session:"+resumeStopChat, obs)
	started := make(chan string, 4)
	h.chatResumer = resumeFunc(func(ctx context.Context, content string, emit func(ws.ChatEvent)) error {
		if ws.StopRequested(ctx) {
			emit(ws.ChatEvent{Type: "message_saved"})
			return stoppedRun
		}
		started <- content
		return nil
	})
	h.AttachPendingMessage(job.CrewID, deferredMessage("user-1", "mine"))
	second := deferredMessage("user-1", "mine too")
	second.Opts.UserMessagePersisted, second.Opts.OriginalTriggerMessageID = true, "m-2"
	h.AttachPendingMessage(job.CrewID, second)
	h.AttachPendingMessage(job.CrewID, deferredMessage("user-2", "theirs"))
	if cancelled, reason := stop(); !cancelled {
		t.Fatalf("stop not confirmed: %q", reason)
	}
	wantStreamEnd(t, hub, obs)
	wantStreamEnd(t, hub, obs)
	if cancelled, _ := stop(); cancelled {
		t.Fatal("a second stop found something to stop")
	}
	h.mu.Lock()
	pending := job.Pending
	job.Pending, job.Status = nil, "completed"
	h.mu.Unlock()
	h.resumePending(pending)
	if got := <-started; got != "theirs" {
		t.Fatalf("%q ran", got)
	}
	select {
	case got := <-started:
		t.Fatalf("%q ran after its stop", got)
	case <-time.After(100 * time.Millisecond):
	}
}

// Several messages can wait for one build. A stop of the one that runs is a stop
// of its author's work in the chat; somebody else's message still runs.
func TestStopEndsTheAuthorsOtherDeferredMessages(t *testing.T) {
	h, hub, _, stop := resumeStopRig(t)
	obs := hub.AddObserver("session:"+resumeStopChat, "user-1", 32)
	defer hub.RemoveObserver("session:"+resumeStopChat, obs)
	started := make(chan string, 4)
	h.chatResumer = resumeFunc(func(ctx context.Context, content string, emit func(ws.ChatEvent)) error {
		if !ws.StopRequested(ctx) {
			started <- content
			if content == "first" {
				<-ctx.Done()
			}
		}
		if ws.StopRequested(ctx) {
			emit(ws.ChatEvent{Type: "message_saved"})
			return stoppedRun
		}
		return nil
	})
	h.resumePending([]chatbridge.PendingChatMessage{deferredMessage("user-1", "first"), deferredMessage("user-1", "second"), deferredMessage("user-2", "theirs")})
	if got := <-started; got != "first" {
		t.Fatalf("%q ran first", got)
	}
	if cancelled, reason := stop(); !cancelled {
		t.Fatalf("stop not confirmed: %q", reason)
	}
	wantStreamEnd(t, hub, obs)
	wantStreamEnd(t, hub, obs)
	if got := <-started; got != "theirs" {
		t.Fatalf("%q ran after the stop", got)
	}
}

// A message that waits for another run of the chat can be stopped as well.
func TestResumedMessageCanBeStoppedWhileItWaits(t *testing.T) {
	h, hub, job, stop := resumeStopRig(t)
	obs := hub.AddObserver("session:"+resumeStopChat, "user-1", 16)
	defer hub.RemoveObserver("session:"+resumeStopChat, obs)
	waiting := make(chan struct{})
	h.chatResumer = resumeFunc(func(ctx context.Context, _ string, emit func(ws.ChatEvent)) error {
		if ws.StopRequested(ctx) {
			emit(ws.ChatEvent{Type: "message_saved"})
			return stoppedRun
		}
		close(waiting) // a second attempt without the stop would panic
		return ws.ErrAgentBusy
	})
	job.Status = "completed"
	h.AttachPendingMessage(job.CrewID, deferredMessage("user-1", "first"))
	<-waiting
	if cancelled, reason := stop(); !cancelled {
		t.Fatalf("stop not confirmed: %q", reason)
	}
	wantStreamEnd(t, hub, obs)
}

// The author's other run in the chat keeps its own stop. The resumed message
// waits for it and is then the one that Stop ends.
func TestResumedMessageWaitsForTheAuthorsOtherRun(t *testing.T) {
	h, hub, job, stop := resumeStopRig(t)
	_, other := ws.NewRunStop(t.Context())
	defer other.End()
	release, ok := hub.RegisterStoppableRun("user-1", resumeStopChat, other)
	if !ok {
		t.Fatal("register the other run")
	}
	waited := make(chan struct{}, 64)
	h.resumeSleep = func(ctx context.Context, d time.Duration) bool {
		if d >= busyResumeDelay {
			waited <- struct{}{}
			<-time.After(20 * time.Millisecond)
		}
		return ctx.Err() == nil
	}
	working := make(chan struct{})
	h.chatResumer = resumeFunc(func(ctx context.Context, _ string, _ func(ws.ChatEvent)) error {
		close(working)
		<-ctx.Done()
		return stoppedRun
	})
	job.Status = "completed"
	h.AttachPendingMessage(job.CrewID, deferredMessage("user-1", "first"))
	<-waited
	select {
	case <-working:
		t.Fatal("it ran beside the other run, where no stop finds it")
	default:
	}
	release(nil)
	<-working
	if cancelled, reason := stop(); !cancelled {
		t.Fatalf("stop not confirmed: %q", reason)
	}
}

// A stop of the agent itself ends the chat's stream too.
func TestResumedMessageEndsWithTheAgentsStop(t *testing.T) {
	h, hub, job, _ := resumeStopRig(t)
	obs := hub.AddObserver("session:"+resumeStopChat, "user-1", 16)
	defer hub.RemoveObserver("session:"+resumeStopChat, obs)
	h.chatResumer = resumeFunc(func(context.Context, string, func(ws.ChatEvent)) error {
		return fmt.Errorf("run agent: %w", ws.ErrRunStopped)
	})
	job.Status = "completed"
	h.AttachPendingMessage(job.CrewID, deferredMessage("user-1", "first"))
	wantStreamEnd(t, hub, obs)
}

// A message that panics leaves no run behind that would refuse the next one.
func TestResumedMessagePanicFreesTheChat(t *testing.T) {
	h, hub, job, _ := resumeStopRig(t)
	h.chatResumer = resumeFunc(func(context.Context, string, func(ws.ChatEvent)) error { panic("synthetic") })
	h.resumeOne(h.wait(deferredMessage("user-1", "first"))[0], nil)
	if hub.ChatRunActive("user-1", resumeStopChat) || len(h.resumeWaits) != 0 {
		t.Fatalf("left behind: run %v, waits %d (%s)", hub.ChatRunActive("user-1", resumeStopChat), len(h.resumeWaits), job.CrewID)
	}
}

// Without a free place for the agent the answer is final: the person is told to
// send the message again, so it must not start by itself once there is one.
func TestResumedMessageRefusedForCapacityStaysRefused(t *testing.T) {
	for want, cause := range map[string]error{
		"this crew already runs as many agents": errors.Join(ws.ErrCrewCapacity, ws.ErrServerCapacity),
		"the server has no":                     ws.ErrServerCapacity,
		"the agent is busy with another run":    errors.New("slot held"),
	} {
		t.Run(want, func(t *testing.T) {
			h, hub, job, _ := resumeStopRig(t)
			obs := hub.AddObserver("session:"+resumeStopChat, "user-1", 16)
			defer hub.RemoveObserver("session:"+resumeStopChat, obs)
			h.resumeSleep = func(context.Context, time.Duration) bool { return true }
			r := &recordingResumer{fakeChatResumer: newFakeChatResumer()}
			var attempts atomic.Int32
			h.chatResumer = refusingResumer{r, &attempts, fmt.Errorf("create durable run: %w: %w: %w", chatbridge.ErrChatCapacityUnavailable, cause, ws.ErrAgentBusy)}
			job.Status = "completed"
			msg := deferredMessage("user-1", "first")
			msg.Opts.UserMessagePersisted, msg.Opts.OriginalTriggerMessageID = true, "m-1"
			h.AttachPendingMessage(job.CrewID, msg)
			wantStreamEnd(t, hub, obs)
			if n := attempts.Load(); n != 1 {
				t.Fatalf("a refused message was tried %d times", n)
			}
			if got := r.reasonList(); len(got) != 1 || !strings.Contains(got[0], want) {
				t.Fatalf("reasons = %q", got)
			}
			select {
			case f := <-obs.Frames():
				t.Fatalf("after the end of the stream: %s", f)
			case <-time.After(50 * time.Millisecond):
			}
		})
	}
}

// The same refusal from the check before the start also names what is full.
func TestResumedMessageRefusedBeforeItsStartNamesTheFullCrew(t *testing.T) {
	h, hub, job, _ := resumeStopRig(t)
	obs := hub.AddObserver("session:"+resumeStopChat, "user-1", 16)
	defer hub.RemoveObserver("session:"+resumeStopChat, obs)
	r := &recordingResumer{fakeChatResumer: newFakeChatResumer()}
	var attempts atomic.Int32
	h.chatResumer = refusingResumer{r, &attempts, fmt.Errorf("agent a: %w: %w: %w", errors.Join(ws.ErrCrewCapacity, ws.ErrServerCapacity), chatbridge.ErrAgentBusyElsewhere, ws.ErrAgentBusy)}
	job.Status = "completed"
	msg := deferredMessage("user-1", "first")
	msg.Opts.UserMessagePersisted, msg.Opts.OriginalTriggerMessageID = true, "m-1"
	h.AttachPendingMessage(job.CrewID, msg)
	deadline := time.Now().Add(10 * time.Second)
	for len(r.reasonList()) == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := r.reasonList(); len(got) != 1 || !strings.Contains(got[0], "this crew already runs as many agents") {
		t.Fatalf("reasons = %q, want the full crew named", got)
	}
}

type refusingResumer struct {
	*recordingResumer
	attempts *atomic.Int32
	err      error
}

func (r refusingResumer) HandleChatMessage(context.Context, string, string, string, func(ws.ChatEvent), ...ws.ChatMessageOption) error {
	r.attempts.Add(1)
	return r.err
}

// A message the bridge keeps waiting for a place is no refusal: nothing tells
// the person to send it again.
func TestResumedMessageThatWaitsForAPlaceIsNotRefused(t *testing.T) {
	h, hub, job, _ := resumeStopRig(t)
	obs := hub.AddObserver("session:"+resumeStopChat, "user-1", 16)
	defer hub.RemoveObserver("session:"+resumeStopChat, obs)
	h.resumeSleep = func(context.Context, time.Duration) bool { return true }
	r := &recordingResumer{fakeChatResumer: newFakeChatResumer()}
	var attempts atomic.Int32
	h.chatResumer = refusingResumer{r, &attempts, fmt.Errorf("create durable run: %w: %w: %w", chatbridge.ErrChatCapacityUnavailable, ws.ErrWaitsForPlace, ws.ErrServerCapacity)}
	job.Status = "completed"
	msg := deferredMessage("user-1", "first")
	msg.Opts.UserMessagePersisted, msg.Opts.OriginalTriggerMessageID = true, "m-1"
	h.AttachPendingMessage(job.CrewID, msg)
	wantStreamEnd(t, hub, obs)
	if got := r.reasonList(); attempts.Load() != 1 || len(got) != 0 {
		t.Fatalf("%d attempts, reasons %q; want one attempt and no refusal", attempts.Load(), got)
	}
}
