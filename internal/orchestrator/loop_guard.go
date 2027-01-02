package orchestrator

import (
	"encoding/json"
	"strings"
	"sync"
	"time"
)

// loopGuardThreshold is the number of consecutive identical tool calls (same
// tool name, same input) after which a background run is stopped. Nobody
// watches such a run, and only Claude Code has a turn cap of its own. A person
// in an interactive chat can press Stop, so there the guard is off: polling one
// job many times is ordinary work.
//
// Any differing call ends the streak. A call whose input is missing or null is
// never counted and ends the streak too: several CLIs leave the input out, and
// such calls look identical whatever they did.
const loopGuardThreshold = 5

// loopGuard detects a stuck agent that repeats the identical tool call with no
// variation. It is adapter-agnostic: it observes the normalized tool_call
// event stream, so it covers every CLI adapter that emits tool calls through
// the shared parser. Safe for concurrent use — the
// stream handler and the abort check run on different goroutines.
type loopGuard struct {
	mu      sync.Mutex
	lastSig string
	count   int
	tripped bool
	// lastWait is when the last call that waits for a colleague was seen.
	lastWait time.Time
	now      func() time.Time // time.Now when nil
}

// loopGuardWaitGap is how far apart two calls that wait for a colleague must be.
// A call that really waited takes about 20 seconds; one that is answered at once
// and repeated at once is a stuck loop like any other.
const loopGuardWaitGap = 10 * time.Second

// observe records one tool call and returns true exactly once — the moment the
// consecutive-identical streak first reaches loopGuardThreshold. Calls after a
// trip return false so the caller's abort fires a single time.
func (g *loopGuard) observe(toolName string, input any) bool {
	sig, known := toolCallSignature(toolName, input)
	g.mu.Lock()
	defer g.mu.Unlock()
	// Waiting for a colleague is the same call again and again, and the agent is
	// told to do it. The run's own time limit still ends it.
	if known && waitsForAssignment(sig) {
		now := time.Now
		if g.now != nil {
			now = g.now
		}
		at := now()
		known = !g.lastWait.IsZero() && at.Sub(g.lastWait) < loopGuardWaitGap
		g.lastWait = at
	}
	if g.tripped {
		return false
	}
	if !known {
		g.lastSig, g.count = "", 0
		return false
	}
	if sig == g.lastSig && g.count > 0 {
		g.count++
	} else {
		g.lastSig = sig
		g.count = 1
	}
	if g.count >= loopGuardThreshold {
		g.tripped = true
		return true
	}
	return false
}

// Tripped reports whether the guard has fired. Read after the stream ends to
// decide whether the run terminated on a loop rather than completing.
func (g *loopGuard) Tripped() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.tripped
}

// waitsForAssignment recognizes the call by its tool name, inside the code some
// CLIs wrap a tool call in, and as the shell recipe.
func waitsForAssignment(sig string) bool {
	return strings.Contains(sig, "get_assignment_result") ||
		strings.Contains(sig, "localhost:9119") && strings.Contains(sig, "/results/") && strings.Contains(sig, "?wait=")
}

// toolCallSignature is the identity key for loop detection: tool name plus a
// canonical JSON encoding of the input. A NUL separator keeps a crafted tool
// name from colliding with the input boundary. known is false when the input is
// missing, null or cannot be encoded, so the call cannot be compared.
func toolCallSignature(toolName string, input any) (sig string, known bool) {
	b, err := json.Marshal(input)
	if err != nil || string(b) == "null" {
		return "", false
	}
	return toolName + "\x00" + string(b), true
}
