package chatbridge

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/work"
	"github.com/crewship-ai/crewship/internal/ws"
)

// neverGranted finds a free place whenever it is asked before a start, and
// refuses every start. With saysFull the check right after a refusal says that
// the crew is full.
type neverGranted struct {
	pairResolver
	saysFull bool
	full     atomic.Bool
	starts   atomic.Int64
}

func (r *neverGranted) HostChatAdmission(context.Context, string, string, []string) (work.ChatAdmission, error) {
	full := r.full.Swap(false)
	return work.ChatAdmission{Open: !full, CrewFull: full}, nil
}

func (r *neverGranted) CreateRun(context.Context, string, string, string, string, string, map[string]interface{}) error {
	r.starts.Add(1)
	r.full.Store(r.saysFull)
	return fmt.Errorf("create run: %w", ErrChatCapacityUnavailable)
}

// The check says that there is a place and the start does not get it, over and
// over. The message is tried about once a second, not without a break.
func TestPlaceWait_AStartThatNeverGetsItsPlaceIsNotRepeatedAtOnce(t *testing.T) {
	for name, saysFull := range map[string]bool{"then the crew is full": true, "the check still finds a place": false} {
		t.Run(name, func(t *testing.T) {
			b, _, conv := twoAgentFixture(t, queueChatInfo(), successContainer())
			b.SetChatLedger(&crewDoor{})
			if err := resumeSaved(t, b, conv, "chat-b", "b1", "B1", optIn, func(ws.ChatEvent) {}); !errors.Is(err, ws.ErrWaitsForPlace) {
				t.Fatal(err)
			}
			r := &neverGranted{pairResolver: b.resolver.(pairResolver), saysFull: saysFull}
			b.resolver = r
			b.SetChatLedger(r)
			b.pokePlaceWaits()
			time.Sleep(2500 * time.Millisecond)
			n := r.starts.Load()
			if n < 2 || n > 3 {
				t.Errorf("%d starts in 2.5 s, want 2 or 3: tried again, with a pause", n)
			}
			if waits := placeWaits(t, b, "chat-b"); len(waits) != 1 {
				t.Errorf("waits = %+v, want the message to wait on", waits)
			}
			if err := b.RemoveQueued(t.Context(), "chat-b", "b1", "user-1"); err != nil {
				// It may be starting at this moment; the fixture ends with it.
				t.Log(err)
			}
		})
	}
}

// The pause holds only the message that was just tried and what stands behind
// it in its chat. A message that was not tried starts as soon as it can.
func TestPlaceWait_ThePauseHoldsNobodyElse(t *testing.T) {
	c := successContainer()
	b, _, conv := twoAgentFixture(t, queueChatInfo(), c)
	door := &crewDoor{}
	b.SetChatLedger(door)
	for _, m := range [][2]string{{"chat-b", "b1"}, {"chat-b", "b2"}, {"chat-m1", "m1"}} {
		if err := resumeSaved(t, b, conv, m[0], m[1], m[1], optIn, func(ws.ChatEvent) {}); !errors.Is(err, ws.ErrWaitsForPlace) {
			t.Fatal(m, err)
		}
	}
	// As after a start that lost its place, for as long as the test runs.
	b.placeTried.Store("b1", struct{}{})
	door.open.Store(true)
	if n := b.sweepPlaceWaits(t.Context()); n != 1 {
		t.Fatalf("%d started, want the message of the other chat at once", n)
	}
	waitForWithin(t, independentAgentWait, "the other chat's message to run", func() bool {
		return c.runs.Load() == 1 && len(placeWaits(t, b, "chat-m1")) == 0 && settled(b, "chat-m1")
	})
	if waits := placeWaits(t, b, "chat-b"); len(waits) != 2 {
		t.Errorf("waits = %+v, want the second message to stay behind the first", waits)
	}
	b.placeTried.Delete("b1")
	b.pokePlaceWaits()
	waitForWithin(t, independentAgentWait, "both messages to run", func() bool { return c.runs.Load() == 3 })
	placeDone(t, b, "chat-b")
}
