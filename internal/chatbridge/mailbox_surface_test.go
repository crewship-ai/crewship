package chatbridge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/chatqueue"
	"github.com/crewship-ai/crewship/internal/conversation"
	"github.com/crewship-ai/crewship/internal/logcollector"
	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/testutil"
	"github.com/crewship-ai/crewship/internal/ws"
)

// Regression tests for the serial mailbox seen from the surfaces around chat:
// credentials from the vault, group-chat authority, routines sharing the
// agent, and the cost of a wake (audit plan, tests 14, 16, 17, 18).

// recordingContainer answers every run successfully and keeps everything the
// runtime was handed (command, environment, stdin, copied files), so a test
// can tell which credential value a run really received.
type recordingContainer struct {
	scriptedContainer
	seenMu sync.Mutex
	seen   strings.Builder
	runs   atomic.Int32
}

func (c *recordingContainer) record(parts ...string) {
	c.seenMu.Lock()
	defer c.seenMu.Unlock()
	for _, p := range parts {
		c.seen.WriteString(p)
		c.seen.WriteByte('\n')
	}
}

func (c *recordingContainer) saw(s string) bool {
	c.seenMu.Lock()
	defer c.seenMu.Unlock()
	return strings.Contains(c.seen.String(), s)
}

func (c *recordingContainer) Exec(ctx context.Context, cfg provider.ExecConfig) (*provider.ExecResult, error) {
	c.record(strings.Join(cfg.Cmd, " "), strings.Join(cfg.Env, " "))
	if cfg.Stdin != nil {
		raw, _ := io.ReadAll(cfg.Stdin)
		c.record(string(raw))
		cfg.Stdin = bytes.NewReader(raw)
	}
	if execHasHome(cfg.Env) && cfg.Stdin == nil {
		c.runs.Add(1)
	}
	return c.scriptedContainer.Exec(ctx, cfg)
}

func (c *recordingContainer) CopyToContainer(_ context.Context, _ string, dst string, r io.Reader) error {
	raw, _ := io.ReadAll(r)
	c.record(dst, string(raw))
	return nil
}

// chatRecordingResolver is queueResolver that also notes which chat each
// resolve was for.
type chatRecordingResolver struct {
	*queueResolver
	chatMu sync.Mutex
	chats  []string
}

func (r *chatRecordingResolver) ResolveHumanChat(ctx context.Context, user, chat string) (*ChatInfo, error) {
	r.chatMu.Lock()
	r.chats = append(r.chats, chat)
	r.chatMu.Unlock()
	return r.queueResolver.ResolveHumanChat(ctx, user, chat)
}

func (r *chatRecordingResolver) resolvesOf(chat string) int {
	r.chatMu.Lock()
	defer r.chatMu.Unlock()
	n := 0
	for _, c := range r.chats {
		if c == chat {
			n++
		}
	}
	return n
}

func (r *chatRecordingResolver) reset() {
	r.chatMu.Lock()
	r.chats = nil
	r.chatMu.Unlock()
	r.mu.Lock()
	r.users = nil
	r.mu.Unlock()
}

func (r *chatRecordingResolver) resolvedUsers() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.users...)
}

