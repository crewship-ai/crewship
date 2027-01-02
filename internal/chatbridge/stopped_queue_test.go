package chatbridge

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"testing"
	"testing/synctest"
	"time"

	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/chatqueue"
	"github.com/crewship-ai/crewship/internal/ws"
)

// stopHost hands the test the stop of a run that the server starts by itself,
// as the hub's registry does.
type stopHost struct {
	stops chan *ws.RunStop
	ended chan struct{}
}

func (h *stopHost) BeginSessionRun(string) ws.SessionRun { return nopSessionRun{} }
func (h *stopHost) RegisterServerRun(string, string, context.CancelFunc) (func(error), bool) {
	return func(error) {}, true
}
func (h *stopHost) RegisterStoppableRun(_, _ string, s *ws.RunStop) (func(error), bool) {
	h.stops <- s
	return func(error) { close(h.ended) }, true
}
func (h *stopHost) ServerRunContext() context.Context            { return context.Background() }
func (h *stopHost) BroadcastChannel(string, string, string, any) {}

type heldResolver struct {
	*queueResolver
	entered, leave chan struct{}
}

func (r *heldResolver) ResolveHumanChat(ctx context.Context, user, chat string) (*ChatInfo, error) {
	r.entered <- struct{}{}
	<-r.leave
	return r.queueResolver.ResolveHumanChat(ctx, user, chat)
}

// A message that waited for its busy agent starts, the person stops it, and the
// stop is accepted. The server either dies before the start has returned, and
// the next one may not start the message, or goes on and shows the stop.
func TestStoppedQueuedMessageNeverStarts(t *testing.T) {
	const chat, text = "chat-m1", "stopped by a person"
	for _, dies := range []bool{true, false} {
		t.Run(map[bool]string{true: "server dies", false: "server goes on"}[dies], func(t *testing.T) {
			b, store, resolver, ctr, conv := queueBridge(t, queueChatInfo())
			b.AgentRunLock().TryStart("agent-1")
			queueWhileBusy(t, b, chat, text)
			behind, err := store.Enqueue(t.Context(), chat, "user-1", "behind it", nil, 0)
			if err != nil {
				t.Fatal(err)
			}
			held := &heldResolver{resolver, make(chan struct{}, 8), make(chan struct{})}
			b.resolver = held
			host := &stopHost{make(chan *ws.RunStop, 1), make(chan struct{})}
			b.queueHost = host
			b.AgentRunLock().End("agent-1") // its mailbox starts the message
			stop := <-host.stops
			<-held.entered
			if err := stop.Request(); err != nil {
				t.Fatalf("refused: %v", err)
			}
			if !dies {
				close(held.leave)
				waitFor(t, "the stop in the chat", func() bool { msgs, _ := conv.Read(t.Context(), chat, 0, 0); return len(msgs) == 2 })
				msgs, _ := conv.Read(t.Context(), chat, 0, 0)
				if msgs[0].Content != text || msgs[1].Content != "" || fmt.Sprint(msgs[1].Metadata) != "map["+InterruptedMetadataKey+":true]" {
					t.Fatalf("chat = %+v", msgs)
				}
				<-host.ended
				waitFor(t, "the message behind the stopped one to pause", func() bool {
					it, err := store.Get(t.Context(), chat, behind.ID)
					return err == nil && it.State == chatqueue.StatePaused
				})
				if ctr.starts.Load() != 0 {
					t.Fatal("the stopped message started its agent")
				}
				return
			}
			b2 := New(b.orch, ctr, conv, b.logWriter, resolver, BridgeConfig{}, slog.Default())
			b2.SetChatQueue(store, nil)
			if err := b2.RecoverQueueAfterRestart(t.Context()); err != nil {
				t.Fatal(err)
			}
			items, err := store.List(t.Context(), chat)
			if err != nil || len(items) != 2 || items[0].State != chatqueue.StatePaused || items[1].State != chatqueue.StatePaused {
				t.Fatalf("after the restart the queue holds %+v, %v", items, err)
			}
			close(held.leave) // the old server still writes: not into a removed folder
			<-host.ended
			waitFor(t, "the old server's last words", func() bool {
				msgs, _ := conv.Read(t.Context(), chat, 0, 0)
				return len(msgs) == 2 && b.AgentRunLock().FreeForMailbox("agent-1") && !b.runInFlightOrDrainOwed(chat)
			})
		})
	}
}

