//go:build darwin && manual_sleep

package mooring

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"os/exec"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// A Mac that sleeps longer than an edit lock lasts: when it wakes, the old
// holder can neither write nor renew, and somebody else can. Run it with
// scripts/acceptance-macos-sleep-lock.sh, which sets the manual_sleep build tag:
// no ordinary test run contains it. It puts the whole computer to sleep only with
// CREWSHIP_SLEEP_THIS_MAC=1. "rehearse" waits awake instead, which checks the
// steps but says nothing about sleep.
func TestDarwinEditLockEndsWhileTheMacSleeps(t *testing.T) {
	mode := os.Getenv("CREWSHIP_SLEEP_THIS_MAC")
	if mode != "1" && mode != "rehearse" {
		t.Fatal("run scripts/acceptance-macos-sleep-lock.sh, which sets CREWSHIP_SLEEP_THIS_MAC")
	}
	sleeping, ttl := mode == "1", 3*time.Second
	if sleeping {
		ttl = 45 * time.Second
	}
	_, db, _, key := ownerFixture(t)
	clock, err := NewBootOwnerClock()
	if err != nil {
		t.Fatal(err)
	}
	store := NewEditLeaseStore(db.DB, EditLeaseConfig{Enabled: true, Clock: clock, TTL: ttl,
		Authority: func(context.Context, *sql.Tx, EditLeaseAccess) error { return nil }})
	scope := EditLeaseScope{key.WorkspaceID, key.ArtifactID}
	old, err := store.Acquire(t.Context(), scope, EditLeasePrincipal{"u", "before-sleep"})
	if err != nil {
		t.Fatal(err)
	}
	if err = editWrite(t, store, db.DB, old); err != nil {
		t.Fatalf("the holder could not write before sleep: %v", err)
	}
	boot, _, err := clock.Now()
	if err != nil {
		t.Fatal(err)
	}
	since, awake := darwinClock(t, suspendAwareClock), darwinClock(t, unix.CLOCK_UPTIME_RAW)
	elapsed := func() (all, up time.Duration) {
		return darwinClock(t, suspendAwareClock) - since, darwinClock(t, unix.CLOCK_UPTIME_RAW) - awake
	}
	if sleeping {
		if out, e := exec.Command("/usr/bin/pmset", "sleepnow").CombinedOutput(); e != nil {
			t.Fatalf("pmset sleepnow: %v %s", e, out)
		}
	}
	for {
		all, up := elapsed()
		if all > ttl+time.Second {
			break
		}
		if sleeping && up > ttl {
			t.Fatalf("inconclusive: awake %v of %v, the Mac did not sleep long enough", up, all)
		}
		time.Sleep(100 * time.Millisecond)
	}
	all, up := elapsed()
	t.Logf("%v passed, %v of it awake, %v asleep; the lock lasts %v", all, up, all-up, ttl)
	// Asleep for longer than the lock lasts, awake for less: only a clock that
	// counts sleep ends it. Ten seconds asleep and forty awake would prove nothing.
	if sleeping && (all-up <= ttl || up >= ttl) {
		t.Fatalf("inconclusive: asleep %v, awake %v; sleep alone has to outlast the lock", all-up, up)
	}
	if now, _, e := clock.Now(); e != nil || now != boot {
		t.Fatalf("sleep changed the boot identity from %q to %q: %v", boot, now, e)
	}
	if err = editWrite(t, store, db.DB, old); !errors.Is(err, ErrEditLeaseStale) {
		t.Fatalf("the old holder's write after waking: %v", err)
	}
	if _, err = store.Renew(t.Context(), old); err == nil {
		t.Fatal("the old holder renewed the lock after waking")
	}
	next, err := store.Acquire(t.Context(), scope, EditLeasePrincipal{"u", "after-sleep"})
	if err != nil || next.Generation <= old.Generation {
		t.Fatalf("the new holder: %+v %v", next, err)
	}
	if err = editWrite(t, store, db.DB, next); err != nil {
		t.Fatalf("the new holder could not write: %v", err)
	}
}
