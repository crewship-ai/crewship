package server

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/runoutput"
	"github.com/crewship-ai/crewship/internal/work"
)

func seedHostOutput(t *testing.T, s *Server, runID string, output ...string) orchestrator.RunState {
	t.Helper()
	text := "first\nsecond"
	if len(output) > 0 {
		text = output[0]
	}
	return seedHostOutputWith(t, s, runID, text, true)
}

// seedHostOutputWith leaves the source without a terminal record when
// finished is false: the execution is still running as far as it shows.
func seedHostOutputWith(t *testing.T, s *Server, runID, text string, finished bool) orchestrator.RunState {
	t.Helper()
	if finished {
		return seedHostOutputEnded(t, s, runID, text, 0, "exited")
	}
	return seedHostOutputEnded(t, s, runID, text, 0, "")
}

// requireProtectedHostUID skips identities that may not own a protected spool.
func requireProtectedHostUID(t *testing.T) {
	t.Helper()
	if uid := os.Geteuid(); os.Getenv("CREWSHIP_HOST_CAPTURE_REQUIRE_UNPRIVILEGED") == "1" && (uid == 0 || uid == 1001 || uid == 1002) {
		t.Fatal("required capture qualification needs distinct unprivileged host UID")
	}
	if uid := os.Geteuid(); uid == 1001 || uid == 1002 {
		// SKIP-WAIVER(#3055): workload identities cannot own protected spools;
		// every guarded fixture runs in the required distinct-UID lane.
		t.Skip("protected capture requires host UID distinct from workload/sidecar; required qualification uses distinct unprivileged UID")
	}
}

// seedHostOutputEnded records the capture's own end: an empty reason leaves
// the source without a terminal record.
func seedHostOutputEnded(t *testing.T, s *Server, runID, text string, code int, reason string) orchestrator.RunState {
	t.Helper()
	requireProtectedHostUID(t)
	// A private sibling under sticky /tmp also works inside the resource
	// wrapper, whose build TMPDIR has deliberately shared ancestors.
	base := os.Getenv("CREWSHIP_HOST_CAPTURE_TEST_TMPDIR")
	if base == "" {
		base = "/tmp"
	}
	root, err := os.MkdirTemp(base, "crewship-retained-server-")
	if err != nil {
		t.Fatal(err)
	}
	createdRoot := root
	t.Cleanup(func() { _ = os.RemoveAll(createdRoot) })
	// Darwin's /tmp is a system alias. Admit the real protected directory.
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	s.orchestrator.SetHostOutputRoot(root)
	directory := filepath.Join(root, runID)
	if err := os.Mkdir(directory, 0700); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(time.Minute)
	identity, err := json.Marshal(runoutput.HostIdentity{Version: 1, ContainerID: "runtime", ExecID: "actual-exec", Deadline: deadline})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "identity.json"), identity, 0600); err != nil {
		t.Fatal(err)
	}
	store, err := runoutput.Create(filepath.Join(directory, "output"), runoutput.DefaultLimit)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Write("stdout", []byte(text)); err != nil {
		t.Fatal(err)
	}
	if reason != "" {
		if err := store.Finish(code, reason); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	run := orchestrator.RunState{ID: runID, AgentID: "retained-agent", AgentSlug: "retained", WorkspaceID: "retained-ws", ContainerID: "runtime", ExecID: "actual-exec", Status: "running", StartedAt: time.Now().UTC(), Output: &orchestrator.RunOutputState{Version: 2, Directory: filepath.Join(directory, "output"), Deadline: deadline, Adapter: "fixture-command", Secrets: &orchestrator.RunSecretProof{}}}
	raw, err := json.Marshal(run)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.state.Set(t.Context(), "agent_runs", run.ID, raw); err != nil {
		t.Fatal(err)
	}
	return run
}