// surfaceBridge is queueBridge with a container of the test's choice and a
// resolver that records chats.
func surfaceBridge(t *testing.T, info *ChatInfo, ctr provider.ContainerProvider) (*Bridge, *chatqueue.Store, *chatRecordingResolver, *conversation.Store) {
	t.Helper()
	d := testutil.MigratedDB(t)
	for _, statement := range []string{
		`INSERT INTO users(id,email) VALUES ('user-1','u1@t.test'),('user-2','u2@t.test')`,
		`INSERT INTO workspaces(id,name,slug) VALUES ('ws','Test','test')`,
		`INSERT INTO crews(id,workspace_id,name,slug) VALUES ('crew-1','ws','Crew','test-crew')`,
		`INSERT INTO agents(id,workspace_id,crew_id,name,slug) VALUES ('agent-1','ws','crew-1','Agent','test-agent')`,
		`INSERT INTO chats(id,workspace_id,agent_id,created_by,mode,origin) VALUES ('` + queueChat + `','ws','agent-1','user-1','CHAT','UI')`,
		`INSERT INTO chats(id,workspace_id,agent_id,created_by,mode,origin) VALUES ('chat-m1','ws','agent-1','user-1','CHAT','UI'),('chat-m2','ws','agent-1','user-1','CHAT','UI'),('chat-m3','ws','agent-1','user-1','CHAT','UI')`,
	} {
		if _, err := d.Exec(statement); err != nil {
			t.Fatalf("seed %s: %v", statement, err)
		}
	}
	dir := t.TempDir()
	logger := slog.Default()
	conv := conversation.NewStore(dir, logger)
	resolver := &chatRecordingResolver{queueResolver: &queueResolver{countingResolver: countingResolver{mockResolver: mockResolver{info: info}}}}
	b := New(orchestrator.New(ctr, &memState{data: make(map[string]map[string][]byte)}, logger), ctr, conv, logcollector.NewWriter(dir, logger), resolver, BridgeConfig{}, logger)
	store := chatqueue.NewStore(d.DB)
	b.SetChatQueue(store, nil)
	return b, store, resolver, conv
}

func successContainer() *recordingContainer {
	return &recordingContainer{scriptedContainer: scriptedContainer{agentOutput: claudeProvenanceOutput}}
}

func modelCredential(value string) orchestrator.Credential {
	c := claudeLoginCredential
	c.PlainValue = value
	return c
}

func queueSend(t *testing.T, b *Bridge, user, chat, text string) *ws.MessageQueued {
	t.Helper()
	err := b.HandleChatMessage(context.Background(), user, chat, text, func(ws.ChatEvent) {}, ws.ChatMessageOption{QueueIfBusy: true})
	var queued *ws.MessageQueued
	if !errors.As(err, &queued) {
		t.Fatalf("%s in %s: %v, want it queued for the busy agent", user, chat, err)
	}
	return queued
}

// hasWaitNote reports whether the chat already shows the "kept, will be
// answered" note of the credential wait for messageID.
func hasWaitNote(conv *conversation.Store, chatID, messageID string) bool {
	msgs, _ := conv.Read(context.Background(), chatID, 0, 200)
	for _, m := range msgs {
		if m.ID == "notrun-"+messageID {
			return true
		}
	}
	return false
}

func settled(b *Bridge, chats ...string) bool {
	if b.AgentRunLock().InFlight("agent-1") {
		return false
	}
	for _, c := range chats {
		if b.runInFlight(c) {
			return false
		}
	}
	return true
}

// A message queued while the agent works elsewhere keeps only its text and
// its author's receipt. The model credential is read from the vault when the
// turn starts: a token rotated while the message waited is the one the run
// receives, and the stale one never reaches the runtime or the queue row.
func TestAgentMailbox_QueuedRunRendersCredentialsAtDequeue(t *testing.T) {
	const stale, fresh = "sk-ant-oat01-STALE-AT-ENQUEUE", "sk-ant-oat01-FRESH-AT-DEQUEUE"
	info := queueChatInfo()
	info.Credentials = []orchestrator.Credential{modelCredential(stale)}
	ctr := successContainer()
	b, store, resolver, conv := surfaceBridge(t, info, ctr)
	ctx := context.Background()
	if !b.AgentRunLock().TryStart("agent-1") {
		t.Fatal("could not hold the agent elsewhere")
	}
	q := queueSend(t, b, "user-1", queueChat, "use the rotated token")
	it, err := store.Get(ctx, queueChat, q.ItemID)
	if err != nil {
		t.Fatal(err)
	}
	if raw, _ := json.Marshal(it); strings.Contains(string(raw), stale) || strings.Contains(it.Authority, stale) {
		t.Fatalf("the queue row captured the credential: %s", raw)
	}
	resolver.setInfo(func(i *ChatInfo) { i.Credentials = []orchestrator.Credential{modelCredential(fresh)} })
	b.AgentRunLock().End("agent-1")

	waitFor(t, "the queued message to run", func() bool {
		return chatUserTurns(conv, queueChat, "use the rotated token") == 1 && ctr.runs.Load() == 1 && settled(b, queueChat)
	})
	if !ctr.saw(fresh) {
		t.Fatal("the run did not receive the credential current at dequeue")
	}
	if ctr.saw(stale) {
		t.Fatal("the run received the credential captured at enqueue")
	}
}

