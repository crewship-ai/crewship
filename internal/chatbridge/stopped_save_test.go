package chatbridge

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/chatqueue"
	"github.com/crewship-ai/crewship/internal/conversation"
	"github.com/crewship-ai/crewship/internal/ws"
)

type stallingWrite struct {
	stop func()
	wait time.Duration
}

func (w stallingWrite) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte("conversation search mirror write failed")) {
		w.stop()
		time.Sleep(w.wait)
	}
	return len(p), nil
}

// The production path of the bound: a Stop in the middle of a save that takes
// longer than the five seconds, between the append and its fsync.
func TestStopWhileTheSaveStalls(t *testing.T) {
	for name, wait := range map[string]time.Duration{"within the bound": time.Second, "past the bound": ledgerWriteTimeout + 500*time.Millisecond} {
		t.Run(name, func(t *testing.T) {
			f := newDedupeFixture(t)
			ctx, stop := ws.NewRunStop(t.Context())
			defer stop.End()
			f.conv = conversation.NewStore(f.dir, slog.New(slog.NewTextHandler(stallingWrite{func() {
				if err := stop.Request(); err != nil {
					t.Error(err)
				}
			}, wait}, nil)), conversation.WithDB(f.db.DB))
			if _, err := f.db.Exec("CREATE TRIGGER stop_mirror BEFORE INSERT ON conversation_messages BEGIN SELECT RAISE(ABORT,'test mirror failure'); END"); err != nil {
				t.Fatal(err)
			}
			ctr := &countingFailContainer{}
			b, s := f.bridge(ctr)
			it, _, err := s.EnqueueItem(t.Context(), chatqueue.NewItem{ChatID: "chat-d1", UserID: "user-1", Content: "stalled", ClientMessageID: "client"})
			if err != nil {
				t.Fatal(err)
			}
			if _, ok, err := s.ClaimNext(t.Context(), it.ChatID); err != nil || !ok {
				t.Fatal(ok, err)
			}
			err = b.HandleChatMessage(ctx, it.UserID, it.ChatID, it.Content, func(ws.ChatEvent) {}, ws.ChatMessageOption{QueuedItemID: it.ID})
			if errors.Is(err, errQueuedAppendUnsettled) != (wait > ledgerWriteTimeout) || ws.EndedByStop(err) == (wait > ledgerWriteTimeout) {
				t.Errorf("answer %v", err)
			}
			if _, err := f.db.Exec("DROP TRIGGER stop_mirror"); err != nil {
				t.Fatal(err)
			}
			if err := b.RecoverQueueAfterRestart(context.Background()); err != nil {
				t.Fatal(err)
			}
			rows, _ := s.List(t.Context(), it.ChatID)
			turns := userTurnIDs(f.conv, it.ChatID)
			if len(turns) != 1 || turns[0] != queuedMessageID(it.ID) || ctr.starts.Load() != 0 || len(rows) != 0 {
				t.Fatalf("turns %v starts %d queue %+v", turns, ctr.starts.Load(), rows)
			}
		})
	}
}
