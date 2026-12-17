package sessions

import (
	"context"
	"testing"
	"time"
)

func deferredStore(t *testing.T, delay time.Duration) *DBStore {
	t.Helper()
	store := NewDBStore(newTestDB(t)).WithDeferredTouches()
	store.touchDelay = delay
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		store.Flush(ctx)
	})
	return store
}

func lastUsed(t *testing.T, store *DBStore, id string) time.Time {
	t.Helper()
	got, err := store.Get(context.Background(), id)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	return got.LastUsedAt
}

func flush(t *testing.T, store *DBStore) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if !store.Flush(ctx) {
		t.Fatal("flush did not finish")
	}
}

// The request path records the touch in memory; the database sees it only
// when the queue is written, and then once per session.
func TestDeferredTouchWritesOffTheRequestPathAndCoalesces(t *testing.T) {
	store := deferredStore(t, time.Hour)
	ctx := context.Background()
	a, err := store.Create(ctx, "u1", "", "", 2*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	b, err := store.Create(ctx, "u1", "", "", 2*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	created := lastUsed(t, store, a.ID)
	at := time.Now().Add(time.Hour).UTC()
	store.SetClock(func() time.Time { return at })
	for range 50 {
		if err := store.TouchLastUsed(ctx, a.ID); err != nil {
			t.Fatal(err)
		}
		if err := store.TouchLastUsed(ctx, b.ID); err != nil {
			t.Fatal(err)
		}
	}
	if got := lastUsed(t, store, a.ID); !got.Equal(created) {
		t.Fatalf("touch reached the database before the flush: %v", got)
	}
	store.touchMu.Lock()
	queued := len(store.touches.pending)
	store.touchMu.Unlock()
	if queued != 2 {
		t.Fatalf("queued touches = %d, want one per session", queued)
	}
	flush(t, store)
	want := at.Truncate(time.Second)
	for _, id := range []string{a.ID, b.ID} {
		if got := lastUsed(t, store, id); !got.Equal(want) {
			t.Errorf("last_used_at = %v, want %v", got, want)
		}
	}
	store.touchMu.Lock()
	running := store.touches.running
	store.touchMu.Unlock()
	if running {
		t.Fatal("touch worker still running with an empty queue")
	}
}

func TestDeferredTouchWorkerWritesAfterDelayAndRestarts(t *testing.T) {
	store := deferredStore(t, 10*time.Millisecond)
	ctx := context.Background()
	sess, err := store.Create(ctx, "u1", "", "", 3*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	for i, offset := range []time.Duration{time.Hour, time.Hour + 2*LastUsedThrottle} {
		at := time.Now().Add(offset).UTC()
		store.SetClock(func() time.Time { return at })
		if err := store.TouchLastUsed(ctx, sess.ID); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(5 * time.Second)
		for !lastUsed(t, store, sess.ID).Equal(at.Truncate(time.Second)) {
			if time.Now().After(deadline) {
				t.Fatalf("touch %d was never written", i)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
}

// Revoking drops a queued touch, and a session revoked by user (whose queued
// touches are not looked up) is protected by the UPDATE's own condition.
func TestDeferredTouchNeverTouchesRevokedSession(t *testing.T) {
	for _, mode := range []string{"revoke", "revoke_with_change", "revoke_all"} {
		t.Run(mode, func(t *testing.T) {
			store := deferredStore(t, time.Hour)
			ctx := context.Background()
			sess, err := store.Create(ctx, "u1", "", "", 2*time.Hour)
			if err != nil {
				t.Fatal(err)
			}
			before := lastUsed(t, store, sess.ID)
			at := time.Now().Add(time.Hour).UTC()
			store.SetClock(func() time.Time { return at })
			if err := store.TouchLastUsed(ctx, sess.ID); err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "revoke":
				err = store.Revoke(ctx, sess.ID, ReasonLogout)
			case "revoke_with_change":
				_, err = store.RevokeWithChange(ctx, sess.ID, ReasonLogout)
			case "revoke_all":
				_, err = store.RevokeAllForUser(ctx, "u1", ReasonPasswordChange)
			}
			if err != nil {
				t.Fatal(err)
			}
			flush(t, store)
			if got := lastUsed(t, store, sess.ID); !got.Equal(before) {
				t.Fatalf("revoked session touched: %v -> %v", before, got)
			}
		})
	}
}

func TestDeferredTouchNeverMovesBackwards(t *testing.T) {
	store := deferredStore(t, time.Hour)
	ctx := context.Background()
	sess, err := store.Create(ctx, "u1", "", "", 2*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	created := lastUsed(t, store, sess.ID)
	at := created.Add(-time.Hour)
	store.SetClock(func() time.Time { return at })
	if err := store.TouchLastUsed(ctx, sess.ID); err != nil {
		t.Fatal(err)
	}
	flush(t, store)
	if got := lastUsed(t, store, sess.ID); !got.Equal(created) {
		t.Fatalf("an older touch moved last_used_at back: %v -> %v", created, got)
	}
}

// Server shutdown flushes every store with queued touches.
func TestFlushDeferredTouchesWritesQueuedTouchesAtShutdown(t *testing.T) {
	store := deferredStore(t, time.Hour)
	ctx := context.Background()
	sess, err := store.Create(ctx, "u1", "", "", 2*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now().Add(time.Hour).UTC()
	store.SetClock(func() time.Time { return at })
	if err := store.TouchLastUsed(ctx, sess.ID); err != nil {
		t.Fatal(err)
	}
	flushCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if !FlushDeferredTouches(flushCtx) {
		t.Fatal("shutdown flush did not finish")
	}
	if got := lastUsed(t, store, sess.ID); !got.Equal(at.Truncate(time.Second)) {
		t.Fatalf("queued touch lost at shutdown: %v", got)
	}
	if !FlushDeferredTouches(flushCtx) {
		t.Fatal("second flush with nothing queued did not return")
	}
}

// A failed batch clears the throttle, so the next request queues again
// instead of hiding the failure for a minute.
func TestDeferredTouchFailureIsRetriedByNextRequest(t *testing.T) {
	store := NewDBStore(newBareDB(t)).WithDeferredTouches() // every UPDATE fails
	store.touchDelay = time.Hour
	fixed := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	store.SetClock(func() time.Time { return fixed })
	ctx := context.Background()
	if err := store.TouchLastUsed(ctx, "s_x"); err != nil {
		t.Fatalf("deferred touch returned %v", err)
	}
	flush(t, store)
	if err := store.TouchLastUsed(ctx, "s_x"); err != nil {
		t.Fatal(err)
	}
	store.touchMu.Lock()
	_, queued := store.touches.pending["s_x"]
	store.touchMu.Unlock()
	if !queued {
		t.Fatal("failed touch stayed throttled; the next request did not queue it again")
	}
	flush(t, store)
}
