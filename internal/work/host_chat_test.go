package work

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func hostChatRequest(id string) HostChatRequest {
	return HostChatRequest{RunID: id, WorkspaceID: "ws1", AgentID: "a1", CrewID: "c1", ChatID: "chat1", UserID: "user1", TriggerMessageID: "message-" + id}
}

func TestHostChatCapacityAndIdentity(t *testing.T) {
	s, db, _ := newTestStore(t)
	r := hostChatRequest("msg_one")
	c, fresh, err := s.BeginHostChat(t.Context(), r)
	if err != nil || !fresh {
		t.Fatalf("begin: %v %v", fresh, err)
	}
	again, fresh, err := s.BeginHostChat(t.Context(), r)
	if err != nil || fresh || again.Generation != c.Generation {
		t.Fatalf("idempotency: %+v %v %v", again, fresh, err)
	}
	foreign := r
	foreign.UserID = "other"
	if _, _, err = s.BeginHostChat(t.Context(), foreign); !errors.Is(err, ErrNotBound) {
		t.Fatalf("foreign binding: %v", err)
	}
	if _, _, err = s.BeginHostChat(t.Context(), hostChatRequest("msg_two")); !errors.Is(err, ErrNoWork) {
		t.Fatalf("serial capacity bypass: %v", err)
	}
	if countRows(t, db, "work_items") != 1 || countRows(t, db, "work_attempts") != 1 {
		t.Fatal("refused capacity left queued/replayable work")
	}
	if err = s.HostChatPhase(t.Context(), r.RunID, "request"); err != nil {
		t.Fatal(err)
	}
	if err = s.HostChatPhase(t.Context(), r.RunID, "request"); err == nil {
		t.Fatal("duplicate process creation permitted")
	}
	if err = s.HostChatPhase(t.Context(), r.RunID, "started"); err != nil {
		t.Fatal(err)
	}
	zero := 0
	wrong := 99
	if err = s.FinishHostChat(t.Context(), r.RunID, HostChatResult{Status: "COMPLETED", ObservedExit: &zero, Result: RunResult{ExitCode: &wrong}}); err != nil {
		t.Fatal(err)
	}
	p, owned, err := s.RunProjection(t.Context(), r.RunID)
	if err != nil || !owned || !p.Ready || p.Status != "COMPLETED" || p.Result.ExitCode == nil || *p.Result.ExitCode != 0 {
		t.Fatalf("projection: %+v %v", p, err)
	}
	if err = s.HostChatPhase(t.Context(), r.RunID, "heartbeat"); err == nil {
		t.Fatal("ended attempt can heartbeat")
	}
	if _, _, err = s.BeginHostChat(t.Context(), r); !errors.Is(err, ErrStaleGeneration) {
		t.Fatalf("ended attempt revived: %v", err)
	}
	if _, _, err = s.BeginHostChat(t.Context(), hostChatRequest("msg_two")); err != nil {
		t.Fatalf("real exit retained capacity: %v", err)
	}
}

