package orchestrator

import (
	"testing"
	"time"
)

// A run without the host capture told nobody when it ended, so its history
// ended at its start and it read as having taken no time.
func TestRunWithoutHostCaptureReportsItsEnd(t *testing.T) {
	for _, exit := range []int{0, 1} {
		o := New(covNewRunContainer(covRunOpts{stream: "{}\n", agentExit: exit}), newMemState(), covQuietLogger())
		req := covRunReq()
		var ends []string
		req.ObservedEnd = func(at string) { ends = append(ends, at) }
		before := time.Now()
		_ = o.RunAgent(t.Context(), req, nil)
		if len(ends) != 1 {
			t.Fatalf("exit %d: reported ends %v, want one", exit, ends)
		}
		if at, err := time.Parse(time.RFC3339Nano, ends[0]); err != nil || at.Before(before.Truncate(time.Microsecond)) || at.After(time.Now()) {
			t.Fatalf("exit %d: end %q %v", exit, ends[0], err)
		}
	}
}