// Hold the first server turn after the chat and agent locks are free but
// before the mailbox has returned its unused handoff reservation.
type credentialHandoffHost struct {
	broadcastCountHost
	first   atomic.Bool
	entered chan struct{}
	release chan struct{}
}

func (h *credentialHandoffHost) RegisterServerRun(user, chat string, cancel context.CancelFunc) (func(bool), bool) {
	if h.first.CompareAndSwap(false, true) {
		return func(bool) {
			close(h.entered)
			<-h.release
		}, true
	}
	return h.broadcastCountHost.RegisterServerRun(user, chat, cancel)
}

// A sweep counts claims, not completed runs. Like the server's periodic
// sweeper, revisit a wait that lost admission to a mailbox reservation.
func drainCredentialReplay(t *testing.T, b *Bridge, ctr *recordingContainer, conv *conversation.Store, fresh string, want int) []conversation.Message {
	t.Helper()
	ctx := t.Context()
	waitFor(t, "credential replay and queue drain", func() bool {
		b.SweepCredentialWaits(ctx)
		state, err := b.ChatQueue(ctx, queueChat)
		if err != nil {
			t.Fatal(err)
		}
		return len(state.Items) == 0 && len(state.CredentialWaits) == 0 &&
			int(ctr.runs.Load()) == want && mailboxSettled(b, queueChat)
	})
	if !ctr.saw(fresh) || ctr.saw(claudeLoginCredential.PlainValue) {
		t.Fatal("expected only the replacement credential at runtime")
	}
	msgs, err := conv.ReadTranscript(ctx, queueChat)
	if err != nil {
		t.Fatal(err)
	}
	replies := 0
	for _, m := range msgs {
		if m.Role == conversation.RoleAssistant {
			replies++
		}
	}
	if replies != want {
		t.Fatalf("got %d replies, want %d", replies, want)
	}
	return msgs
}

// A credential removed from the vault while the message waited is not
// replayed from the time of enqueue: the turn does not start, the message
// waits for a credential, and runs once one is back.
func TestAgentMailbox_CredentialRemovedWhileQueuedDoesNotRunOnStaleCredential(t *testing.T) {
	info := queueChatInfo()
	ctr := successContainer()
	b, store, resolver, conv := surfaceBridge(t, info, ctr)
	ctx := t.Context()
	host := &credentialHandoffHost{entered: make(chan struct{}), release: make(chan struct{})}
	b.SetChatQueue(store, host)
	release := sync.OnceFunc(func() { close(host.release) })
	defer release()
	if !b.AgentRunLock().TryStart("agent-1") {
		t.Fatal("agent already held")
	}
	queueSend(t, b, "user-1", queueChat, "needs the model")
	resolver.setInfo(func(i *ChatInfo) { i.Credentials = nil })
	b.AgentRunLock().End("agent-1")

	select {
	case <-host.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("mailbox never reached the handoff")
	}
	waitFor(t, "the message to wait for a credential", func() bool {
		waits, err := store.ChatWaits(ctx, queueChat)
		if err != nil {
			t.Fatal(err)
		}
		return len(waits) == 1 && hasWaitNote(conv, queueChat, waits[0].MessageID) && settled(b, queueChat)
	})
	if ctr.runs.Load() != 0 || ctr.saw(claudeLoginCredential.PlainValue) {
		t.Fatal("the turn ran on the credential captured at enqueue")
	}
	const fresh = "sk-ant-oat01-REPLACEMENT"
	resolver.setInfo(func(i *ChatInfo) { i.Credentials = []orchestrator.Credential{modelCredential(fresh)} })
	if n := b.SweepCredentialWaits(ctx); n != 1 {
		t.Fatalf("sweep claimed %d, want the waiting message", n)
	}
	waitFor(t, "the sweep to settle", func() bool {
		waits, err := store.ChatWaits(ctx, queueChat)
		if err != nil {
			t.Fatal(err)
		}
		return len(waits) == 1 && waits[0].State == "waiting"
	})
	if ctr.runs.Load() != 0 {
		t.Fatal("the credential replay bypassed the mailbox reservation")
	}
	release()
	drainCredentialReplay(t, b, ctr, conv, fresh, 1)
	if n := chatUserTurns(conv, queueChat, "needs the model"); n != 1 {
		t.Fatalf("%d user turns, want the one message", n)
	}
}