func retainedWorkFixture(t *testing.T, s *Server, workspace string) (*work.Store, *work.Claimed) {
	t.Helper()
	store := work.NewStore(s.db)
	tx, err := s.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.AcceptTx(t.Context(), tx, work.AcceptRequest{WorkspaceID: workspace, AgentID: "retained-agent", Source: work.SourceWebhook, Class: work.ClassBackground}); err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	a, err := store.Claim(t.Context(), work.ClaimOptions{LeaseOwner: "departed"})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.MarkStarting(t.Context(), a.Item.ID, a.RunID, a.Generation, "agent-run:"+a.RunID); err != nil {
		t.Fatal(err)
	}
	if err := store.Transition(t.Context(), work.TransitionRequest{WorkID: a.Item.ID, RunID: a.RunID, Generation: a.Generation, To: work.StateNeedsReconciliation, Reason: "protected host capture awaiting retained result"}); err != nil {
		t.Fatal(err)
	}
	return store, a
}

func TestRetainedOutputCannotSettleForeignWork(t *testing.T) {
	s := newTestServerWithDeps(t)
	mustExec(t, s.db, `INSERT INTO workspaces(id,name,slug) VALUES('retained-ws','Recovery','retained-ws')`)
	mustExec(t, s.db, `INSERT INTO agents(id,workspace_id,name,slug,status) VALUES('retained-agent','retained-ws','Agent','retained','RUNNING')`)
	store, a := retainedWorkFixture(t, s, "foreign-workspace")
	run := seedHostOutput(t, s, a.RunID)
	if err := s.projectRetainedOutput(t.Context(), run); err == nil {
		t.Fatal("foreign work settled")
	}
	item, err := store.Get(t.Context(), a.Item.ID)
	if err != nil || item.State != work.StateNeedsReconciliation {
		t.Fatalf("foreign work changed: %+v %v", item, err)
	}
	p, _, err := store.RunProjection(t.Context(), a.RunID)
	if err != nil || p.Ready {
		t.Fatalf("foreign result staged: %+v %v", p, err)
	}
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM journal_entries WHERE trace_id=?`, a.RunID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("foreign projected rows=%d", n)
	}
}

func TestRetainedOutputZeroExitInBandFailureCannotSucceed(t *testing.T) {
	s := newTestServerWithDeps(t)
	mustExec(t, s.db, `INSERT INTO workspaces(id,name,slug) VALUES('retained-ws','Recovery','retained-ws')`)
	mustExec(t, s.db, `INSERT INTO agents(id,workspace_id,name,slug,status) VALUES('retained-agent','retained-ws','Agent','retained','RUNNING')`)
	store, a := retainedWorkFixture(t, s, "retained-ws")
	run := seedHostOutput(t, s, a.RunID, `{"type":"result","subtype":"error_during_execution","is_error":true,"result":"synthetic failure"}`+"\n")
	run.Output.Adapter = "CLAUDE_CODE"
	raw, err := json.Marshal(run)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.state.Set(t.Context(), "agent_runs", run.ID, raw); err != nil {
		t.Fatal(err)
	}
	if err := s.projectRetainedOutput(t.Context(), run); err != nil {
		t.Fatal(err)
	}
	item, err := store.Get(t.Context(), a.Item.ID)
	if err != nil || item.State != work.StateNeedsReconciliation {
		t.Fatalf("in-band failure succeeded: %+v %v", item, err)
	}
	p, _, err := store.RunProjection(t.Context(), a.RunID)
	if err != nil || !p.Ready || p.Status != "FAILED" || p.Result.Metadata["in_band_error"] != true {
		t.Fatalf("wrong result: %+v %v", p, err)
	}
}

func TestRetainedOutputReplaysAcrossAcknowledgementFailure(t *testing.T) {
	s := newTestServerWithDeps(t)
	mustExec(t, s.db, `INSERT INTO workspaces(id,name,slug) VALUES('retained-ws','Recovery','retained-ws')`)
	mustExec(t, s.db, `INSERT INTO agents(id,workspace_id,name,slug,status) VALUES('retained-agent','retained-ws','Agent','retained','RUNNING')`)
	run := seedHostOutput(t, s, "retained-replay")
	// The first line commits, then the next journal write fails. On retry,
	// only unacknowledged deterministic keys are projected.
	mustExec(t, s.db, `CREATE TRIGGER fail_retained BEFORE INSERT ON journal_entries WHEN NEW.id='retained:retained-replay:3:0' BEGIN SELECT RAISE(FAIL,'journal unavailable'); END`)
	if err := s.projectRetainedOutput(t.Context(), run); err == nil {
		t.Fatal("failed journal write acknowledged")
	}
	mustExec(t, s.db, `DROP TRIGGER fail_retained`)
	if err := s.projectRetainedOutput(t.Context(), run); err != nil {
		t.Fatal(err)
	}
	if err := s.projectRetainedOutput(t.Context(), run); err != nil {
		t.Fatal(err)
	}
	var lines, terminals int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM journal_entries WHERE trace_id=? AND entry_type='exec.output_chunk'`, run.ID).Scan(&lines); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM journal_entries WHERE trace_id=? AND entry_type='run.completed'`, run.ID).Scan(&terminals); err != nil {
		t.Fatal(err)
	}
	if lines != 2 || terminals != 1 {
		t.Fatalf("lines=%d terminals=%d", lines, terminals)
	}
}

func TestRetainedOutputRefusesForeignOwnership(t *testing.T) {
	s := newTestServerWithDeps(t)
	mustExec(t, s.db, `INSERT INTO workspaces(id,name,slug) VALUES('retained-ws','Recovery','retained-ws')`)
	mustExec(t, s.db, `INSERT INTO agents(id,workspace_id,name,slug,status) VALUES('retained-agent','retained-ws','Agent','retained','RUNNING')`)
	run := seedHostOutput(t, s, "retained-foreign")
	run.WorkspaceID = "foreign"
	if err := s.projectRetainedOutput(t.Context(), run); err == nil {
		t.Fatal("foreign output projected")
	}
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM journal_entries WHERE trace_id=?`, run.ID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("foreign rows=%d", n)
	}
}

