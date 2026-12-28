package orchestrator

import (
	"testing"
	"time"
)

// A stopped run is reported after the routines it had started, and says when
// something of theirs could not be ended. A run nobody stopped waits for none.
func TestStoppedRunWaitsForItsRoutines(t *testing.T) {
	o := New(&mockContainer{}, newMemState(), covQuietLogger())
	waited := func(run string) time.Duration {
		start := time.Now()
		o.awaitStoppedRoutines(run)
		return time.Since(start)
	}
	natural := o.FollowStop("natural")
	if d := waited("natural"); d > time.Second {
		t.Fatalf("a run nobody stopped waited %s for its routine", d)
	}
	natural(true)
	if o.StopLeftCommands("natural") {
		t.Fatal("a routine that ended with nobody's stop is told as a leftover of one")
	}
	for name, left := range map[string]bool{"clean": false, "left": true} {
		ended, other := o.FollowStop(name), o.FollowStop(name)
		o.stopRequests.request(name)
		other(false)
		go func() {
			time.Sleep(150 * time.Millisecond)
			ended(left)
			ended(!left) // only the first word counts
		}()
		if d := waited(name); d < 100*time.Millisecond || d > 3*time.Second {
			t.Fatalf("%s: waited %s", name, d)
		}
		if got := o.StopLeftCommands(name); got != left {
			t.Fatalf("%s: leftover = %v", name, got)
		}
	}
	_ = o.FollowStop("stuck")
	o.stopRequests.request("stuck")
	if d := waited("stuck"); d > routineStopWait+2*time.Second || !o.StopLeftCommands("stuck") {
		t.Fatalf("a routine that does not end: waited %s, leftover = %v", d, o.StopLeftCommands("stuck"))
	}
}