// Audit test 17: one missing credential does not strand the messages queued
// behind it. Items 2 and 3 are not paused by item 1's credential wait, and
// once the credential is back all three run in the order they were sent.
func TestAgentMailbox_CredentialRemovedWhileQueuedKeepsLaterItems(t *testing.T) {
	info := queueChatInfo()
	ctr := successContainer()
	b, store, resolver, conv := surfaceBridge(t, info, ctr)
	ctx := t.Context()
	if !b.AgentRunLock().TryStart("agent-1") {
		t.Fatal("agent already held")
	}
	for _, text := range []string{"one", "two", "three"} {
		queueSend(t, b, "user-1", queueChat, text)
	}
	resolver.setInfo(func(i *ChatInfo) { i.Credentials = nil })
	b.AgentRunLock().End("agent-1")
	waitFor(t, "the first message to wait for a credential", func() bool {
		waits, err := store.ChatWaits(ctx, queueChat)
		if err != nil {
			t.Fatal(err)
		}
		return len(waits) == 1 && hasWaitNote(conv, queueChat, waits[0].MessageID) && mailboxSettled(b, queueChat)
	})
	items, err := store.List(ctx, queueChat)
	if err != nil || len(items) != 2 || items[0].Content != "two" || items[1].Content != "three" ||
		items[0].State != chatqueue.StateQueued || items[1].State != chatqueue.StateQueued || ctr.runs.Load() != 0 {
		t.Fatalf("expected two untouched queued successors, got %+v, runs=%d, err=%v", items, ctr.runs.Load(), err)
	}
	const fresh = "sk-ant-oat01-REPLACEMENT"
	resolver.setInfo(func(i *ChatInfo) { i.Credentials = []orchestrator.Credential{modelCredential(fresh)} })
	msgs := drainCredentialReplay(t, b, ctr, conv, fresh, 3)
	var order []string
	for _, m := range msgs {
		if m.Role == conversation.RoleUser {
			order = append(order, m.Content)
		}
	}
	if strings.Join(order, ",") != "one,two,three" {
		t.Fatalf("transcript order %v, want one,two,three", order)
	}
}