// Source ACK loss after ordinary history pruning must not resurrect a terminal.
func TestRetainedOutputTerminalReceiptSurvivesPruningAndLostACK(t *testing.T) {
	s := newTestServerWithDeps(t)
	mustExec(t, s.db, `INSERT INTO workspaces(id,name,slug) VALUES('retained-ws','Recovery','retained-ws')`)
	mustExec(t, s.db, `INSERT INTO agents(id,workspace_id,name,slug,status) VALUES('retained-agent','retained-ws','Agent','retained','RUNNING')`)
	run := seedHostOutput(t, s, "retained-pruned")
	if err := s.projectRetainedOutput(t.Context(), run); err != nil {
		t.Fatal(err)
	}
	mustExec(t, s.db, `DELETE FROM journal_entries WHERE trace_id='retained-pruned'`)
	if err := os.Remove(filepath.Join(filepath.Dir(run.Output.Directory), "replay-ack.json")); err != nil {
		t.Fatal(err)
	}
	if err := s.projectRetainedOutput(t.Context(), run); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM journal_entries WHERE trace_id=?`, run.ID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("pruned history resurrected: %d entries", n)
	}
}

func TestRetainedOutputCannotSettleAnotherAgentWork(t *testing.T) {
	s := newTestServerWithDeps(t)
	mustExec(t, s.db, `INSERT INTO workspaces(id,name,slug) VALUES('retained-ws','Recovery','retained-ws')`)
	mustExec(t, s.db, `INSERT INTO agents(id,workspace_id,name,slug,status) VALUES('retained-agent','retained-ws','Agent','retained','RUNNING')`)
	_, a := retainedWorkFixture(t, s, "retained-ws")
	mustExec(t, s.db, `UPDATE work_items SET agent_id='other-agent' WHERE id=?`, a.Item.ID)
	run := seedHostOutput(t, s, a.RunID)
	if err := s.projectRetainedOutput(t.Context(), run); err == nil {
		t.Fatal("another agent work settled")
	}
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM journal_entries WHERE trace_id=?`, a.RunID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("foreign projected rows=%d", n)
	}
}

