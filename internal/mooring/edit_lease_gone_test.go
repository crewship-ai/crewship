package mooring

import (
	"errors"
	"testing"
)

// The same person's ended editor session is replaced at the next generation;
// a live one, or anyone else's, stays busy. User identity is never editor identity.
func TestEditLeaseAcquireReplacingGoneOwnSessionOnly(t *testing.T) {
	s, db, _, scope, p := editLeaseFixture(t)
	if _, err := db.Exec(`INSERT INTO users(id,email) VALUES('u-other','u-other@example.invalid')`); err != nil {
		t.Fatal(err)
	}
	first, err := s.Acquire(t.Context(), scope, p)
	if err != nil {
		t.Fatal(err)
	}
	sameUser := EditLeasePrincipal{p.ActorID, "tab-b"}
	asked := 0
	alive := func(EditLeasePrincipal) bool { asked++; return false }
	gone := func(holder EditLeasePrincipal) bool { asked++; return holder == p }

	t.Run("a live session of the same person stays busy", func(t *testing.T) {
		if _, err := s.AcquireReplacingGone(t.Context(), scope, sameUser, alive); !errors.Is(err, ErrEditLeaseBusy) {
			t.Fatal("took a live session's lease", err)
		}
		if err := editWrite(t, s, db, first); err != nil {
			t.Fatal("live holder lost write", err)
		}
	})
	t.Run("another person never takes an ended session", func(t *testing.T) {
		before := asked
		other := EditLeasePrincipal{"u-other", "tab-c"}
		if _, err := s.AcquireReplacingGone(t.Context(), scope, other, func(EditLeasePrincipal) bool { asked++; return true }); !errors.Is(err, ErrEditLeaseBusy) {
			t.Fatal("another user took the lease", err)
		}
		if asked != before {
			t.Fatal("liveness asked for another user's holder")
		}
	})
	t.Run("the same person's ended session is replaced and fenced", func(t *testing.T) {
		next, err := s.AcquireReplacingGone(t.Context(), scope, sameUser, gone)
		if err != nil {
			t.Fatal(err)
		}
		if next.Holder != sameUser || next.Generation != first.Generation+1 {
			t.Fatalf("takeover %+v", next)
		}
		if err := editWrite(t, s, db, first); !errors.Is(err, ErrEditLeaseStale) {
			t.Fatal("old session wrote after the takeover", err)
		}
		if _, err := s.Renew(t.Context(), first); !errors.Is(err, ErrEditLeaseStale) {
			t.Fatal("old session renewed after the takeover", err)
		}
		if err := s.Release(t.Context(), first); !errors.Is(err, ErrEditLeaseStale) {
			t.Fatal("old session released the new holder", err)
		}
		if err := editWrite(t, s, db, next); err != nil {
			t.Fatal(err)
		}
		// The holder itself acquiring again keeps its generation.
		again, err := s.AcquireReplacingGone(t.Context(), scope, sameUser, gone)
		if err != nil || again.Generation != next.Generation {
			t.Fatalf("same-session acquire %+v %v", again, err)
		}
	})
	t.Run("plain Acquire never replaces", func(t *testing.T) {
		if _, err := s.Acquire(t.Context(), scope, p); !errors.Is(err, ErrEditLeaseBusy) {
			t.Fatal(err)
		}
	})
}
