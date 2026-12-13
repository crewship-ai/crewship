package api

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/memory"
)

// seedJournalRun records a run the way POST /internal/runs (routine step,
// actor sidecar, host_admitted from the token) or the assignment runner
// (actor orchestrator) does: a run.started under trace_id = runID and no work
// ledger attempt at all.
func (f *memMutFixture) seedJournalRun(runID, agentID, actorType string, hostAdmitted bool) {
	f.t.Helper()
	payload := `{"trigger_type":"ROUTINE","host_admitted":false}`
	if hostAdmitted {
		payload = `{"trigger_type":"ROUTINE","host_admitted":true}`
	}
	execOrFatal(f.t, f.db, `INSERT INTO journal_entries (id, workspace_id, crew_id, agent_id, ts, entry_type, actor_type, summary, payload, trace_id)
		VALUES (?, ?, ?, ?, '2026-12-11T00:00:00.000Z', 'run.started', ?, 'run started', ?, ?)`,
		"run-start:"+runID, memMutWS, memMutCrew, agentID, actorType, payload, runID)
}

func (f *memMutFixture) endJournalRun(runID, agentID, entryType string) {
	f.t.Helper()
	execOrFatal(f.t, f.db, `INSERT INTO journal_entries (id, workspace_id, crew_id, agent_id, ts, entry_type, actor_type, summary, trace_id)
		VALUES (?, ?, ?, ?, '2026-12-11T00:01:00.000Z', ?, 'orchestrator', 'run ended', ?)`,
		"run-end:"+runID, memMutWS, memMutCrew, agentID, entryType, runID)
}

// TestInternalMemoryMutation_RoutineStepRunWritesUnderTheGuaranteedProfile is
// audit risk 5: a routine step is admitted through POST /internal/runs with
// no work-ledger attempt, and its memory.write used to fail with 403 "not in
// the work ledger". Its authority is its durable run record instead.
func TestInternalMemoryMutation_RoutineStepRunWritesUnderTheGuaranteedProfile(t *testing.T) {
	f := newMemMutFixture(t)
	f.seedJournalRun("run-routine", memMutAgent, "sidecar", true)

	status, out, raw := f.post(f.crewToken(), memMutSlug,
		memMutBody(map[string]any{"operation_id": "op-routine", "run_id": "run-routine", "generation": nil, "content": "learned\n"}))
	if status != http.StatusOK {
		t.Fatalf("routine step write: status = %d, want 200: %s", status, raw)
	}
	if out["profile"] != string(memory.ProfileGuaranteed) || out["ledger_recorded"] != true {
		t.Fatalf("response = %v, want a guaranteed, ledger-recorded write", out)
	}
	if got := f.onDisk("AGENT.md"); got != "learned\n" {
		t.Fatalf("file = %q", got)
	}
	var runID string
	var generation int64
	if err := f.db.QueryRow(`SELECT run_id, generation FROM memory_mutations WHERE operation_id = 'op-routine'`).Scan(&runID, &generation); err != nil {
		t.Fatal(err)
	}
	if runID != "run-routine" || generation != 0 {
		t.Fatalf("provenance = (%q, %d), want the routine run at generation 0", runID, generation)
	}
}

// TestInternalMemoryMutation_LegacyAssignmentRunWrites: a legacy assignment
// run (generated run id, run.started written by the orchestrator) writes too.
func TestInternalMemoryMutation_LegacyAssignmentRunWrites(t *testing.T) {
	f := newMemMutFixture(t)
	f.seedJournalRun("run-assignment", memMutAgent, "orchestrator", false)

	status, _, raw := f.post(f.crewToken(), memMutSlug,
		memMutBody(map[string]any{"operation_id": "op-assign", "run_id": "run-assignment", "generation": nil, "content": "from the assignment\n"}))
	if status != http.StatusOK {
		t.Fatalf("legacy assignment write: status = %d, want 200: %s", status, raw)
	}
	if got := f.onDisk("AGENT.md"); got != "from the assignment\n" {
		t.Fatalf("file = %q", got)
	}
}

// TestInternalMemoryMutation_NonLedgerRunRefusals pins what the run record
// does NOT authorize.
func TestInternalMemoryMutation_NonLedgerRunRefusals(t *testing.T) {
	f := newMemMutFixture(t)
	f.mustPost(memMutBody(nil))

	f.seedJournalRun("run-finished", memMutAgent, "sidecar", true)
	f.endJournalRun("run-finished", memMutAgent, "run.completed")
	f.seedJournalRun("run-orphaned", memMutAgent, "sidecar", true)
	f.endJournalRun("run-orphaned", memMutAgent, "run.recovered_stop")
	// A crew token can record a run start of its own; that is not authority.
	f.seedJournalRun("run-self-admitted", memMutAgent, "sidecar", false)
	f.seedJournalRun("run-sibling", "agent-memmut-beta", "sidecar", true)
	f.seedJournalRun("run-routine", memMutAgent, "sidecar", true)

	for _, tc := range []struct {
		name string
		body map[string]any
	}{
		{"a run that never started", memMutBody(map[string]any{"operation_id": "op-a", "run_id": "run-unknown", "generation": nil})},
		{"a run that already ended", memMutBody(map[string]any{"operation_id": "op-b", "run_id": "run-finished", "generation": nil})},
		{"a run recovery stopped", memMutBody(map[string]any{"operation_id": "op-c", "run_id": "run-orphaned", "generation": nil})},
		{"a run the container admitted itself", memMutBody(map[string]any{"operation_id": "op-d", "run_id": "run-self-admitted", "generation": nil})},
		{"a sibling agent's run", memMutBody(map[string]any{"operation_id": "op-e", "run_id": "run-sibling", "generation": nil})},
		{"a non-ledger run declaring a generation", memMutBody(map[string]any{"operation_id": "op-f", "run_id": "run-routine", "generation": 2})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, _, raw := f.post(f.crewToken(), memMutSlug, tc.body)
			if status != http.StatusForbidden {
				t.Fatalf("status = %d, want 403: %s", status, raw)
			}
			if got := f.onDisk("AGENT.md"); got != "one\n" {
				t.Errorf("a refused run still wrote: %q", got)
			}
		})
	}
}