func TestRetainedOutputRefusesConflictingExitAfterTerminalPruning(t *testing.T) {
	s := newTestServerWithDeps(t)
	mustExec(t, s.db, `INSERT INTO workspaces(id,name,slug) VALUES('retained-ws','Recovery','retained-ws')`)
	mustExec(t, s.db, `INSERT INTO agents(id,workspace_id,name,slug,status) VALUES('retained-agent','retained-ws','Agent','retained','RUNNING')`)
	run := seedHostOutput(t, s, "retained-conflicting-exit")
	contradictory := 9
	entry := journal.RunTerminalReplay(run.ID, run.WorkspaceID, run.AgentID, run.StartedAt, journal.EntryRunCompleted, false, &contradictory, nil, nil)
	if _, _, err := s.journalWriter.EmitReplaySync(t.Context(), entry); err != nil {
		t.Fatal(err)
	}
	mustExec(t, s.db, `DELETE FROM journal_entries WHERE trace_id=?`, run.ID)
	if err := s.projectRetainedOutput(t.Context(), run); !errors.Is(err, journal.ErrReplayConflict) {
		t.Fatalf("contradictory exit acknowledged: %v", err)
	}
	raw, err := s.state.Get(t.Context(), "agent_runs", run.ID)
	if err != nil {
		t.Fatal(err)
	}
	var current orchestrator.RunState
	if err := json.Unmarshal(raw, &current); err != nil {
		t.Fatal(err)
	}
	if current.Status != "running" || current.Output.Acknowledged {
		t.Fatalf("conflicting source settled: %+v", current)
	}
}

