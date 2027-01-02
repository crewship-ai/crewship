package automation

import (
	"context"
	"testing"

	"github.com/crewship-ai/crewship/internal/journal"
)

// A terminal the boot reconcile wrote for an old run starts no automation; the
// same failure observed live still does.
func TestObserverIgnoresTerminalsSettledAtBoot(t *testing.T) {
	enq := &recordingEnqueuer{}
	reg := NewRegistry(nil, enq, Options{})
	reg.Load([]Resolved{rule("a1", "ws_1", "pipeline.run.failed")})

	old := entry("ws_1", "pipeline.run.failed", "m_old")
	old.Payload = map[string]any{"run_id": "run_old", "status": "FAILED", "settled_by": "boot_reconcile"}
	reg.Observer([]journal.Entry{old})
	reg.Flush(context.Background())
	if n := enq.n(); n != 0 {
		t.Fatalf("a run settled at boot started %d automation runs, want 0", n)
	}

	live := entry("ws_1", "pipeline.run.failed", "m_live")
	live.Payload = map[string]any{"run_id": "run_live", "status": "FAILED"}
	reg.Observer([]journal.Entry{live})
	reg.Flush(context.Background())
	if n := enq.n(); n != 1 {
		t.Fatalf("a live failure started %d automation runs, want 1", n)
	}
}
