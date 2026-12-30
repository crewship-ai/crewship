package chatbridge

import (
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/chatqueue"
	"github.com/crewship-ai/crewship/internal/conversation"
	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/ws"
)

func queuedItem(t *testing.T, store *chatqueue.Store, id string) chatqueue.Item {
	t.Helper()
	it, err := store.Get(context.Background(), queueChat, id)
	if err != nil {
		t.Fatal(err)
	}
	return it
}

// A queued message runs on the authority its author sent it with. When that
// authority is revoked before the turn starts, the run is refused and the
// item stays visible as paused with the reason; it is never resolved afresh.
// A row with no receipt at all (queued before receipts existed) does not run
// on its own either.
func TestQueue_RevokedSenderAuthorityRefusesRun(t *testing.T) {
	b, store, resolver, ctr, conv := queueBridge(t, queueChatInfo())
	ctx := context.Background()
	b.tryMarkRunStart(queueChat)
	q, err := b.EnqueueIfBusy(ctx, "user-2", queueChat, "queued by user 2", ws.ChatMessageOption{})
	if err != nil || q == nil {
		t.Fatalf("enqueue: %+v %v", q, err)
	}
	stored := queuedItem(t, store, q.ItemID)
	if r := decodeAuthority(stored.Authority); r == nil || r.UserID != "user-2" || r.ChatID != queueChat {
		t.Fatalf("no sender receipt stored with the item: %q", stored.Authority)
	}
	if raw, _ := json.Marshal(stored); strings.Contains(string(raw), `"authority"`) {
		t.Fatalf("the receipt is sent to clients: %s", raw)
	}
	legacy, err := store.Enqueue(ctx, queueChat, "user-1", "queued without a receipt", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	resolver.revoke("user-2")
	b.markRunEnd(queueChat)
	b.afterQueuedTurn(queueChat, "agent-1", nil)

	waitFor(t, "both items to be refused", func() bool {
		a, _ := store.Get(ctx, queueChat, q.ItemID)
		l, _ := store.Get(ctx, queueChat, legacy.ID)
		return a.NotRunReason != "" && l.NotRunReason != "" && !b.runInFlight(queueChat)
	})
	if it := queuedItem(t, store, q.ItemID); it.State != chatqueue.StatePaused || it.NotRunReason != chatqueue.NotRunAuthorityRevoked {
		t.Fatalf("revoked item: %+v", it)
	}
	if it := queuedItem(t, store, legacy.ID); it.State != chatqueue.StatePaused || it.NotRunReason != chatqueue.NotRunAuthorityRequired {
		t.Fatalf("item without a receipt: %+v", it)
	}
	if ctr.starts.Load() != 0 || userTurns(t, conv, "") != 0 {
		t.Fatalf("a refused item ran: starts=%d", ctr.starts.Load())
	}
	// "Send now" by the author is a fresh action with current authority.
	if _, err := b.SendQueuedNow(ctx, queueChat, legacy.ID, "user-1"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "send now to run", func() bool { return userTurns(t, conv, "queued without a receipt") == 1 })
}

// A credential wait resumes on the sender's receipt. Revoked in the meantime,
// the sweep does not run it: the wait ends with a note in the chat.
func TestCredentialWait_RevokedSenderAuthorityRefusesRun(t *testing.T) {
	info := queueChatInfo()
	info.Credentials = nil
	b, store, resolver, ctr, conv := queueBridge(t, info)
	ctx := context.Background()
	if err := b.HandleChatMessage(ctx, "user-1", queueChat, "summarise the sheet", func(ws.ChatEvent) {}, ws.ChatMessageOption{DeferOnMissingCredential: true}); err == nil {
		t.Fatal("send without a credential ran")
	}
	waits, _ := store.ChatWaits(ctx, queueChat)
	if len(waits) != 1 || decodeAuthority(waits[0].Authority) == nil {
		t.Fatalf("wait without a sender receipt: %+v", waits)
	}
	resolver.revoke("user-1")
	resolver.setInfo(func(i *ChatInfo) { i.Credentials = []orchestrator.Credential{claudeLoginCredential} })
	if n := b.SweepCredentialWaits(ctx); n != 0 {
		t.Fatalf("swept %d waits of a revoked sender", n)
	}
	if waits, _ := store.ChatWaits(ctx, queueChat); len(waits) != 0 {
		t.Fatalf("refused wait kept: %+v", waits)
	}
	time.Sleep(50 * time.Millisecond)
	if ctr.starts.Load() != 0 {
		t.Fatal("the refused wait ran")
	}
	msgs, _ := conv.Read(ctx, queueChat, 0, 50)
	noted := false
	for _, m := range msgs {
		if m.Role == conversation.RoleSystem && m.Content == credentialWaitRefusedText {
			noted = true
		}
	}
	if !noted {
		t.Fatal("no note that the message will not be answered")
	}
}

// An answered ask_person question runs on the answerer's receipt captured at
// answer time; revoked before the follow-up starts, it is refused.
func TestAskFollowup_RevokedSenderAuthorityRefusesRun(t *testing.T) {
	shortAskGrace(t)
	b, store, resolver, ctr, conv := queueBridge(t, queueChatInfo())
	ctx := context.Background()
	want := AskAnswerMessage("Pick one", "A")
	if err := b.AskAnswered(ctx, queueChat, "esc-r", "user-2", "user-2", "Pick one", "A", nil, false); err != nil {
		t.Fatal(err)
	}
	resolver.revoke("user-2")
	waitFor(t, "the follow-up to be refused", func() bool {
		items, _ := store.List(ctx, queueChat)
		return len(items) == 1 && items[0].NotRunReason == chatqueue.NotRunAuthorityRevoked && !b.runInFlight(queueChat)
	})
	items, _ := store.List(ctx, queueChat)
	if items[0].State != chatqueue.StatePaused || items[0].UserID != "user-2" {
		t.Fatalf("refused follow-up: %+v", items[0])
	}
	if ctr.starts.Load() != 0 || userTurns(t, conv, want) != 0 {
		t.Fatal("the refused follow-up ran")
	}
}

// keyHeldHost never lets the server register the author's cancel key, as if
// their own socket run never unwound.
type keyHeldHost struct{ registers atomic.Int32 }

func (h *keyHeldHost) BeginSessionRun(string) ws.SessionRun { return nopSessionRun{} }
func (h *keyHeldHost) RegisterServerRun(string, string, context.CancelFunc) (func(error), bool) {
	h.registers.Add(1)
	return nil, false
}
func (h *keyHeldHost) ServerRunContext() context.Context            { return context.Background() }
func (h *keyHeldHost) BroadcastChannel(string, string, string, any) {}

// A queued item whose author's key stays held is retried with growing
// delays, a bounded number of times, then paused as author_busy. It never
// spins claim → busy → release → claim.
func TestQueue_KeyHeldBacksOffAndPauses(t *testing.T) {
	prevAttempts, prevBackoff, prevBase, prevMax := serverRunRegisterAttempts, serverRunRegisterBackoff, keyRetryBase, keyRetryMax
	serverRunRegisterAttempts, serverRunRegisterBackoff, keyRetryBase, keyRetryMax = 2, time.Millisecond, 30*time.Millisecond, 3
	t.Cleanup(func() {
		serverRunRegisterAttempts, serverRunRegisterBackoff, keyRetryBase, keyRetryMax = prevAttempts, prevBackoff, prevBase, prevMax
	})
	b, store, _, ctr, _ := queueBridge(t, queueChatInfo())
	host := &keyHeldHost{}
	b.SetChatQueue(store, host)
	ctx := context.Background()
	b.tryMarkRunStart(queueChat)
	q, err := b.EnqueueIfBusy(ctx, "user-1", queueChat, "after my run", ws.ChatMessageOption{})
	if err != nil || q == nil {
		t.Fatalf("enqueue: %+v %v", q, err)
	}
	b.markRunEnd(queueChat)
	begin := time.Now()
	b.afterQueuedTurn(queueChat, "agent-1", nil)
	// A tight loop would register hundreds of times within the first delay.
	time.Sleep(20 * time.Millisecond)
	if n := host.registers.Load(); n > int32(serverRunRegisterAttempts) {
		t.Fatalf("%d registrations before the first delay, want at most %d", n, serverRunRegisterAttempts)
	}
	waitFor(t, "the item to pause", func() bool { return queuedItem(t, store, q.ItemID).State == chatqueue.StatePaused })
	// Delays 30+60+120 ms before giving up.
	if elapsed := time.Since(begin); elapsed < 200*time.Millisecond {
		t.Fatalf("gave up after %v: no backoff between tries", elapsed)
	}
	if it := queuedItem(t, store, q.ItemID); it.NotRunReason != chatqueue.NotRunAuthorBusy {
		t.Fatalf("paused item: %+v", it)
	}
	want := int32((keyRetryMax + 1) * serverRunRegisterAttempts)
	time.Sleep(300 * time.Millisecond)
	if n := host.registers.Load(); n != want {
		t.Fatalf("%d registrations, want exactly %d (bounded retries)", n, want)
	}
	if ctr.starts.Load() != 0 {
		t.Fatal("a run started without its key")
	}
}

// A credential wait kept before waits recorded the sender's authority was
// never revoked: the sweep does not run it, does not say access was lost,
// and asks for it to be sent again.
func TestCredentialWait_WithoutRecordedAuthorityAsksToSendAgain(t *testing.T) {
	info := queueChatInfo()
	info.Credentials = nil
	b, store, resolver, ctr, conv := queueBridge(t, info)
	ctx := context.Background()
	if err := b.HandleChatMessage(ctx, "user-1", queueChat, "summarise the sheet", func(ws.ChatEvent) {}, ws.ChatMessageOption{DeferOnMissingCredential: true}); err == nil {
		t.Fatal("send without a credential ran")
	}
	waits, _ := store.ChatWaits(ctx, queueChat)
	if len(waits) != 1 {
		t.Fatalf("waits = %+v", waits)
	}
	legacy := waits[0]
	if err := store.DeleteWait(ctx, legacy.ChatID, legacy.MessageID); err != nil {
		t.Fatal(err)
	}
	legacy.Authority = ""
	if err := store.AddWait(ctx, legacy); err != nil {
		t.Fatal(err)
	}
	resolver.setInfo(func(i *ChatInfo) { i.Credentials = []orchestrator.Credential{claudeLoginCredential} })
	if n := b.SweepCredentialWaits(ctx); n != 0 {
		t.Fatalf("swept %d waits without authority", n)
	}
	time.Sleep(50 * time.Millisecond)
	if ctr.starts.Load() != 0 {
		t.Fatal("a wait without authority ran")
	}
	if waits, _ := store.ChatWaits(ctx, queueChat); len(waits) != 0 {
		t.Fatalf("wait kept: %+v", waits)
	}
	msgs, _ := conv.Read(ctx, queueChat, 0, 50)
	asked, revoked, kept := false, false, false
	for _, m := range msgs {
		switch {
		case m.Content == credentialWaitUnattributedText:
			asked = true
		case m.Content == credentialWaitRefusedText:
			revoked = true
		case m.ID == legacy.MessageID:
			kept = true
		}
	}
	if !asked || revoked || !kept {
		t.Fatalf("asked=%v revoked=%v message kept=%v", asked, revoked, kept)
	}
}
