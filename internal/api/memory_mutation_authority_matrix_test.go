package api

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/memory"
)

// Every way a ledger attempt can lose its authority is a verdict
// (errMemoryRunNotCurrent), never a retryable ErrAuthorityUnavailable, and the
// clock is the only thing that moves a valid lease across its boundary.
func TestAuthorizeRun_LedgerVerdictMatrix(t *testing.T) {
	f := newMemMutFixture(t)
	expires := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	h := NewMemoryMutationHandler(f.db, f.storage, f.blobs, newTestLogger(), memMutMaster)
	margin := memory.DefaultPublicationLeaseMargin
	h.now = func() time.Time { return expires.Add(-margin - time.Millisecond) }
	ctx := context.Background()

	seed := func(run string, gen int64, state, lease string) {
		f.seedLiveRun(run, memMutAgent, gen, state)
		execOrFatal(t, f.db, `UPDATE work_attempts SET lease_expires_at = ? WHERE run_id = ?`, lease, run)
	}
	valid := expires.Format(time.RFC3339Nano)
	seed("run-ok", 1, "running", valid)
	seed("run-waiting", 1, "waiting", valid)
	seed("run-starting", 1, "starting", valid)
	seed("run-garbage-lease", 1, "running", "not a time")
	seed("run-empty-lease", 1, "running", "")
	seed("run-queued", 1, "queued", valid)
	seed("run-done", 1, "succeeded", valid)
	seed("run-stale-attempt", 2, "running", valid)
	execOrFatal(t, f.db, `UPDATE work_attempts SET generation = 1 WHERE run_id = 'run-stale-attempt'`)
	seed("run-ended", 1, "running", valid)
	execOrFatal(t, f.db, `UPDATE work_attempts SET ended_at = '2026-12-11T11:00:00Z' WHERE run_id = 'run-ended'`)
	f.seedLiveRun("run-beta", "agent-memmut-beta", 1, "running")

	for _, c := range []struct {
		name, ws, agent, run string
		gen                  int64
		ok                   bool
	}{
		{"live running", memMutWS, memMutAgent, "run-ok", 1, true},
		{"live waiting", memMutWS, memMutAgent, "run-waiting", 1, true},
		{"live starting", memMutWS, memMutAgent, "run-starting", 1, true},
		{"declared a generation the item does not carry", memMutWS, memMutAgent, "run-ok", 2, false},
		{"unreadable lease", memMutWS, memMutAgent, "run-garbage-lease", 1, false},
		{"empty lease", memMutWS, memMutAgent, "run-empty-lease", 1, false},
		{"item back in the queue", memMutWS, memMutAgent, "run-queued", 1, false},
		{"item finished", memMutWS, memMutAgent, "run-done", 1, false},
		{"attempt behind the item", memMutWS, memMutAgent, "run-stale-attempt", 2, false},
		{"attempt ended", memMutWS, memMutAgent, "run-ended", 1, false},
		{"another agent's attempt", memMutWS, memMutAgent, "run-beta", 1, false},
		{"another workspace", "ws-elsewhere", memMutAgent, "run-ok", 1, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			err := h.authorizeRun(c.ws, c.agent, c.run, c.gen)(ctx)
			if c.ok {
				if err != nil {
					t.Fatalf("authorize: %v", err)
				}
				return
			}
			if !errors.Is(err, errMemoryRunNotCurrent) || errors.Is(err, memory.ErrAuthorityUnavailable) {
				t.Fatalf("err = %v, want a definitive errMemoryRunNotCurrent", err)
			}
		})
	}

	// Walk the clock across the boundary of the one valid lease. The boundary
	// is the publication margin before lease_expires_at, not the expiry.
	authorize := h.authorizeRun(memMutWS, memMutAgent, "run-ok", 1)
	for _, step := range []struct {
		at time.Time
		ok bool
	}{
		{expires.Add(-time.Hour), true},
		{expires.Add(-margin - time.Nanosecond), true},
		{expires.Add(-margin), false},
		{expires.Add(-time.Nanosecond), false},
		{expires, false},
		{expires.Add(time.Nanosecond), false},
		{expires.Add(time.Hour), false},
	} {
		h.now = func() time.Time { return step.at }
		if err := authorize(ctx); (err == nil) != step.ok {
			t.Errorf("at %s: err = %v, want ok=%v", step.at.Format(time.RFC3339Nano), err, step.ok)
		}
	}
	// A lease written in another zone is the same instant.
	execOrFatal(t, f.db, `UPDATE work_attempts SET lease_expires_at = ? WHERE run_id = 'run-ok'`,
		expires.In(time.FixedZone("CET", 3600)).Format(time.RFC3339Nano))
	h.now = func() time.Time { return expires.Add(-margin - time.Nanosecond) }
	if err := authorize(ctx); err != nil {
		t.Fatalf("zoned lease just outside the margin: %v", err)
	}
	h.now = func() time.Time { return expires.Add(-margin) }
	if err := authorize(ctx); !errors.Is(err, errMemoryRunNotCurrent) {
		t.Fatalf("zoned lease at the margin: %v", err)
	}
}

// recoveryAuthority leaves intents no agent run wrote alone, whatever they
// carry, and checks an agent run's intent under its recorded generation.
func TestRecoveryAuthority_OnlyAgentRunsAreFenced(t *testing.T) {
	f := newMemMutFixture(t)
	authority := MemoryRecoveryAuthority(f.db)
	ctx := context.Background()
	for _, in := range []memory.IntentAuthority{
		{WorkspaceID: memMutWS, ActorType: "agent", ActorID: memMutAgent},
		{WorkspaceID: memMutWS, ActorType: "consolidator", ActorID: "consolidator", RunID: "run-unknown", Generation: 9},
		{WorkspaceID: memMutWS, ActorType: "user", ActorID: "u1", RunID: "run-unknown"},
	} {
		if err := authority(ctx, in); err != nil {
			t.Errorf("%+v: %v, want not fenced", in, err)
		}
	}
	if err := authority(ctx, memory.IntentAuthority{WorkspaceID: memMutWS, ActorType: "agent", ActorID: memMutAgent, RunID: "run-unknown"}); !errors.Is(err, errMemoryRunNotCurrent) {
		t.Fatalf("an unknown agent run: %v, want a verdict", err)
	}
	if err := authority(ctx, memory.IntentAuthority{WorkspaceID: memMutWS, ActorType: "agent", ActorID: "agent-memmut-beta", RunID: memMutRun, Generation: 3}); !errors.Is(err, errMemoryRunNotCurrent) {
		t.Fatalf("an intent recorded for another agent: %v, want a verdict", err)
	}
}
