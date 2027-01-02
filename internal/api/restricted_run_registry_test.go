package api

import (
	"context"
	"strconv"
	"testing"
	"time"
)

func stopRestrictedRun(t *testing.T, r *restrictedRunRegistry, key restrictedRunKey) {
	t.Helper()
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	entry, ok := r.begin(key, cancel)
	if !ok {
		t.Fatalf("begin %v refused", key)
	}
	if _, ok := r.stop(key); !ok {
		t.Fatalf("stop %v found no run", key)
	}
	r.end(key, entry)
	if context.Cause(ctx) != errRestrictedRunStopped {
		t.Fatalf("cause = %v", context.Cause(ctx))
	}
}

// A Stop is reported as "stopped" for a while, then forgotten.
func TestRestrictedRunRegistry_StopExpires(t *testing.T) {
	now := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)
	r := &restrictedRunRegistry{now: func() time.Time { return now }}
	key := restrictedRunKey{"ws", "chat", "user"}
	stopRestrictedRun(t, r, key)
	if running, stopped := r.chatState("ws", "chat", "user"); running || !stopped {
		t.Fatalf("right after Stop: running=%v stopped=%v", running, stopped)
	}
	now = now.Add(restrictedStoppedTTL - time.Second)
	if _, stopped := r.chatState("ws", "chat", "user"); !stopped {
		t.Fatal("Stop forgotten before its time")
	}
	now = now.Add(2 * time.Second)
	if _, stopped := r.chatState("ws", "chat", "user"); stopped {
		t.Fatal("Stop still reported after it expired")
	}
	if len(r.stopped) != 0 {
		t.Fatalf("expired entry kept: %d", len(r.stopped))
	}
}

// Many Stops keep the memory bounded: expired entries go on the next Stop and
// the oldest go first past the cap.
func TestRestrictedRunRegistry_StoppedIsBounded(t *testing.T) {
	now := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)
	r := &restrictedRunRegistry{now: func() time.Time { return now }}
	for i := 0; i < restrictedStoppedMax+50; i++ {
		now = now.Add(time.Millisecond)
		stopRestrictedRun(t, r, restrictedRunKey{"ws", "chat-" + strconv.Itoa(i), "user"})
	}
	if len(r.stopped) != restrictedStoppedMax {
		t.Fatalf("stopped holds %d entries, want the cap %d", len(r.stopped), restrictedStoppedMax)
	}
	if _, stopped := r.chatState("ws", "chat-0", "user"); stopped {
		t.Fatal("the oldest Stop should have been dropped first")
	}
	if _, stopped := r.chatState("ws", "chat-"+strconv.Itoa(restrictedStoppedMax+49), "user"); !stopped {
		t.Fatal("the newest Stop must be kept")
	}
	now = now.Add(restrictedStoppedTTL)
	stopRestrictedRun(t, r, restrictedRunKey{"ws", "late", "user"})
	if len(r.stopped) != 1 {
		t.Fatalf("after the TTL a Stop sweeps the expired entries; %d left", len(r.stopped))
	}
}
