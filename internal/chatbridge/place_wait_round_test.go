package chatbridge

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/chatqueue"
	"github.com/crewship-ai/crewship/internal/conversation"
	"github.com/crewship-ai/crewship/internal/logcollector"
	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/work"
	"github.com/crewship-ai/crewship/internal/ws"
)

func saveUserTurn(t *testing.T, conv *conversation.Store, chatID, messageID, text string) {
	t.Helper()
	if err := conv.Append(t.Context(), chatID, conversation.Message{ID: messageID, Role: conversation.RoleUser, Content: text, AuthorUserID: "user-1", Timestamp: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
}

// The server went down after it recorded the wait and before the chat said so.
func TestPlaceWait_ALostNoteDoesNotHoldTheChatForever(t *testing.T) {
	c := successContainer()
	before, q, conv := twoAgentFixture(t, queueChatInfo(), c)
	saveUserTurn(t, conv, "chat-b", "b1", "B1")
	if err := q.AddWait(t.Context(), chatqueue.Wait{ChatID: "chat-b", MessageID: "b1", UserID: "user-1", AgentID: "agent-2",
		Reason: chatqueue.WaitPlace, Authority: encodeAuthority(authorityOf(t, before, "chat-b"))}); err != nil {
		t.Fatal(err)
	}
	log := slog.Default()
	var ctr provider.ContainerProvider = c
	b := New(orchestrator.New(ctr, &memState{data: make(map[string]map[string][]byte)}, log), ctr, conv, logcollector.NewWriter(t.TempDir(), log), before.resolver, BridgeConfig{}, log)
	b.SetChatQueue(q, nil)
	door := &crewDoor{}
	door.open.Store(true)
	b.SetChatLedger(door)
	b.pokePlaceWaits()
	waitForWithin(t, independentAgentWait, "the message to run", func() bool { return c.runs.Load() == 1 })
	placeDone(t, b, "chat-b")
	b.sweepPlaceWaits(t.Context())
	notes := 0
	msgs, err := conv.Read(t.Context(), "chat-b", 0, 50)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range msgs {
		if m.ID == "notrun-b1" {
			notes++
		}
	}
	if notes != 1 || c.runs.Load() != 1 {
		t.Errorf("%d notes and %d runs, want one of each", notes, c.runs.Load())
	}
}

// Two messages were saved during the build. The place comes free between them.
func TestPlaceWait_TheSecondSavedMessageWaitsBehindTheFirst(t *testing.T) {
	c := successContainer()
	b, _, conv := twoAgentFixture(t, queueChatInfo(), c)
	door := &crewDoor{}
	b.SetChatLedger(door)
	if err := resumeSaved(t, b, conv, "chat-b", "b1", "B1", optIn, func(ws.ChatEvent) {}); !errors.Is(err, ws.ErrWaitsForPlace) {
		t.Fatal(err)
	}
	door.open.Store(true)
	err := resumeSaved(t, b, conv, "chat-b", "b2", "B2", optIn, func(ws.ChatEvent) {})
	if !errors.Is(err, ws.ErrWaitsForPlace) || errors.Is(err, ws.ErrCrewCapacity) {
		t.Fatalf("the second message: %v, want it to wait behind the first and not for a full crew", err)
	}
	if !transcriptHas(conv, "chat-b", waitsBehindText) {
		t.Error("the chat does not say what the second message waits for")
	}
	b.pokePlaceWaits()
	waitForWithin(t, independentAgentWait, "both messages to run", func() bool { return c.runs.Load() == 2 })
	placeDone(t, b, "chat-b")
	msgs, err := conv.Read(t.Context(), "chat-b", 0, 50)
	if err != nil {
		t.Fatal(err)
	}
	answers := 0
	for _, m := range msgs {
		if m.Role == conversation.RoleAssistant {
			answers++
		}
	}
	if answers != 2 {
		t.Errorf("%d answers, want 2", answers)
	}
}

// oneAgentFree has a place for free only.
type oneAgentFree struct{ free string }

func (l oneAgentFree) HostChatAdmission(_ context.Context, agentID, _ string, _ []string) (work.ChatAdmission, error) {
	return work.ChatAdmission{Open: agentID == l.free, CrewFull: agentID != l.free}, nil
}

// Many older messages of a full crew do not hide one that can start.
func TestPlaceWait_AFullCrewDoesNotHoldTheOthers(t *testing.T) {
	c := successContainer()
	b, q, conv := twoAgentFixture(t, queueChatInfo(), c)
	authority := encodeAuthority(authorityOf(t, b, "chat-b"))
	for i := range 60 {
		if err := q.AddWait(t.Context(), chatqueue.Wait{ChatID: "chat-m1", MessageID: fmt.Sprintf("m%d", i), UserID: "user-1", AgentID: "agent-1", Reason: chatqueue.WaitPlace, Authority: authority}); err != nil {
			t.Fatal(err)
		}
	}
	door := &crewDoor{}
	b.SetChatLedger(door)
	if err := resumeSaved(t, b, conv, "chat-b", "b1", "B1", optIn, func(ws.ChatEvent) {}); !errors.Is(err, ws.ErrWaitsForPlace) {
		t.Fatal(err)
	}
	b.SetChatLedger(oneAgentFree{free: "agent-2"})
	b.pokePlaceWaits()
	waitForWithin(t, independentAgentWait, "the message of the free agent to run", func() bool { return c.runs.Load() == 1 })
	placeDone(t, b, "chat-b")
}

// The chat's own parked turn is in the way: the chat says so, once, and does
// not go on blaming a full crew.
func TestPlaceWait_SaysThatThePreviousTurnIsHeld(t *testing.T) {
	was := heldNoteAfter
	heldNoteAfter = 0
	t.Cleanup(func() { heldNoteAfter = was })
	c := successContainer()
	b, _, conv := twoAgentFixture(t, queueChatInfo(), c)
	b.SetChatLedger(&crewDoor{})
	if err := resumeSaved(t, b, conv, "chat-b", "b1", "B1", optIn, func(ws.ChatEvent) {}); !errors.Is(err, ws.ErrWaitsForPlace) {
		t.Fatal(err)
	}
	b.SetChatLedger(heldLedger{admission: work.ChatAdmission{SessionBusy: true},
		hold: &work.ReconciliationHold{WorkID: "work-parked", SessionID: "chat-b", HostChat: true, AuthorizedBy: "user-1"}})
	b.sweepPlaceWaits(t.Context())
	b.sweepPlaceWaits(t.Context())
	if reason := b.capacityWait("chat-b"); reason != "" {
		t.Errorf("held reason = %q, want none: capacity is not what it waits for", reason)
	}
	msgs, err := conv.Read(t.Context(), "chat-b", 0, 50)
	if err != nil {
		t.Fatal(err)
	}
	notes := 0
	for _, m := range msgs {
		if strings.Contains(m.Content, "work-parked") && strings.Contains(m.Content, "crewship chat stop chat-b") {
			notes++
		}
	}
	if notes != 1 || len(placeWaits(t, b, "chat-b")) != 1 {
		t.Errorf("%d notes about the held turn, waits %+v; want one note and the message still waiting", notes, placeWaits(t, b, "chat-b"))
	}
	// Once it is said, a look no longer reads the whole chat.
	if held, _ := b.placeHeld.Load("b1"); held != (heldNoted{}) {
		t.Errorf("the note is not remembered: %v", held)
	}
	if stopped, err := b.StopWaiting(t.Context(), "user-1", "chat-b"); err != nil || stopped != ws.StopTookBack {
		t.Fatal(stopped, err)
	}
	if held, ok := b.placeHeld.Load("b1"); ok {
		t.Errorf("a message that was taken back is remembered as held: %v", held)
	}
}

// Stop in a chat where nothing runs takes back the person's own waiting
// messages, but not one that is starting.
func TestPlaceWait_AStopWithNothingRunningTakesItBack(t *testing.T) {
	c := successContainer()
	b, q, conv := twoAgentFixture(t, queueChatInfo(), c)
	var _ ws.WaitingMessageStopper = b
	door := &crewDoor{}
	b.SetChatLedger(door)
	if err := resumeSaved(t, b, conv, "chat-b", "b1", "B1", optIn, func(ws.ChatEvent) {}); !errors.Is(err, ws.ErrWaitsForPlace) {
		t.Fatal(err)
	}
	stop := func(userID, want string) {
		t.Helper()
		if got, err := b.StopWaiting(t.Context(), userID, "chat-b"); err != nil || got != want {
			t.Errorf("stop by %s = %q, %v; want %q", userID, got, err, want)
		}
	}
	stop("user-2", "")
	if ok, err := q.ClaimWait(t.Context(), "chat-b", "b1"); err != nil || !ok {
		t.Fatal(ok, err)
	}
	stop("user-1", "")
	if err := q.ReleaseWait(t.Context(), "chat-b", "b1"); err != nil {
		t.Fatal(err)
	}
	stop("user-1", ws.StopTookBack)
	stop("user-1", "")
	if !transcriptHas(conv, "chat-b", withdrawnWaitText) {
		t.Error("the chat still promises that the message runs")
	}
	door.open.Store(true)
	if n := b.sweepPlaceWaits(t.Context()); n != 0 || c.runs.Load() != 0 {
		t.Error("a message that was taken back started")
	}
}

// startingSeen notes that an open page was told of a start.
type startingSeen struct {
	stopHost
	seen atomic.Bool
}

func (h *startingSeen) BroadcastChannel(_, _, _ string, payload any) {
	if state, ok := payload.(QueueState); ok && len(state.PlaceWaits) == 1 && state.PlaceWaits[0].State == "starting" {
		h.seen.Store(true)
	}
}

// A message that starts leaves the queue of an open page at once: Remove no
// longer reaches it.
func TestPlaceWait_AnOpenPageLearnsThatItStarts(t *testing.T) {
	c := successContainer()
	b, q, conv := twoAgentFixture(t, queueChatInfo(), c)
	host := &startingSeen{stopHost: stopHost{stops: make(chan *ws.RunStop, 1), ended: make(chan struct{})}}
	door := &crewDoor{}
	b.SetChatLedger(door)
	if err := resumeSaved(t, b, conv, "chat-b", "b1", "B1", optIn, func(ws.ChatEvent) {}); !errors.Is(err, ws.ErrWaitsForPlace) {
		t.Fatal(err)
	}
	b.SetChatQueue(q, host)
	door.open.Store(true)
	if n := b.sweepPlaceWaits(t.Context()); n != 1 {
		t.Fatalf("started %d", n)
	}
	if !host.seen.Load() {
		t.Error("the page was not told that the message starts")
	}
	waitForWithin(t, independentAgentWait, "the message to run", func() bool { return c.runs.Load() == 1 })
	placeDone(t, b, "chat-b")
}

// A stop with nothing running pauses the person's own queued message, which
// waits for a place in a full crew. It keeps its text and starts neither when a
// place is free nor after a restart. What somebody else queued runs.
func TestStopWaiting_PausesOwnQueuedMessages(t *testing.T) {
	c := successContainer()
	b, q, conv := twoAgentFixture(t, queueChatInfo(), c)
	door := &crewDoor{}
	b.SetChatLedger(door)
	stop := func(userID, want string) {
		t.Helper()
		if got, err := b.StopWaiting(t.Context(), userID, "chat-b"); err != nil || got != want {
			t.Errorf("stop by %s = %q, %v; want %q", userID, got, err, want)
		}
	}
	stop("user-1", "")
	// The crew is full: a new message goes to the chat's queue.
	send := func(userID, text string) chatqueue.Item {
		t.Helper()
		var queued *ws.MessageQueued
		if err := b.HandleChatMessage(t.Context(), userID, "chat-b", text, func(ws.ChatEvent) {}, optIn); !errors.As(err, &queued) {
			t.Fatalf("send to a full crew: %v, want it queued", err)
		}
		var found chatqueue.Item
		waitForWithin(t, independentAgentWait, "the message to wait in the queue", func() bool {
			items, err := q.List(t.Context(), "chat-b")
			if err != nil || b.runInFlight("chat-b") {
				return false
			}
			for _, it := range items {
				if it.Content == text && it.State == chatqueue.StateQueued {
					found = it
				}
			}
			return found.ID != ""
		})
		return found
	}
	mine, theirs := send("user-1", "mine"), send("user-2", "theirs")
	// Somebody's run goes on in the chat: a stop that is not theirs changes nothing.
	b.tryMarkRunStart("chat-b")
	stop("user-1", "")
	b.activeRunsMu.Lock()
	delete(b.activeRuns, "chat-b")
	b.activeRunsMu.Unlock()

	stop("user-1", ws.StopPaused)
	stop("user-1", "")
	paused := func(when string) {
		t.Helper()
		if it, err := q.Get(t.Context(), "chat-b", mine.ID); err != nil || it.State != chatqueue.StatePaused || it.Content != "mine" || userTurns(t, conv, "mine") != 0 {
			t.Errorf("%s: %+v, %v", when, it, err)
		}
	}
	paused("after the stop")
	if it, err := q.Get(t.Context(), "chat-b", theirs.ID); err != nil || it.State != chatqueue.StateQueued {
		t.Errorf("another person's message: %+v, %v", it, err)
	}
	door.open.Store(true)
	b.WakeAgentMailbox("agent-2")
	waitForWithin(t, independentAgentWait, "the other person's message to run", func() bool {
		_, err := q.Get(t.Context(), "chat-b", theirs.ID)
		return errors.Is(err, chatqueue.ErrNotFound) && c.runs.Load() == 1 && !b.runInFlight("chat-b")
	})
	paused("with a free place")
	if err := b.RecoverQueueAfterRestart(t.Context()); err != nil {
		t.Fatal(err)
	}
	b.WakeAgentMailbox("agent-2")
	b.drainQueue("chat-b")
	paused("after a restart")
	if c.runs.Load() != 1 {
		t.Errorf("%d runs, want only the other person's", c.runs.Load())
	}
}