// The server writes and starts a network continuation by itself, again after a
// restart. An accepted stop takes it out for good.
func TestStoppedNetworkContinuationNeverStarts(t *testing.T) {
	for _, stopped := range []bool{false, true} {
		t.Run(fmt.Sprint(stopped), func(t *testing.T) {
			b, store, _, _, _, db := queueBridgeDB(t, queueChatInfo())
			item, err := store.Enqueue(t.Context(), queueChat, "user-1", "continue", nil, 0)
			if err != nil {
				t.Fatal(err)
			}
			for _, statement := range []string{
				`INSERT INTO crew_network_requests(id,crew_id,host,port,state,created_at,last_requested_at) VALUES('request','crew-1','docs.example.org',443,'active','now','now')`,
				`INSERT INTO crew_network_request_runs(request_id,run_id,chat_id,agent_id,wait_authority,queued_message_id) VALUES('request','run','` + queueChat + `','agent-1','{}','` + item.ID + `')`,
				`UPDATE chat_queued_messages SET state='starting'`,
			} {
				if _, err := db.Exec(statement); err != nil {
					t.Fatalf("%s: %v", statement, err)
				}
			}
			ctx, stop := ws.NewRunStop(t.Context())
			defer stop.End()
			b.storeEarlyStop(ctx, queueChat, ws.ChatMessageOption{QueuedItemID: item.ID, NetworkContinuation: true}, "")
			if stopped {
				if err := stop.Request(); err != nil {
					t.Fatal(err)
				}
			}
			if err := store.PauseAllAfterRestart(t.Context()); err != nil {
				t.Fatal(err)
			}
			got, err := store.Get(t.Context(), queueChat, item.ID)
			if stopped != errors.Is(err, chatqueue.ErrNotFound) || !stopped && got.State != chatqueue.StateQueued {
				t.Fatalf("after the restart: %+v, %v", got, err)
			}
		})
	}
}

// A stop that cannot be kept for the next server is refused.
func TestEarlyStopThatCannotBeStoredIsRefused(t *testing.T) {
	b, _, _, _, _, db := queueBridgeDB(t, queueChatInfo())
	ctx, stop := ws.NewRunStop(t.Context())
	defer stop.End()
	b.storeEarlyStop(ctx, queueChat, ws.ChatMessageOption{QueuedItemID: "cq_1"}, "")
	_ = db.Close()
	if err := stop.Request(); !errors.Is(err, ws.ErrStopNotTaken) || ctx.Err() != nil {
		t.Fatalf("answer %v, context %v", err, ctx.Err())
	}
}

// A saved message keeps running until the caller's context counts again.
func TestUntilSavedIsBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		parent, end := context.WithCancelCause(t.Context())
		ctx, follow := untilSaved(parent)
		defer follow()
		end(ws.ErrExplicitStopRequested)
		synctest.Wait()
		if ctx.Err() != nil {
			t.Fatal("the stop cut the save off")
		}
		time.Sleep(ledgerWriteTimeout + time.Millisecond)
		synctest.Wait()
		if !errors.Is(context.Cause(ctx), ws.ErrExplicitStopRequested) {
			t.Fatalf("cause = %v", context.Cause(ctx))
		}
	})
}

func TestUntilSavedKeepsTheDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		parent, end := context.WithTimeout(t.Context(), time.Second)
		defer end()
		ctx, saved := untilSaved(parent)
		defer saved()
		time.Sleep(time.Second)
		synctest.Wait()
		if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
			t.Fatalf("err = %v", ctx.Err())
		}
	})
}

// The end is looked at right after the cancel, by the turn and by what it
// started. A late one would turn a stop into a finished reply, or a failure of
// the agent into a stop.
func TestSavedContextEndsWithItsCaller(t *testing.T) {
	type key struct{}
	parent, end := context.WithCancelCause(context.WithValue(t.Context(), key{}, "old"))
	ctx, saved := untilSaved(parent)
	ctx = savedContext{parent, context.WithValue(ctx, key{}, "new")}
	saved()
	child, cancel := context.WithCancel(ctx)
	defer cancel()
	if ctx.Err() != nil || child.Err() != nil || child.Value(key{}) != "new" {
		t.Fatalf("before: %v, %v, %v", ctx.Err(), child.Err(), child.Value(key{}))
	}
	end(ws.ErrExplicitStopRequested)
	for name, c := range map[string]context.Context{"turn": ctx, "child": child} {
		if !errors.Is(c.Err(), context.Canceled) || !errors.Is(context.Cause(c), ws.ErrExplicitStopRequested) {
			t.Fatalf("%s: %v, cause %v", name, c.Err(), context.Cause(c))
		}
	}
}

// Without a model credential the message waits and runs by itself later. A stop
// that comes while it is put aside must take the wait along.
func TestStopWhileAMessageIsPutAsideForACredential(t *testing.T) {
	for _, when := range []string{"never", "before the wait", "after the wait"} {
		t.Run(when, func(t *testing.T) {
			b, store, _, _, _ := queueBridge(t, queueChatInfo())
			info := queueChatInfo()
			info.HumanAuthority = &chataudience.Receipt{UserID: "user-1", ChatID: queueChat}
			ctx, stop := ws.NewRunStop(t.Context())
			defer stop.End()
			request := func() {
				if err := stop.Request(); err != nil {
					t.Fatal(err)
				}
			}
			if when == "before the wait" {
				request()
			}
			promised := false
			err := b.keepWaitingForCredential(ctx, info, "user-1", queueChat, "message", "", func(ws.ChatEvent) {},
				func(refusal error, _, _ string, _ map[string]any) (error, map[string]any) {
					promised = true
					if when == "after the wait" {
						request()
					}
					return refusal, map[string]any{}
				}, ws.ChatMessageOption{}, func() error { return ws.ErrRunCancelled })
			waits, listErr := store.ChatWaits(t.Context(), queueChat)
			if listErr != nil || (len(waits) == 0) != (when != "never") || errors.Is(err, ws.ErrRunCancelled) != (when != "never") {
				t.Fatalf("waits %+v (%v), answer %v", waits, listErr, err)
			}
			if promised != (when != "before the wait") {
				t.Fatalf("a note that the answer comes later: %v", promised)
			}
		})
	}
}
