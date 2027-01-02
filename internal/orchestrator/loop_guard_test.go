package orchestrator

import (
	"encoding/json"
	"testing"
	"time"
)

// A run that never repeats a call the required number of times must not trip,
// even when the same tool is used repeatedly with *different* inputs.
func TestLoopGuard_VariedCallsNeverTrip(t *testing.T) {
	g := &loopGuard{}
	for i := 0; i < 50; i++ {
		if g.observe("Read", map[string]any{"path": i}) {
			t.Fatalf("guard tripped on varied inputs at i=%d", i)
		}
	}
	if g.Tripped() {
		t.Fatal("guard reports tripped after only varied calls")
	}
}

// The identical (tool, input) pair repeated loopGuardThreshold times in a row
// trips exactly once, on the threshold-th call.
func TestLoopGuard_IdenticalCallsTripOnce(t *testing.T) {
	g := &loopGuard{}
	input := map[string]any{"cmd": "status", "flag": true}
	trips := 0
	for i := 1; i <= loopGuardThreshold+3; i++ {
		if g.observe("Bash", input) {
			trips++
			if i != loopGuardThreshold {
				t.Fatalf("tripped on call %d, want first trip on call %d", i, loopGuardThreshold)
			}
		}
	}
	if trips != 1 {
		t.Fatalf("guard tripped %d times, want exactly 1", trips)
	}
	if !g.Tripped() {
		t.Fatal("Tripped() false after threshold reached")
	}
}

// A differing call in the middle of a streak resets it: a genuine poll that
// eventually changes state (or interleaves other work) must survive.
func TestLoopGuard_DifferingCallResetsStreak(t *testing.T) {
	g := &loopGuard{}
	same := map[string]any{"cmd": "poll"}
	// One short of the threshold with identical calls...
	for i := 0; i < loopGuardThreshold-1; i++ {
		if g.observe("Bash", same) {
			t.Fatal("tripped before threshold")
		}
	}
	// ...then a different call breaks the streak.
	if g.observe("Bash", map[string]any{"cmd": "done"}) {
		t.Fatal("tripped on the differing call")
	}
	// Back to the original: streak restarts from 1, must not trip yet.
	if g.observe("Bash", same) {
		t.Fatal("tripped immediately after reset — streak not cleared")
	}
	if g.Tripped() {
		t.Fatal("guard tripped despite a reset breaking the streak")
	}
}

// Identical tool name with structurally-equal input must share a signature
// regardless of Go map ordering, and differing input must not.
func TestToolCallSignature(t *testing.T) {
	sig := func(name string, input any) string {
		t.Helper()
		s, known := toolCallSignature(name, input)
		if !known {
			t.Fatalf("input of %s is known", name)
		}
		return s
	}
	a := sig("Read", map[string]any{"path": "/x", "n": 1})
	b := sig("Read", map[string]any{"n": 1, "path": "/x"})
	if a != b {
		t.Fatalf("signatures differ for equal input:\n a=%q\n b=%q", a, b)
	}
	if sig("Read", map[string]any{"path": "/x"}) == sig("Read", map[string]any{"path": "/y"}) {
		t.Fatal("signatures collide for different input")
	}
	if sig("Read", map[string]any{}) == sig("Write", map[string]any{}) {
		t.Fatal("signatures collide across tool names")
	}
}

// Calls without a known input cannot be told apart: they never count, and end a streak.
func TestLoopGuard_UnknownInputNeverCounts(t *testing.T) {
	var typedNil map[string]any
	for name, input := range map[string]any{"missing": nil, "typed nil": typedNil, "raw null": json.RawMessage("null"), "unencodable": make(chan int)} {
		t.Run(name, func(t *testing.T) {
			g := &loopGuard{}
			for range loopGuardThreshold * 3 {
				if g.observe("poll", input) {
					t.Fatal("tripped on calls without a known input")
				}
			}
			same := map[string]any{"cmd": "poll"}
			for range loopGuardThreshold - 1 {
				g.observe("poll", same)
			}
			g.observe("poll", input)
			if g.observe("poll", same) || g.Tripped() {
				t.Fatal("an unknown call did not end the streak")
			}
		})
	}
}

// Waiting for a colleague repeats one call until the work ends. Only calls that
// took the time to wait are left out, whatever the call looks like.
func TestLoopGuard_WaitingForAColleagueNeverTrips(t *testing.T) {
	for tool, input := range map[string]map[string]any{
		"mcp__crewship-issues__get_assignment_result": {"assignment_id": "a1"},
		"execute": {"code": "return await tools.crewship_issues.get_assignment_result({assignment_id:'a1'})"},
		"Bash":    {"command": sidecarCall + "'/results/a1?wait=20'"},
		"Shell":   {"command": "make deploy # get_assignment_result"},
	} {
		at := time.Unix(1000, 0)
		guard := func() *loopGuard { return &loopGuard{now: func() time.Time { return at }} }
		g := guard()
		for range 200 {
			at = at.Add(20 * time.Second)
			if g.observe(tool, input) {
				t.Fatalf("%s: stopped while it waited", tool)
			}
		}
		for i := range loopGuardThreshold {
			if g.observe("Bash", map[string]any{"command": "ls"}) != (i == loopGuardThreshold-1) {
				t.Fatalf("%s: another repeated call is no longer counted", tool)
			}
		}
		// Answered at once and asked again at once.
		g = guard()
		for i := 1; i <= loopGuardThreshold+1; i++ {
			at = at.Add(100 * time.Millisecond)
			if g.observe(tool, input) != (i == loopGuardThreshold+1) {
				t.Fatalf("%s: call %d of a loop that does not wait", tool, i)
			}
		}
		// A short answer now and then does not add up over real waits.
		g = guard()
		for i := range 100 {
			if i%3 == 0 {
				at = at.Add(20 * time.Second)
			}
			if g.observe(tool, input) {
				t.Fatalf("%s: stopped at call %d between waits", tool, i)
			}
		}
	}
}

// An agent may wait for several colleagues at once.
func TestLoopGuard_WaitingForSeveralColleagues(t *testing.T) {
	at := time.Unix(1000, 0)
	g := &loopGuard{now: func() time.Time { return at }}
	for range 100 {
		at = at.Add(20 * time.Second)
		for _, id := range []string{"a1", "a2", "a3", "a4", "a5", "a6"} {
			if g.observe("mcp__crewship-issues__get_assignment_result", map[string]any{"assignment_id": id}) {
				t.Fatal("stopped while it waited for several colleagues")
			}
		}
	}
}
