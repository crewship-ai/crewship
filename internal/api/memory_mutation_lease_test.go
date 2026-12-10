package api

import (
	"net/http"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/tsformat"
)

// TestInternalMemoryMutation_AuthorizeRefusesAnExpiredLease is INV-6 / T-F07:
// the generation alone is not the attempt's authority. An attempt whose lease
// has expired has not been ended or re-claimed yet, so every generation check
// still passes, but it may no longer publish memory. A lease that is still
// valid, even one about to expire, publishes normally.
func TestInternalMemoryMutation_AuthorizeRefusesAnExpiredLease(t *testing.T) {
	f := newMemMutFixture(t)
	f.mustPost(memMutBody(nil))

	f.seedLiveRun("run-expired", memMutAgent, 1, "running")
	execOrFatal(t, f.db, `UPDATE work_attempts SET lease_expires_at = ? WHERE run_id = 'run-expired'`,
		tsformat.Format(time.Now().Add(-time.Second)))
	status, _, raw := f.post(f.crewToken(), memMutSlug,
		memMutBody(map[string]any{"operation_id": "op-expired", "run_id": "run-expired", "generation": 1, "content": "late\n"}))
	if status != http.StatusForbidden {
		t.Fatalf("expired lease: status = %d, want 403: %s", status, raw)
	}
	if got := f.onDisk("AGENT.md"); got != "one\n" {
		t.Fatalf("an attempt with an expired lease still wrote: %q", got)
	}

	f.seedLiveRun("run-near", memMutAgent, 1, "running")
	execOrFatal(t, f.db, `UPDATE work_attempts SET lease_expires_at = ? WHERE run_id = 'run-near'`,
		tsformat.Format(time.Now().Add(30*time.Second)))
	status, _, raw = f.post(f.crewToken(), memMutSlug,
		memMutBody(map[string]any{"operation_id": "op-near", "run_id": "run-near", "generation": 1, "content": "in time\n"}))
	if status != http.StatusOK {
		t.Fatalf("valid lease just before expiry: status = %d, want 200: %s", status, raw)
	}
	if got := f.onDisk("AGENT.md"); got != "one\nin time\n" {
		t.Fatalf("file = %q", got)
	}
}