// Audit test 18: in a group chat every queued item runs on the receipt of the
// person who sent it, never on whoever happens to release the agent. Revoking
// one author refuses only that author's items; the other author's item still
// runs, as that author.
func TestAgentMailbox_GroupChatItemsRunAsEachAuthor(t *testing.T) {
	info := queueChatInfo()
	info.Visibility = "group"
	ctr := successContainer()
	b, store, resolver, conv := surfaceBridge(t, info, ctr)
	ctx := context.Background()
	b.AgentRunLock().TryStart("agent-1")
	a := queueSend(t, b, "user-1", queueChat, "@test-agent from one")
	queueSend(t, b, "user-2", queueChat, "@test-agent from two")
	c := queueSend(t, b, "user-1", queueChat, "@test-agent one again")
	items, _ := store.List(ctx, queueChat)
	if len(items) != 3 || items[0].UserID != "user-1" || items[1].UserID != "user-2" || items[2].UserID != "user-1" {
		t.Fatalf("queue authors: %+v", items)
	}
	for _, it := range items {
		if r := decodeAuthority(it.Authority); r == nil || r.UserID != it.UserID {
			t.Fatalf("item %q holds no receipt of its own author: %q", it.Content, it.Authority)
		}
	}
	resolver.reset()
	resolver.revoke("user-1")
	b.AgentRunLock().End("agent-1")

	waitFor(t, "user-2's item to run and the queue to settle", func() bool {
		items, _ := store.List(ctx, queueChat)
		return chatUserTurns(conv, queueChat, "@test-agent from two") == 1 && len(items) == 2 &&
			items[0].NotRunReason != "" && items[1].NotRunReason != "" && settled(b, queueChat)
	})
	for _, id := range []string{a.ItemID, c.ItemID} {
		it, err := store.Get(ctx, queueChat, id)
		if err != nil || it.State != chatqueue.StatePaused || it.NotRunReason != chatqueue.NotRunAuthorityRevoked || it.UserID != "user-1" {
			t.Fatalf("revoked author's item: %+v %v", it, err)
		}
	}
	if ctr.runs.Load() != 1 || chatUserTurns(conv, queueChat, "") != 1 {
		t.Fatalf("runs=%d user turns=%d, want only user-2's item", ctr.runs.Load(), chatUserTurns(conv, queueChat, ""))
	}
	for _, u := range resolver.resolvedUsers() {
		if u != "user-1" && u != "user-2" {
			t.Fatalf("resolved as %q", u)
		}
	}
	ran := false
	for _, u := range resolver.resolvedUsers() {
		if u == "user-2" {
			ran = true
		}
	}
	if !ran {
		t.Fatalf("user-2's item never resolved as user-2: %v", resolver.resolvedUsers())
	}
	msgs, _ := conv.Read(ctx, queueChat, 0, 200)
	for _, m := range msgs {
		if m.Role == conversation.RoleUser && m.AuthorUserID != "" && m.AuthorUserID != "user-2" {
			t.Fatalf("saved turn attributed to %q", m.AuthorUserID)
		}
	}
}

// Permission revoked after the send was acknowledged as queued: when the
// agent frees up the turn does not run, nothing is saved in the transcript,
// and the item stays visible with the reason.
func TestAgentMailbox_RevokedAfterAcknowledgementDoesNotRun(t *testing.T) {
	ctr := successContainer()
	b, store, resolver, conv := surfaceBridge(t, queueChatInfo(), ctr)
	ctx := context.Background()
	b.AgentRunLock().TryStart("agent-1")
	q := queueSend(t, b, "user-1", "chat-m1", "after my access ends")
	if q.ItemID == "" {
		t.Fatal("acknowledgement without an item id")
	}
	resolver.revoke("user-1")
	b.AgentRunLock().End("agent-1")
	waitFor(t, "the item to be refused", func() bool {
		it, err := store.Get(ctx, "chat-m1", q.ItemID)
		return err == nil && it.NotRunReason != "" && settled(b, "chat-m1")
	})
	it, _ := store.Get(ctx, "chat-m1", q.ItemID)
	if it.State != chatqueue.StatePaused || it.NotRunReason != chatqueue.NotRunAuthorityRevoked {
		t.Fatalf("refused item: %+v", it)
	}
	time.Sleep(50 * time.Millisecond)
	if ctr.runs.Load() != 0 || chatUserTurns(conv, "chat-m1", "") != 0 {
		t.Fatalf("revoked turn ran: runs=%d", ctr.runs.Load())
	}
	if chats, _ := store.MailboxChats(ctx, "agent-1", 10); len(chats) != 0 {
		t.Fatalf("a chat with nothing to start still waits in the mailbox: %v", chats)
	}
}