// TestAuthorizeRun_LeaseBoundaryWithAnInjectedClock makes the INV-6 lease
// check deterministic: valid while more than the publication margin is left
// before lease_expires_at, refused from the margin on (and after expiry).
func TestAuthorizeRun_LeaseBoundaryWithAnInjectedClock(t *testing.T) {
	f := newMemMutFixture(t)
	expires := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	execOrFatal(t, f.db, `UPDATE work_attempts SET lease_expires_at = ? WHERE run_id = ?`,
		expires.Format(time.RFC3339Nano), memMutRun)

	h := NewMemoryMutationHandler(f.db, f.storage, f.blobs, newTestLogger(), memMutMaster)
	authorize := h.authorizeRun(memMutWS, memMutAgent, memMutRun, 3)

	margin := memory.DefaultPublicationLeaseMargin
	h.now = func() time.Time { return expires.Add(-margin - time.Nanosecond) }
	if err := authorize(context.Background()); err != nil {
		t.Fatalf("one nanosecond outside the margin: %v", err)
	}
	h.now = func() time.Time { return expires.Add(-margin) }
	if err := authorize(context.Background()); !errors.Is(err, errMemoryRunNotCurrent) {
		t.Fatalf("at the margin: %v, want errMemoryRunNotCurrent", err)
	}
	h.now = func() time.Time { return expires.Add(-time.Nanosecond) }
	if err := authorize(context.Background()); !errors.Is(err, errMemoryRunNotCurrent) {
		t.Fatalf("inside the margin, before expiry: %v, want errMemoryRunNotCurrent", err)
	}
	h.now = func() time.Time { return expires }
	if err := authorize(context.Background()); !errors.Is(err, errMemoryRunNotCurrent) {
		t.Fatalf("at expiry: %v, want errMemoryRunNotCurrent", err)
	}
	if err := authorize(context.Background()); errors.Is(err, memory.ErrAuthorityUnavailable) {
		t.Fatalf("an expired lease is a verdict, not a transient failure: %v", err)
	}
}

// TestAuthorizeRun_ReadFailureIsRetryableNotARefusal: a ledger read that fails
// must reach Mutate as ErrAuthorityUnavailable so the intent is not settled
// as conflicted.
func TestAuthorizeRun_ReadFailureIsRetryableNotARefusal(t *testing.T) {
	f := newMemMutFixture(t)
	h := NewMemoryMutationHandler(f.db, f.storage, f.blobs, newTestLogger(), memMutMaster)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := h.authorizeRun(memMutWS, memMutAgent, memMutRun, 3)(ctx)
	if !errors.Is(err, memory.ErrAuthorityUnavailable) || errors.Is(err, errMemoryRunNotCurrent) {
		t.Fatalf("cancelled read = %v, want ErrAuthorityUnavailable and no refusal", err)
	}
}

// TestMemoryRecoveryAuthority_RechecksTheRecordedRun is the API half of
// recovery fencing: the authority boot recovery uses refuses an intent whose
// run has ended, accepts one whose run is live under the recorded generation,
// and does not fence an intent no agent run wrote.
func TestMemoryRecoveryAuthority_RechecksTheRecordedRun(t *testing.T) {
	f := newMemMutFixture(t)
	f.seedLiveRun("run-ended", memMutAgent, 1, "running")
	execOrFatal(t, f.db, `UPDATE work_attempts SET ended_at = '2026-12-11T00:00:00Z' WHERE run_id = 'run-ended'`)
	f.seedJournalRun("run-routine", memMutAgent, "sidecar", true)
	authority := MemoryRecoveryAuthority(f.db)
	ctx := context.Background()

	intent := func(run string, gen int64) memory.IntentAuthority {
		return memory.IntentAuthority{WorkspaceID: memMutWS, ActorType: "agent", ActorID: memMutAgent, RunID: run, Generation: gen}
	}
	if err := authority(ctx, intent(memMutRun, 3)); err != nil {
		t.Fatalf("live ledger run: %v", err)
	}
	if err := authority(ctx, intent(memMutRun, 2)); !errors.Is(err, errMemoryRunNotCurrent) {
		t.Fatalf("superseded generation: %v", err)
	}
	if err := authority(ctx, intent("run-ended", 1)); !errors.Is(err, errMemoryRunNotCurrent) {
		t.Fatalf("ended attempt: %v", err)
	}
	if err := authority(ctx, intent("run-routine", 0)); err != nil {
		t.Fatalf("live routine run: %v", err)
	}
	f.endJournalRun("run-routine", memMutAgent, "run.completed")
	if err := authority(ctx, intent("run-routine", 0)); !errors.Is(err, errMemoryRunNotCurrent) {
		t.Fatalf("finished routine run: %v", err)
	}
	if err := authority(ctx, memory.IntentAuthority{WorkspaceID: memMutWS, ActorType: "user", ActorID: "u1"}); err != nil {
		t.Fatalf("a person's entry is not fenced by a run: %v", err)
	}
}
