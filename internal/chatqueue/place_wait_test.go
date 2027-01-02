package chatqueue

import (
	"testing"
	"time"
)

// A message that waits for a run place has no time limit and is no missing
// model login; both hold the chat's queue.
func TestStore_PlaceWaitsAreTheirOwnKind(t *testing.T) {
	s := NewStore(queueTestDB(t))
	clock := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return clock }
	for id, reason := range map[string]string{"m-login": "", "m-place": WaitPlace} {
		if err := s.AddWait(t.Context(), Wait{ChatID: "chat", MessageID: id, UserID: "alice", AgentID: "agent", Reason: reason}); err != nil {
			t.Fatal(err)
		}
	}
	only := func(what string, got []Wait, err error, want string) {
		t.Helper()
		if err != nil || len(got) != 1 || got[0].MessageID != want {
			t.Errorf("%s = %+v, %v; want only %s", what, got, err, want)
		}
	}
	got, err := s.WaitingWaits(t.Context(), 10)
	only("credential waits", got, err, "m-login")
	got, err = s.ExpiredWaits(t.Context(), clock.AddDate(1, 0, 0), 10)
	only("expired after a year", got, err, "m-login")
	got, err = s.PlaceWaits(t.Context(), 10)
	only("place waits", got, err, "m-place")
	if err := s.DeleteWait(t.Context(), "chat", "m-login"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Enqueue(t.Context(), "chat", "alice", "behind", nil, 0); err != nil {
		t.Fatal(err)
	}
	if item, ok, err := s.ClaimNext(t.Context(), "chat"); err != nil || ok {
		t.Errorf("claimed %+v ahead of the waiting message (%v)", item, err)
	}
}