// Audit test 14 and the routine-vs-chat starvation check: a routine whose
// steps (pipeline runner, concurrency_key serialised) take the agent one
// after another through Acquire/End must not starve a chat queued in the
// mailbox, and the routine must keep making progress after the chat ran.
func TestAgentMailbox_QueuedChatNotStarvedByRoutineWaiters(t *testing.T) {
	ctr := successContainer()
	b, store, _, conv := surfaceBridge(t, queueChatInfo(), ctr)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lock := b.AgentRunLock()
	if !lock.TryStart("agent-1") {
		t.Fatal("routine could not take the agent")
	}
	queueSend(t, b, "user-1", "chat-m1", "while the routine runs")

	var steps, chatRanAtStep atomic.Int32
	chatRanAtStep.Store(-1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			time.Sleep(15 * time.Millisecond) // the step's work
			steps.Add(1)
			lock.End("agent-1")
			if ctx.Err() != nil || !lock.Acquire(ctx, "agent-1") { // the next step of the routine
				return
			}
		}
	}()
	const maxReleases = 20
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && chatRanAtStep.Load() < 0 && steps.Load() < maxReleases*2 {
		if chatUserTurns(conv, "chat-m1", "while the routine runs") == 1 {
			chatRanAtStep.Store(steps.Load())
		}
		time.Sleep(2 * time.Millisecond)
	}
	ranAt := chatRanAtStep.Load()
	if ranAt < 0 {
		cancel()
		<-done
		items, _ := store.List(context.Background(), "chat-m1")
		t.Fatalf("the queued chat did not run within %d routine steps (still queued: %d); every release went to the routine's next Acquire", steps.Load(), len(items))
	}
	if ranAt > maxReleases {
		t.Fatalf("chat ran only after %d routine steps, want within %d", ranAt, maxReleases)
	}
	before := steps.Load()
	waitFor(t, "the routine to keep running after the chat", func() bool { return steps.Load() >= before+3 })
	cancel()
	<-done
}

// Audit test 16: a release wakes every chat waiting in the mailbox, but only
// one of them can win the agent. The losers must not resolve the chat (which
// decrypts its credentials) just to find the agent busy again.
func TestAgentMailbox_WakeDoesNotResolveForLosers(t *testing.T) {
	ctr := &blockingContainer{entered: make(chan struct{}), proceed: make(chan struct{}), err: fmt.Errorf("stop here")}
	b, _, resolver, _ := surfaceBridge(t, queueChatInfo(), ctr)
	b.AgentRunLock().TryStart("agent-1")
	chats := []string{"chat-m1", "chat-m2", "chat-m3"}
	for _, chat := range chats {
		queueSend(t, b, "user-1", chat, "question "+chat)
	}
	resolver.reset()
	b.AgentRunLock().End("agent-1")
	select {
	case <-ctr.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("no queued chat started after the release")
	}
	time.Sleep(150 * time.Millisecond) // let every woken loser finish its try
	resolving := 0
	for _, chat := range chats {
		if resolver.resolvesOf(chat) > 0 {
			resolving++
		}
	}
	close(ctr.proceed)
	waitFor(t, "the queue to settle", func() bool { return settled(b, chats...) })
	if resolving > 1 {
		t.Fatalf("one release resolved %d chats (credentials decrypted for every loser), want 1", resolving)
	}
	if resolving == 0 {
		t.Fatal("the started chat was never resolved")
	}
}