func TestHostChatUnconfirmedExitRetainsCustody(t *testing.T) {
	s, db, _ := newTestStore(t)
	r := hostChatRequest("msg_unknown")
	initial, _, err := s.BeginHostChat(t.Context(), r)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.HostChatPhase(t.Context(), r.RunID, "request"); err != nil {
		t.Fatal(err)
	}
	displayExit := 0
	// Display exit and captured timestamp are not host-observed terminal proof.
	if err := s.FinishHostChat(t.Context(), r.RunID, HostChatResult{Status: "FAILED", Result: RunResult{CompletedAt: "2026-10-30T12:00:00Z", ExitCode: &displayExit}}); err != nil {
		t.Fatal(err)
	}
	b, _, err := s.HostChatAttempt(t.Context(), r.RunID)
	if err != nil || b.State != StateNeedsReconciliation || !b.Ended {
		t.Fatalf("custody: %+v %v", b, err)
	}
	if b.WorkID != initial.Item.ID || b.Generation != initial.Generation {
		t.Fatalf("unknown exit replaced original binding: %+v", b)
	}
	var reason string
	if err := db.QueryRowContext(t.Context(), `SELECT end_reason FROM work_attempts WHERE run_id=? AND work_id=? AND generation=?`, r.RunID, b.WorkID, b.Generation).Scan(&reason); err != nil {
		t.Fatal(err)
	}
	if reason != "protected host capture awaiting retained result" {
		t.Fatalf("recovery cutpoint changed: %q", reason)
	}
	p, _, err := s.RunProjection(t.Context(), r.RunID)
	if err != nil || p.Ready {
		t.Fatalf("unknown exit projected terminal: %+v %v", p, err)
	}
	if _, _, err = s.BeginHostChat(t.Context(), hostChatRequest("msg_next")); !errors.Is(err, ErrNoWork) {
		t.Fatalf("unknown execution released capacity: %v", err)
	}
	zero := 0
	if _, err = s.RecoverRetainedResult(t.Context(), r.RunID, RunResult{ExitCode: &zero, CompletedAt: "2026-10-30T12:00:01Z"}, true); err != nil {
		t.Fatalf("actual protected recovery: %v", err)
	}
	recovered, _, err := s.HostChatAttempt(t.Context(), r.RunID)
	if err != nil || recovered.WorkID != b.WorkID || recovered.Generation != b.Generation {
		t.Fatalf("protected recovery replaced original binding: %+v %v", recovered, err)
	}
	var attempts int
	if err := db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM work_attempts WHERE work_id=?`, b.WorkID).Scan(&attempts); err != nil || attempts != 1 {
		t.Fatalf("recovery manufactured an attempt: %d %v", attempts, err)
	}
	p, _, err = s.RunProjection(t.Context(), r.RunID)
	if err != nil || !p.Ready || p.Status != "COMPLETED" {
		t.Fatalf("actual retained exit not projected: %+v %v", p, err)
	}
	if _, _, err = s.BeginHostChat(t.Context(), hostChatRequest("msg_next")); err != nil {
		t.Fatalf("protected success failed to release custody: %v", err)
	}
}

func TestHostChatNoCreationAndGateRefusalReleaseOnlyOwnAttempt(t *testing.T) {
	for name, result := range map[string]HostChatResult{
		"never_requested":         {Status: "FAILED"},
		"gate_refused":            {Status: "FAILED", ExecRefused: true},
		"not_started":             {Status: "FAILED", NotStarted: true},
		"stopped_while_it_starts": {Status: "CANCELLED", NotStarted: true},
	} {
		t.Run(name, func(t *testing.T) {
			requested := name != "never_requested"
			s, db, _ := newTestStore(t)
			r := hostChatRequest("msg_refused")
			if _, _, err := s.BeginHostChat(t.Context(), r); err != nil {
				t.Fatal(err)
			}
			if requested {
				if err := s.HostChatPhase(t.Context(), r.RunID, "request"); err != nil {
					t.Fatal(err)
				}
			}
			if err := s.FinishHostChat(t.Context(), r.RunID, result); err != nil {
				t.Fatal(err)
			}
			p, _, err := s.RunProjection(t.Context(), r.RunID)
			if err != nil || !p.Ready || p.Status != result.Status {
				t.Fatalf("refusal: %+v %v", p, err)
			}
			var state, reason, evidence string
			if err := db.QueryRow(`SELECT w.state,a.end_reason,a.exit_evidence FROM work_items w JOIN work_attempts a ON a.work_id=w.id WHERE a.run_id=?`, r.RunID).Scan(&state, &reason, &evidence); err != nil {
				t.Fatal(err)
			}
			if state != strings.ToLower(result.Status) || SafeReason(reason) != reason || result.NotStarted && evidence != "process_not_started" {
				t.Fatalf("settled as %s, %q, %q", state, reason, evidence)
			}
			if _, _, err = s.BeginHostChat(t.Context(), hostChatRequest("msg_next")); err != nil {
				t.Fatalf("refusal retained capacity: %v", err)
			}
		})
	}
}

func TestHostChatConcurrentAdmissionsNeverOverbook(t *testing.T) {
	s, db, _ := newTestStore(t)
	start := make(chan struct{})
	results := make(chan error, 2)
	for _, id := range []string{"msg_concurrent_one", "msg_concurrent_two"} {
		go func(id string) {
			<-start
			_, _, err := s.BeginHostChat(t.Context(), hostChatRequest(id))
			results <- err
		}(id)
	}
	close(start)
	successes := 0
	for range 2 {
		err := <-results
		if err == nil {
			successes++
		} else if !errors.Is(err, ErrNoWork) {
			t.Fatalf("unexpected concurrent admission error: %v", err)
		}
	}
	if successes != 1 || countRows(t, db, "work_attempts") != 1 || countRows(t, db, "work_items") != 1 {
		t.Fatalf("concurrent admissions=%d; refused work must roll back", successes)
	}
}

func TestHostChatStaleGenerationCannotReenter(t *testing.T) {
	s, db, _ := newTestStore(t)
	r := hostChatRequest("msg_stale")
	c, _, err := s.BeginHostChat(t.Context(), r)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(`UPDATE work_items SET generation=generation+1 WHERE id=?`, c.Item.ID); err != nil {
		t.Fatal(err)
	}
	if err = s.HostChatPhase(t.Context(), r.RunID, "request"); !errors.Is(err, ErrStaleGeneration) {
		t.Fatalf("stale creation: %v", err)
	}
	zero := 0
	if err = s.FinishHostChat(t.Context(), r.RunID, HostChatResult{Status: "COMPLETED", ObservedExit: &zero}); !errors.Is(err, ErrStaleGeneration) {
		t.Fatalf("stale exit settled newer generation: %v", err)
	}
}

// A host turn parked for its protected capture used to stay in
// needs_reconciliation when the capture recovered a FAILED exit, holding the
// agent, crew, session and one of the server's execution slots forever. Stage
// accumulated one such turn per e2e iteration (an agent waiting on a human
// credential outlived the harness ask); after eight, every chat on the server
// was refused with 429. The recovered exit is the same host-observed proof
// FinishHostChat settles to failed when it sees it live, so it must settle the
// turn the same way and give the capacity back.
func TestHostChatRecoveredFailedExitReleasesCapacity(t *testing.T) {
	s, _, _ := newTestStore(t)
	limit := SerialAgentLimits().ServerTotal
	for i := 0; i < limit; i++ {
		r := hostChatRequest(fmt.Sprintf("msg_parked_%d", i))
		r.AgentID, r.CrewID, r.ChatID = fmt.Sprintf("gone-agent-%d", i), fmt.Sprintf("gone-crew-%d", i), fmt.Sprintf("gone-chat-%d", i)
		if _, _, err := s.BeginHostChat(t.Context(), r); err != nil {
			t.Fatal(err)
		}
		if err := s.HostChatPhase(t.Context(), r.RunID, "request"); err != nil {
			t.Fatal(err)
		}
		// The observer gave up before the process exit was seen.
		if err := s.FinishHostChat(t.Context(), r.RunID, HostChatResult{Status: "FAILED"}); err != nil {
			t.Fatal(err)
		}
		killed := 137
		if _, err := s.RecoverRetainedResult(t.Context(), r.RunID, RunResult{ExitCode: &killed}, false); err != nil {
			t.Fatalf("protected recovery: %v", err)
		}
		b, _, err := s.HostChatAttempt(t.Context(), r.RunID)
		if err != nil || b.State != StateFailed {
			t.Fatalf("recovered failed exit left work %s: %v", b.State, err)
		}
		p, _, err := s.RunProjection(t.Context(), r.RunID)
		if err != nil || !p.Ready || p.Status != "FAILED" || p.Result.ExitCode == nil || *p.Result.ExitCode != killed {
			t.Fatalf("projection: %+v %v", p, err)
		}
	}
	fresh := hostChatRequest("msg_fresh")
	fresh.AgentID, fresh.CrewID, fresh.ChatID = "new-agent", "new-crew", "new-chat"
	if _, _, err := s.BeginHostChat(t.Context(), fresh); err != nil {
		t.Fatalf("settled failures still hold server capacity: %v", err)
	}
	same := hostChatRequest("msg_same_agent")
	same.AgentID, same.CrewID = "gone-agent-0", "gone-crew-0"
	if _, _, err := s.BeginHostChat(t.Context(), same); err != nil {
		t.Fatalf("settled failure still holds its agent: %v", err)
	}
}

// #4820: a server restart mid-turn lets RecoverExpiredLeases park the host chat
// turn with "lease expired in runtime phase …". RecoverRetainedResult accepted
// that park but settled a FAILED capture only for the protected-capture park
// reason, so after every deploy-time restart a failed turn kept its agent, crew,
// session and a server slot. The proof is the same either way: CaptureHost only
// delivers the capture after the exec is gone. Background work keeps its fence
// (TestRetainedResultRecoveryKeepsAttemptAuthority).
func TestHostChatLeaseExpiredFailedExitReleasesCapacity(t *testing.T) {
	s, _, clock := newTestStore(t)
	limit := SerialAgentLimits().ServerTotal
	var parked []string
	for i := 0; i < limit; i++ {
		r := hostChatRequest(fmt.Sprintf("msg_restarted_%d", i))
		r.AgentID, r.CrewID, r.ChatID = fmt.Sprintf("agent-%d", i), fmt.Sprintf("crew-%d", i), fmt.Sprintf("chat-%d", i)
		if _, _, err := s.BeginHostChat(t.Context(), r); err != nil {
			t.Fatal(err)
		}
		if err := s.HostChatPhase(t.Context(), r.RunID, "request"); err != nil {
			t.Fatal(err)
		}
		parked = append(parked, r.RunID)
	}
	// The server restarted mid-turn; nobody renewed the leases.
	clock.Advance(LeaseDuration + time.Second)
	out, err := s.RecoverExpiredLeases(t.Context())
	if err != nil || len(out.Reconciliation) != limit {
		t.Fatalf("lease recovery: %+v %v", out, err)
	}
	for _, runID := range parked {
		b, _, err := s.HostChatAttempt(t.Context(), runID)
		if err != nil || b.State != StateNeedsReconciliation {
			t.Fatalf("expired turn %s: %v", b.State, err)
		}
		killed := 137
		if _, err := s.RecoverRetainedResult(t.Context(), runID, RunResult{ExitCode: &killed}, false); err != nil {
			t.Fatalf("protected recovery: %v", err)
		}
		b, _, err = s.HostChatAttempt(t.Context(), runID)
		if err != nil || b.State != StateFailed {
			t.Fatalf("recovered failed exit after lease expiry left work %s: %v", b.State, err)
		}
		p, _, err := s.RunProjection(t.Context(), runID)
		if err != nil || !p.Ready || p.Status != "FAILED" || p.Result.ExitCode == nil || *p.Result.ExitCode != killed {
			t.Fatalf("projection: %+v %v", p, err)
		}
	}
	fresh := hostChatRequest("msg_after_restart")
	fresh.AgentID, fresh.CrewID, fresh.ChatID = "new-agent", "new-crew", "new-chat"
	if _, _, err := s.BeginHostChat(t.Context(), fresh); err != nil {
		t.Fatalf("settled failures still hold server capacity: %v", err)
	}
}

func TestAgentInboxDisabledHostChatDoesNotReadFlagOrSourceTables(t *testing.T) {
	store, db, _ := newTestStore(t)
	if _, err := db.Exec("DROP TABLE feature_flag_overrides; DROP TABLE feature_flags; DROP TABLE agent_inbox_run_sources"); err != nil {
		t.Fatal(err)
	}
	if _, fresh, err := store.BeginHostChat(t.Context(), hostChatRequest("inbox-off")); err != nil || !fresh {
		t.Fatalf("ordinary host chat depended on inbox state: fresh=%v err=%v", fresh, err)
	}
}

func TestPreparationRecoveryDuringCreateRun(t *testing.T) {
	for _, tc := range []struct {
		name                        string
		requested, expired, started bool
	}{
		{"reserved", false, false, false}, {"expired reservation", false, true, false}, {"exec requested", true, false, true}, {"journaled before exec", false, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, db, clock := newTestStore(t)
			ctx := t.Context()
			first := hostChatRequest("interrupted")
			if _, _, err := s.BeginHostChat(ctx, first); err != nil {
				t.Fatal(err)
			}
			if tc.started {
				if _, err := db.Exec(`INSERT INTO workspaces(id,name,slug) VALUES('ws1','Test','test');
                  INSERT INTO agents(id,workspace_id,name,slug) VALUES('a1','ws1','Agent','agent')`); err != nil {
					t.Fatal(err)
				}
				_, err := db.Exec(`INSERT INTO journal_entries(id,workspace_id,agent_id,ts,entry_type,severity,actor_type,summary,payload,refs,trace_id,priority) VALUES('start',?,?,strftime('%Y-%m-%dT%H:%M:%fZ','now'),'run.started','info','sidecar','started','{}','{}',?,'normal')`, first.WorkspaceID, first.AgentID, first.RunID)
				if err != nil {
					t.Fatal(err)
				}
			}
			if tc.requested {
				if err := s.HostChatPhase(ctx, first.RunID, "request"); err != nil {
					t.Fatal(err)
				}
			}
			if tc.expired {
				clock.Advance(LeaseDuration + time.Second)
				if _, err := s.RecoverExpiredLeases(ctx); err != nil {
					t.Fatal(err)
				}
			}
			for i := 0; i < 2; i++ {
				admitted, err := s.RecoverPreparingChat(ctx, first.RunID, first.ChatID, first.AgentID)
				if err != nil || admitted != tc.requested {
					t.Fatalf("custody %v: %v", admitted, err)
				}
			}
			if tc.started && !tc.requested {
				projection, owned, err := s.RunProjection(ctx, first.RunID)
				if err != nil || !owned || !projection.Ready || projection.Status != "FAILED" {
					t.Fatalf("projection: %+v, %v", projection, err)
				}
			}
			_, _, err := s.BeginHostChat(ctx, hostChatRequest("next"))
			if tc.requested && !errors.Is(err, ErrNoWork) || !tc.requested && err != nil {
				t.Fatalf("next admission: %v", err)
			}
		})
	}
}

func TestOmittedLimitsSerializeHostChatAndBackground(t *testing.T) {
	for _, first := range []string{"chat", "background"} {
		t.Run(first, func(t *testing.T) {
			s, db, _ := newTestStore(t)
			ctx := t.Context()
			req := hostChatRequest("serial-chat")
			bg := accept(t, s, db, backgroundReq(req.AgentID))
			claim := func() error {
				_, err := s.Claim(ctx, ClaimOptions{LeaseOwner: "worker", WorkID: bg.WorkID})
				return err
			}
			begin := func() error {
				_, _, err := s.BeginHostChat(ctx, req)
				return err
			}
			start, other := begin, claim
			if first == "background" {
				start, other = claim, begin
			}
			if err := start(); err != nil {
				t.Fatal(err)
			}
			if err := other(); !errors.Is(err, ErrNoWork) {
				t.Fatalf("second admission = %v, want ErrNoWork", err)
			}
			if got := countRows(t, db, "work_attempts"); got != 1 {
				t.Fatalf("got %d attempts, want one", got)
			}
		})
	}
}