// A routine child run reports its terminal through UpdateRun with a status and
// no exit code, so its run-terminal receipt records no exit fact. The protected
// source later shows the real exit; that is not a conflict, and the retained
// run must settle instead of retrying ErrReplayConflict every flush.
func TestRetainedOutputSettlesAfterRoutineTerminalWithoutExit(t *testing.T) {
	s := newTestServerWithDeps(t)
	mustExec(t, s.db, `INSERT INTO workspaces(id,name,slug) VALUES('retained-ws','Recovery','retained-ws')`)
	mustExec(t, s.db, `INSERT INTO agents(id,workspace_id,name,slug,status) VALUES('retained-agent','retained-ws','Agent','retained','RUNNING')`)
	run := seedHostOutput(t, s, "run_retained_routine_child")
	// Exactly what UpdateRun writes for pipeline recordChildTerminal:
	// COMPLETED, exit code nil, no captured completion time.
	entry := journal.RunTerminalReplay(run.ID, run.WorkspaceID, run.AgentID, run.StartedAt, journal.EntryRunCompleted, false, nil, nil, nil)
	if _, _, err := s.journalWriter.EmitReplaySync(t.Context(), entry); err != nil {
		t.Fatal(err)
	}
	if err := s.flushRetainedOutput(t.Context()); err != nil {
		t.Fatalf("retained run did not settle: %v", err)
	}
	raw, err := s.state.Get(t.Context(), "agent_runs", run.ID)
	if err != nil {
		t.Fatal(err)
	}
	var current orchestrator.RunState
	if err := json.Unmarshal(raw, &current); err != nil {
		t.Fatal(err)
	}
	if current.Status != "completed" || !current.Output.Acknowledged || current.Output.Unprojected != "" {
		t.Fatalf("retained run not settled: status=%s output=%+v", current.Status, current.Output)
	}
	var terminals int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM journal_entries WHERE trace_id=? AND entry_type LIKE 'run.%'`, run.ID).Scan(&terminals); err != nil {
		t.Fatal(err)
	}
	if terminals != 1 {
		t.Fatalf("terminal rows=%d, want the original one only", terminals)
	}
}

// Without an exit code in the receipt, the terminal kind is the only fact left
// to disagree with: a routine child recorded as failed must never be settled by
// a captured successful exit, and must stay pending instead.
func TestRetainedOutputRefusesKindConflictWithReceiptWithoutExit(t *testing.T) {
	s := newTestServerWithDeps(t)
	mustExec(t, s.db, `INSERT INTO workspaces(id,name,slug) VALUES('retained-ws','Recovery','retained-ws')`)
	mustExec(t, s.db, `INSERT INTO agents(id,workspace_id,name,slug,status) VALUES('retained-agent','retained-ws','Agent','retained','RUNNING')`)
	run := seedHostOutput(t, s, "run_retained_routine_failed")
	entry := journal.RunTerminalReplay(run.ID, run.WorkspaceID, run.AgentID, run.StartedAt, journal.EntryRunFailed, false, nil, nil, nil)
	if _, _, err := s.journalWriter.EmitReplaySync(t.Context(), entry); err != nil {
		t.Fatal(err)
	}
	err := s.projectRetainedOutput(t.Context(), run)
	if err == nil || !strings.Contains(err.Error(), "conflicts with durable terminal receipt") {
		t.Fatalf("failed receipt settled by a successful capture: %v", err)
	}
	raw, err := s.state.Get(t.Context(), "agent_runs", run.ID)
	if err != nil {
		t.Fatal(err)
	}
	var current orchestrator.RunState
	if err := json.Unmarshal(raw, &current); err != nil {
		t.Fatal(err)
	}
	if current.Status != "running" || current.Output.Acknowledged {
		t.Fatalf("kind-conflicting source settled: status=%s output=%+v", current.Status, current.Output)
	}
}

// A normal host chat observer may return before protected output completes.
// Only the real replay/analysis/projector path (not another caller finish)
// may consume that later exit, on the SAME attempt and generation.
func TestHostChatRetainedOutputSettlesSameAttemptAfterUnknownReturn(t *testing.T) {
	s := newTestServerWithDeps(t)
	mustExec(t, s.db, `INSERT INTO workspaces(id,name,slug) VALUES('retained-ws','Recovery','retained-ws')`)
	mustExec(t, s.db, `INSERT INTO agents(id,workspace_id,name,slug,status) VALUES('retained-agent','retained-ws','Agent','retained','RUNNING')`)
	store := work.NewStore(s.db)
	request := work.HostChatRequest{RunID: "msg_host_chat_retained", WorkspaceID: "retained-ws", AgentID: "retained-agent", ChatID: "chat", UserID: "user", TriggerMessageID: "message"}
	admitted, _, err := store.BeginHostChat(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	if err = store.HostChatPhase(t.Context(), request.RunID, "request"); err != nil {
		t.Fatal(err)
	}
	if err = store.FinishHostChat(t.Context(), request.RunID, work.HostChatResult{Status: "FAILED", Result: work.RunResult{Metadata: map[string]any{"partial": true}}}); err != nil {
		t.Fatal(err)
	}
	run := seedHostOutput(t, s, request.RunID, `{"type":"result","subtype":"success","is_error":false,"result":"late answer"}`+"\n")
	run.Output.Adapter = "CLAUDE_CODE"
	raw, err := json.Marshal(run)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.state.Set(t.Context(), "agent_runs", run.ID, raw); err != nil {
		t.Fatal(err)
	}
	foreign := run
	foreign.WorkspaceID = "foreign"
	if err = s.projectRetainedOutput(t.Context(), foreign); err == nil {
		t.Fatal("mismatched protected ownership accepted")
	}
	before, _, err := store.RunProjection(t.Context(), run.ID)
	if err != nil || before.Ready {
		t.Fatalf("unknown prematurely terminal: %+v %v", before, err)
	}
	next := request
	next.RunID = "msg_next_chat"
	next.TriggerMessageID = "next-message"
	if _, _, err = store.BeginHostChat(t.Context(), next); !errors.Is(err, work.ErrNoWork) {
		t.Fatalf("unknown custody released: %v", err)
	}
	if err = s.projectRetainedOutput(t.Context(), run); err != nil {
		t.Fatal(err)
	}
	if err = s.projectRetainedOutput(t.Context(), run); err != nil {
		t.Fatalf("duplicate protected replay: %v", err)
	}
	after, _, err := store.RunProjection(t.Context(), run.ID)
	if err != nil || !after.Ready || after.Status != "COMPLETED" || after.Result.ExitCode == nil || *after.Result.ExitCode != 0 || after.Result.CompletedAt == "" {
		t.Fatalf("actual protected completion: %+v %v", after, err)
	}
	binding, _, err := store.HostChatAttempt(t.Context(), run.ID)
	if err != nil || binding.Generation != admitted.Generation || binding.WorkID != admitted.Item.ID || binding.State != work.StateSucceeded {
		t.Fatalf("recovery changed attempt ownership: %+v %v", binding, err)
	}
	var terminals int
	if err = s.db.QueryRow(`SELECT COUNT(*) FROM journal_entries WHERE trace_id=? AND entry_type='run.completed'`, run.ID).Scan(&terminals); err != nil || terminals != 1 {
		t.Fatalf("terminal receipts=%d err=%v", terminals, err)
	}
	// Once authoritative capture is projected, a caller cannot replace its exit.
	wrong := 17
	if err = store.FinishHostChat(t.Context(), run.ID, work.HostChatResult{Status: "FAILED", ObservedExit: &wrong}); err != nil {
		t.Fatal(err)
	}
	again, _, err := store.RunProjection(t.Context(), run.ID)
	if err != nil || again.Status != after.Status || again.Result.CompletedAt != after.Result.CompletedAt || *again.Result.ExitCode != 0 {
		t.Fatalf("caller replaced protected facts: %+v %v", again, err)
	}
	if _, _, err = store.BeginHostChat(t.Context(), next); err != nil {
		t.Fatalf("actual protected successful exit kept capacity: %v", err)
	}
}

// #4820 review: after a server restart parks a host chat turn by lease
// expiry, its capture may show a forced end (cancel, output limit). The main
// process is gone, but what it started may still run in the live crew
// container; settling would free the agent and a server slot under them. A
// forced end waits for runtime absence or a stop receipt, while a process that
// exited on its own settles the turn as failed and gives the slot back.
func TestHostChatLeaseExpiredRetainedFailureSettlesOnlyConfirmedEnd(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, reason string
		code         int
		receipt      bool // the provider's whole-tree stop receipt for this execution
		settles      bool
	}{
		{"exited-nonzero", "exited", 1, false, true},
		{"cancelled-runtime-live", "execution_cancelled", 137, false, false},
		{"output-limit-runtime-live", "output_limit", 137, false, false},
		{"output-error-runtime-live", "output_error", 137, false, false},
		// #4824: the output cap and a capture error stop the execution through
		// the same provider stop as a cancellation, so its receipt settles them.
		{"cancelled-stop-receipt", "execution_cancelled", 137, true, true},
		{"output-limit-stop-receipt", "output_limit", 137, true, true},
		{"output-error-stop-receipt", "output_error", 137, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := newTestServerWithDeps(t)
			mustExec(t, s.db, `INSERT INTO workspaces(id,name,slug) VALUES('retained-ws','Recovery','retained-ws')`)
			mustExec(t, s.db, `INSERT INTO agents(id,workspace_id,name,slug,status) VALUES('retained-agent','retained-ws','Agent','retained','RUNNING')`)
			clock := time.Now().UTC()
			store := work.NewStore(s.db).WithClock(func() time.Time { return clock })
			request := work.HostChatRequest{RunID: "msg_restarted_" + tc.name, WorkspaceID: "retained-ws", AgentID: "retained-agent", ChatID: "chat", UserID: "user", TriggerMessageID: "message"}
			if _, _, err := store.BeginHostChat(t.Context(), request); err != nil {
				t.Fatal(err)
			}
			if err := store.HostChatPhase(t.Context(), request.RunID, "request"); err != nil {
				t.Fatal(err)
			}
			clock = clock.Add(work.LeaseDuration + time.Second)
			if out, err := store.RecoverExpiredLeases(t.Context()); err != nil || len(out.Reconciliation) != 1 {
				t.Fatalf("lease recovery: %+v %v", out, err)
			}
			run := seedHostOutputEnded(t, s, request.RunID, "partial\n", tc.code, tc.reason)
			if tc.receipt {
				if err := runoutput.RecordHostStopConfirmed(filepath.Dir(run.Output.Directory), "actual-exec"); err != nil {
					t.Fatal(err)
				}
			}
			err := s.projectRetainedOutput(t.Context(), run)
			binding, _, bErr := store.HostChatAttempt(t.Context(), run.ID)
			if bErr != nil {
				t.Fatal(bErr)
			}
			next := request
			next.RunID, next.TriggerMessageID = "msg_next_"+tc.name, "next-message"
			_, _, admitErr := store.BeginHostChat(t.Context(), next)
			if tc.settles {
				if err != nil || binding.State != work.StateFailed {
					t.Fatalf("%s capture left %s: %v", tc.reason, binding.State, err)
				}
				if admitErr != nil {
					t.Fatalf("settled failure still holds its agent: %v", admitErr)
				}
				return
			}
			if !errors.Is(err, orchestrator.ErrHostCaptureUnconfirmed) || binding.State != work.StateNeedsReconciliation {
				t.Fatalf("forced end with live runtime settled: state=%s err=%v", binding.State, err)
			}
			if !errors.Is(admitErr, work.ErrNoWork) {
				t.Fatalf("unconfirmed forced end released its agent: %v", admitErr)
			}
		})
	}
}