// A credential wait is recorded before its "kept, will be answered" note is
// written (keepWaitingForCredential). A sweep in that window (a credential
// added at that moment pokes it) must leave the wait for a later sweep, not
// end it as "can no longer be sent again": the chat already tells the person
// the message will be answered.
func TestCredentialWait_SweepBeforeNoteKeepsWait(t *testing.T) {
	ctr := successContainer()
	b, store, resolver, conv := surfaceBridge(t, queueChatInfo(), ctr)
	ctx := context.Background()
	msg := conversation.Message{ID: "msg-window", ChatID: queueChat, AgentID: "agent-1", Role: conversation.RoleUser, Content: "kept for later", AuthorUserID: "user-1", Timestamp: time.Now()}
	if err := conv.Append(ctx, queueChat, msg); err != nil {
		t.Fatal(err)
	}
	info, err := resolver.ResolveHumanChat(ctx, "user-1", queueChat)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.AddWait(ctx, chatqueue.Wait{ChatID: queueChat, MessageID: msg.ID, UserID: "user-1", AgentID: "agent-1", Provider: "ANTHROPIC", Authority: encodeAuthority(info.HumanAuthority)}); err != nil {
		t.Fatal(err)
	}
	b.SweepCredentialWaits(ctx)
	waitFor(t, "the sweep's try to settle", func() bool {
		waits, _ := store.ChatWaits(ctx, queueChat)
		return settled(b, queueChat) && (len(waits) == 0 || waits[0].State != "starting")
	})
	waits, _ := store.ChatWaits(ctx, queueChat)
	if len(waits) == 0 && ctr.runs.Load() == 0 {
		t.Fatal("a sweep between AddWait and the not-run note deleted the wait (resend_unavailable): the kept message is never answered")
	}
	if len(waits) == 1 && waits[0].State != "waiting" {
		t.Fatalf("the kept wait is %q after the sweep, want waiting for a later sweep", waits[0].State)
	}
}

// Audit test 15, at the lock both surfaces share: an assignment (or @mention
// dispatch) waiting in Acquire for an agent whose chats keep the mailbox full
// gets the agent on the next release, and the chats still all run after it.
func TestAgentMailbox_AssignmentWaiterNotStarvedByChatMailbox(t *testing.T) {
	ctr := successContainer()
	b, store, _, conv := surfaceBridge(t, queueChatInfo(), ctr)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	lock := b.AgentRunLock()
	lock.TryStart("agent-1") // a chat run holds the agent
	chats := []string{"chat-m1", "chat-m2", "chat-m3"}
	for _, chat := range chats {
		queueSend(t, b, "user-1", chat, "question "+chat)
	}
	acquired := make(chan int, 1)
	go func() {
		if lock.Acquire(ctx, "agent-1") {
			ran := 0
			for _, chat := range chats {
				ran += chatUserTurns(conv, chat, "")
			}
			acquired <- ran
			time.Sleep(20 * time.Millisecond) // the assignment's run
			lock.End("agent-1")
		}
	}()
	waitFor(t, "the assignment to wait in Acquire", func() bool { return lockHasWaiter(lock, "agent-1") })
	lock.End("agent-1")
	select {
	case ran := <-acquired:
		// The assignment's release went to the mailbox first, so one chat
		// may run before it; the chat's release then goes to the waiting
		// assignment (AgentRunLock.End), however late its goroutine runs,
		// not to the mailbox's next chat.
		if ran > 1 {
			t.Fatalf("%d of %d queued chats ran before the waiting assignment got the agent, want at most 1", ran, len(chats))
		}
	case <-ctx.Done():
		t.Fatal("the waiting assignment never got the agent")
	}
	for _, chat := range chats {
		waitFor(t, chat+" to run after the assignment", func() bool {
			items, _ := store.List(context.Background(), chat)
			return chatUserTurns(conv, chat, "question "+chat) == 1 && len(items) == 0
		})
	}
	waitFor(t, "the agent to be free", func() bool { return settled(b, chats...) })
	if got := ctr.runs.Load(); got != 3 {
		t.Fatalf("%d chat runs, want 3", got)
	}
}

// lockHasWaiter reports whether some Acquire waits for key.
func lockHasWaiter(l *AgentRunLock, key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	_, ok := l.released[key]
	return ok
}
