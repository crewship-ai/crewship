package chatbridge

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/chatqueue"
	"github.com/crewship-ai/crewship/internal/conversation"
	"github.com/crewship-ai/crewship/internal/logcollector"
	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/work"
	"github.com/crewship-ai/crewship/internal/ws"
)

// crewDoor is a crew that is full until it is opened.
type crewDoor struct{ open atomic.Bool }

func (d *crewDoor) HostChatAdmission(context.Context, string, string, []string) (work.ChatAdmission, error) {
	open := d.open.Load()
	return work.ChatAdmission{Open: open, CrewFull: !open}, nil
}

// authorityOf is what the message was accepted with.
func authorityOf(t *testing.T, b *Bridge, chatID string) *chataudience.Receipt {
	t.Helper()
	info, err := b.resolver.(HumanChatResolver).ResolveHumanChat(t.Context(), "user-1", chatID)
	if err != nil {
		t.Fatal(err)
	}
	return info.HumanAuthority
}

// resumeSaved is a message that was saved while its crew's environment was
// being built, started by the end of the build.
func resumeSaved(t *testing.T, b *Bridge, conv *conversation.Store, chatID, messageID, text string, opt ws.ChatMessageOption, stream func(ws.ChatEvent)) error {
	t.Helper()
	if err := conv.Append(t.Context(), chatID, conversation.Message{ID: messageID, Role: conversation.RoleUser, Content: text, AuthorUserID: "user-1", Timestamp: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	opt.HumanResume, opt.UserMessagePersisted, opt.OriginalTriggerMessageID = true, true, messageID
	opt.HumanAuthority = authorityOf(t, b, chatID)
	return b.HandleChatMessage(context.Background(), "user-1", chatID, text, stream, opt)
}

func placeWaits(t *testing.T, b *Bridge, chatID string) []chatqueue.Wait {
	t.Helper()
	state, err := b.ChatQueue(t.Context(), chatID)
	if err != nil {
		t.Fatal(err)
	}
	if len(state.CredentialWaits) != 0 {
		t.Errorf("a wait for a place is listed as a missing model login: %+v", state.CredentialWaits)
	}
	return state.PlaceWaits
}

func placeDone(t *testing.T, b *Bridge, chatID string) {
	t.Helper()
	waitForWithin(t, independentAgentWait, "the waiting message of "+chatID+" to end", func() bool {
		return len(placeWaits(t, b, chatID)) == 0 && settled(b, chatID) && !b.AgentRunLock().InFlight("agent-2")
	})
}

// The first messages of two agents wait for the same build in a crew with one
// place. The second one used to be told to send it again.
func TestPlaceWait_TheSecondFirstMessageRunsByItself(t *testing.T) {
	c := &blockingContainer{entered: make(chan struct{}), proceed: make(chan struct{}), err: errors.New("no container")}
	b, _, conv := twoAgentFixture(t, queueChatInfo(), c)
	b.SetChatLedger(onePlaceLedger{})
	first := make(chan error, 1)
	go func() {
		first <- b.HandleChatMessage(context.Background(), "user-1", "chat-m1", "A1", func(ws.ChatEvent) {}, optIn)
	}()
	select {
	case <-c.entered:
	case <-time.After(independentAgentWait):
		t.Fatal("the first turn never reached the container")
	}
	var events []ws.ChatEvent
	err := resumeSaved(t, b, conv, "chat-b", "b1", "B1", optIn, func(e ws.ChatEvent) { events = append(events, e) })
	if !errors.Is(err, ws.ErrWaitsForPlace) || errors.Is(err, ws.ErrAgentBusy) {
		close(c.proceed)
		t.Fatalf("second first message: %v, want it to wait for a place", err)
	}
	if len(events) != 1 || events[0].Content != waitsForCrewPlaceText {
		t.Errorf("events = %+v, want one sentence that it runs by itself", events)
	}
	if waits := placeWaits(t, b, "chat-b"); len(waits) != 1 || waits[0].MessageID != "b1" {
		t.Errorf("waits = %+v", waits)
	}
	resolves := b.resolver.(pairResolver).resolvesOf("chat-b")
	close(c.proceed)
	<-first
	placeDone(t, b, "chat-b")
	if b.resolver.(pairResolver).resolvesOf("chat-b") <= resolves+1 {
		t.Error("the message never started although the place came free")
	}
	if n := chatUserTurns(conv, "chat-b", "B1"); n != 1 {
		t.Errorf("the message is saved %d times", n)
	}
}

// What the person writes meanwhile runs after the waiting message, also when a
// place comes free just before it is sent.
func TestPlaceWait_KeepsTheOrderOfTheChat(t *testing.T) {
	c := successContainer()
	b, q, conv := twoAgentFixture(t, queueChatInfo(), c)
	door := &crewDoor{}
	b.SetChatLedger(door)
	if err := resumeSaved(t, b, conv, "chat-b", "b1", "B1", optIn, func(ws.ChatEvent) {}); !errors.Is(err, ws.ErrWaitsForPlace) {
		t.Fatal(err)
	}
	door.open.Store(true)
	var queued *ws.MessageQueued
	if err := b.HandleChatMessage(t.Context(), "user-1", "chat-b", "B2", func(ws.ChatEvent) {}, optIn); !errors.As(err, &queued) {
		t.Fatalf("a message sent behind a waiting one: %v, want it queued", err)
	}
	b.LedgerWaker().WakeAgentMailbox("")
	waitForWithin(t, independentAgentWait, "both messages to be answered", func() bool {
		items, err := q.List(t.Context(), "chat-b")
		return err == nil && len(items) == 0 && c.runs.Load() == 2 && settled(b, "chat-b")
	})
	placeDone(t, b, "chat-b")
	msgs, err := conv.Read(t.Context(), "chat-b", 0, 50)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, m := range msgs {
		switch m.Role {
		case conversation.RoleUser:
			got = append(got, m.Content)
		case conversation.RoleAssistant:
			got = append(got, "answer")
		}
	}
	if fmt.Sprint(got) != "[B1 answer B2 answer]" {
		t.Errorf("transcript = %v", got)
	}
}

// A wait survives a restart, even one in the middle of its start, and runs once.
func TestPlaceWait_SurvivesARestart(t *testing.T) {
	c := successContainer()
	before, q, conv := twoAgentFixture(t, queueChatInfo(), c)
	before.SetChatLedger(&crewDoor{})
	if err := resumeSaved(t, before, conv, "chat-b", "b1", "B1", optIn, func(ws.ChatEvent) {}); !errors.Is(err, ws.ErrWaitsForPlace) {
		t.Fatal(err)
	}
	if ok, err := q.ClaimWait(t.Context(), "chat-b", "b1"); err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	if err := q.PauseAllAfterRestart(t.Context()); err != nil {
		t.Fatal(err)
	}
	log := slog.Default()
	var ctr provider.ContainerProvider = c
	b := New(orchestrator.New(ctr, &memState{data: make(map[string]map[string][]byte)}, log), ctr, conv, logcollector.NewWriter(t.TempDir(), log), before.resolver, BridgeConfig{}, log)
	b.SetChatQueue(q, nil)
	door := &crewDoor{}
	b.SetChatLedger(door)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	if n := b.sweepPlaceWaits(ctx); n != 0 {
		t.Fatal("started in a full crew")
	}
	if agents, _ := b.ChatsWaiting("agent-9"); agents != 1 {
		t.Errorf("ChatsWaiting = %d after the restart, want background work to leave the place", agents)
	}
	b.pruneLedgerWaits(ctx)
	if agents, _ := b.ChatsWaiting("agent-9"); agents != 1 {
		t.Error("the waiting message was forgotten while it waits")
	}
	door.open.Store(true)
	b.StartCredentialWaitSweeper(ctx)
	waitForWithin(t, independentAgentWait, "the message to run", func() bool { return c.runs.Load() == 1 })
	placeDone(t, b, "chat-b")
	b.sweepPlaceWaits(ctx)
	if n := c.runs.Load(); n != 1 {
		t.Errorf("%d runs, want 1", n)
	}
	notes := 0
	msgs, _ := conv.Read(t.Context(), "chat-b", 0, 50)
	for _, m := range msgs {
		if m.Role == conversation.RoleSystem {
			notes++
		}
	}
	if notes != 1 {
		t.Errorf("%d notes, want the one that it waits", notes)
	}
}

// A stop takes the wait along.
func TestPlaceWait_AStopWithdrawsIt(t *testing.T) {
	c := successContainer()
	b, _, conv := twoAgentFixture(t, queueChatInfo(), c)
	door := &crewDoor{}
	b.SetChatLedger(door)
	if err := conv.Append(t.Context(), "chat-b", conversation.Message{ID: "b1", Role: conversation.RoleUser, Content: "B1", AuthorUserID: "user-1", Timestamp: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	ctx, stop := ws.NewRunStop(t.Context())
	defer stop.End()
	opt := optIn
	opt.HumanResume, opt.UserMessagePersisted, opt.OriginalTriggerMessageID = true, true, "b1"
	opt.HumanAuthority = authorityOf(t, b, "chat-b")
	told := false
	err := b.HandleChatMessage(ctx, "user-1", "chat-b", "B1", func(e ws.ChatEvent) {
		if e.Content == waitsForCrewPlaceText {
			told = true
			_ = stop.Request()
		}
	}, opt)
	if !told {
		t.Fatalf("the message never waited: %v", err)
	}
	if errors.Is(err, ws.ErrWaitsForPlace) {
		t.Errorf("a stopped message still waits: %v", err)
	}
	if waits := placeWaits(t, b, "chat-b"); len(waits) != 0 {
		t.Fatalf("waits after a stop = %+v", waits)
	}
	door.open.Store(true)
	if n := b.sweepPlaceWaits(t.Context()); n != 0 || c.runs.Load() != 0 {
		t.Error("a stopped message started")
	}
}

// Without a valid access at the time it could start, the message does not run
// and the chat says so.
func TestPlaceWait_ChecksTheAccessAgainWhenItStarts(t *testing.T) {
	c := successContainer()
	b, _, conv := twoAgentFixture(t, queueChatInfo(), c)
	door := &crewDoor{}
	b.SetChatLedger(door)
	if err := resumeSaved(t, b, conv, "chat-b", "b1", "B1", optIn, func(ws.ChatEvent) {}); !errors.Is(err, ws.ErrWaitsForPlace) {
		t.Fatal(err)
	}
	b.resolver.(pairResolver).revoke("user-1")
	door.open.Store(true)
	b.pokePlaceWaits()
	placeDone(t, b, "chat-b")
	if n := c.runs.Load(); n != 0 {
		t.Errorf("%d runs without access", n)
	}
	if !transcriptHas(conv, "chat-b", credentialWaitRefusedText) {
		t.Error("the chat does not say that the message will not run")
	}
}

func transcriptHas(conv *conversation.Store, chatID, content string) bool {
	msgs, _ := conv.Read(context.Background(), chatID, 0, 50)
	for _, m := range msgs {
		if m.Content == content {
			return true
		}
	}
	return false
}

// A client that does not expect an automatic start, and a message that is
// checked against live state when it runs, are refused as before.
func TestPlaceWait_OthersKeepTheRefusal(t *testing.T) {
	withPage := optIn
	withPage.Metadata = map[string]any{"page": map[string]any{"id": "p1"}}
	for name, opt := range map[string]ws.ChatMessageOption{"no opt-in": {}, "checked when it runs": withPage} {
		t.Run(name, func(t *testing.T) {
			b, _, conv := twoAgentFixture(t, queueChatInfo(), successContainer())
			b.SetChatLedger(&crewDoor{})
			err := resumeSaved(t, b, conv, "chat-b", "b1", "B1", opt, func(ws.ChatEvent) {})
			if !errors.Is(err, ws.ErrCrewCapacity) || errors.Is(err, ws.ErrWaitsForPlace) {
				t.Errorf("err = %v, want the full crew's refusal", err)
			}
			if waits := placeWaits(t, b, "chat-b"); len(waits) != 0 {
				t.Errorf("waits = %+v", waits)
			}
		})
	}
}

// takenOnce refuses the first run record: other work took the place after the
// message was saved.
type takenOnce struct {
	pairResolver
	refused atomic.Bool
	door    *crewDoor
}

func (r *takenOnce) CreateRun(ctx context.Context, runID, agentID, chatID, workspaceID, trigger string, meta map[string]interface{}) error {
	if r.refused.CompareAndSwap(false, true) {
		r.door.open.Store(false)
		return fmt.Errorf("create run: %w", ErrChatCapacityUnavailable)
	}
	return r.pairResolver.CreateRun(ctx, runID, agentID, chatID, workspaceID, trigger, meta)
}

func TestPlaceWait_AMessageThatLostItsPlaceRunsLater(t *testing.T) {
	c := successContainer()
	b, _, conv := twoAgentFixture(t, queueChatInfo(), c)
	door := &crewDoor{}
	door.open.Store(true)
	b.resolver = &takenOnce{pairResolver: b.resolver.(pairResolver), door: door}
	b.SetChatLedger(door)
	err := b.HandleChatMessage(t.Context(), "user-1", "chat-b", "B1", func(ws.ChatEvent) {}, optIn)
	if !errors.Is(err, ws.ErrWaitsForPlace) {
		t.Fatalf("err = %v, want it to wait", err)
	}
	door.open.Store(true)
	b.LedgerWaker().WakeAgentMailbox("")
	waitForWithin(t, independentAgentWait, "the message to run", func() bool { return c.runs.Load() == 1 })
	placeDone(t, b, "chat-b")
	if n := chatUserTurns(conv, "chat-b", "B1"); n != 1 || c.runs.Load() != 1 {
		t.Errorf("saved %d times, %d runs; want one of each", n, c.runs.Load())
	}
}

// Once its turn is over no stop reaches a waiting message. Its author takes it
// back like a queued one; what waited behind it runs.
func TestPlaceWait_ItsAuthorTakesItBack(t *testing.T) {
	c := successContainer()
	b, q, conv := twoAgentFixture(t, queueChatInfo(), c)
	door := &crewDoor{}
	b.SetChatLedger(door)
	if err := resumeSaved(t, b, conv, "chat-b", "b1", "B1", optIn, func(ws.ChatEvent) {}); !errors.Is(err, ws.ErrWaitsForPlace) {
		t.Fatal(err)
	}
	var queued *ws.MessageQueued
	if err := b.HandleChatMessage(t.Context(), "user-1", "chat-b", "B2", func(ws.ChatEvent) {}, optIn); !errors.As(err, &queued) {
		t.Fatalf("err = %v, want it queued", err)
	}
	if err := b.RemoveQueued(t.Context(), "chat-b", "b1", "user-2"); !errors.Is(err, chatqueue.ErrNotAuthor) {
		t.Errorf("another person: %v, want a refusal", err)
	}
	if err := b.RemoveQueued(t.Context(), "chat-a", "b1", "user-1"); !errors.Is(err, chatqueue.ErrNotFound) {
		t.Errorf("another chat: %v, want not found", err)
	}
	// While it starts it is a run, and Stop is what ends it.
	if ok, err := q.ClaimWait(t.Context(), "chat-b", "b1"); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if err := b.RemoveQueued(t.Context(), "chat-b", "b1", "user-1"); !errors.Is(err, chatqueue.ErrNotFound) {
		t.Errorf("a starting message: %v, want not found", err)
	}
	if err := q.ReleaseWait(t.Context(), "chat-b", "b1"); err != nil {
		t.Fatal(err)
	}
	if len(placeWaits(t, b, "chat-b")) != 1 {
		t.Fatal("a refused removal ended the wait")
	}
	if err := b.RemoveQueued(t.Context(), "chat-b", "b1", "user-1"); err != nil {
		t.Fatal(err)
	}
	if !transcriptHas(conv, "chat-b", withdrawnWaitText) {
		t.Error("the chat still promises that the message runs")
	}
	door.open.Store(true)
	b.LedgerWaker().WakeAgentMailbox("")
	waitForWithin(t, independentAgentWait, "the message behind it to run", func() bool {
		items, err := q.List(t.Context(), "chat-b")
		return err == nil && len(items) == 0 && c.runs.Load() == 1 && settled(b, "chat-b")
	})
	b.sweepPlaceWaits(t.Context())
	placeDone(t, b, "chat-b")
	if n := c.runs.Load(); n != 1 {
		t.Errorf("%d runs, want only the message behind it", n)
	}
}
