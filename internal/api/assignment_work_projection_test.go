package api

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/dispatch"
	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/work"
	"github.com/crewship-ai/crewship/internal/ws"
)

func assignmentProjectionFixture(t *testing.T) (*AssignmentRuntime, *work.Store, *work.Claimed) {
	t.Helper()
	f := setupDelegationFixture(t)
	f.insertRootDispatch(t, "projection", f.lead, f.work1, "PENDING")
	tx, err := f.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	receipt, err := acceptAssignmentTx(t.Context(), tx, "projection")
	if err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	writer := journal.NewWriter(f.db, newTestLogger(), journal.WriterOptions{FlushSize: 1})
	t.Cleanup(func() { _ = writer.Close() })
	f.h.SetJournal(writer)
	store := work.NewStore(f.db)
	a, err := store.Claim(t.Context(), work.ClaimOptions{LeaseOwner: "test", WorkID: receipt.WorkID})
	if err != nil {
		t.Fatal(err)
	}
	return &AssignmentRuntime{h: f.h, base: &WebhookRuntime{}}, store, a
}
func TestAssignmentProjectionWaitsForAuthorityAndReplaysReceipt(t *testing.T) {
	rt, store, a := assignmentProjectionFixture(t)
	code := 0
	result := work.RunResult{ExitCode: &code, Metadata: map[string]any{"assignment_result": "---HANDOFF---\nsummary: done\nconfidence: high\noutcome: SUCCEEDED\n---END HANDOFF---"}}
	if err := store.StageRunResult(t.Context(), a.Item.ID, a.RunID, a.Generation, result); err != nil {
		t.Fatal(err)
	}
	// An observed output is not a terminal authority while the worker holds it.
	if err := rt.Flush(t.Context()); err != nil {
		t.Fatal(err)
	}
	var status string
	if err := rt.h.db.QueryRow(`SELECT status FROM assignments WHERE id='projection'`).Scan(&status); err != nil || status != "PENDING" {
		t.Fatalf("premature status=%s err=%v", status, err)
	}
	if err := store.MarkStarting(t.Context(), a.Item.ID, a.RunID, a.Generation, "agent-run:"+a.RunID); err != nil {
		t.Fatal(err)
	}
	if err := store.StartRunning(t.Context(), a.Item.ID, a.RunID, a.Generation, "agent-run:"+a.RunID); err != nil {
		t.Fatal(err)
	}
	if err := store.Transition(t.Context(), work.TransitionRequest{WorkID: a.Item.ID, RunID: a.RunID, Generation: a.Generation, To: work.StateSucceeded, Reason: "actual inspected exit"}); err != nil {
		t.Fatal(err)
	}
	// Settlement owns the historical accepted scope even if current target
	// and crew change before outbox projection. They cannot revoke an ended run.
	execOrFatal(t, rt.h.db, `UPDATE assignments SET assigned_to_id=(SELECT assigned_by_id FROM assignments WHERE id='projection') WHERE id='projection'`)
	execOrFatal(t, rt.h.db, `INSERT INTO crews(id,workspace_id,name,slug) VALUES('projection-new-crew',?,'New crew','projection-new-crew')`, a.Item.WorkspaceID)
	execOrFatal(t, rt.h.db, `UPDATE agents SET crew_id='projection-new-crew' WHERE id=?`, a.Item.AgentID)
	// Lost acknowledgement after domain+journal commit is a replay, not rerun.
	execOrFatal(t, rt.h.db, `CREATE TRIGGER lose_projection_ack BEFORE UPDATE OF work_projected_at ON assignments BEGIN SELECT RAISE(ABORT,'lost ACK'); END`)
	if err := rt.Flush(t.Context()); err == nil {
		t.Fatal("lost acknowledgement accepted")
	}
	execOrFatal(t, rt.h.db, `DROP TRIGGER lose_projection_ack`)
	execOrFatal(t, rt.h.db, `UPDATE agents SET slug=slug||'-renamed' WHERE id=?`, a.Item.AgentID)
	for range 3 {
		if err := rt.Flush(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	var n int
	if err := rt.h.db.QueryRow(`SELECT COUNT(*) FROM journal_entries WHERE id='assignment-terminal:projection'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("terminal receipts=%d err=%v", n, err)
	}
	if err := rt.h.db.QueryRow(`SELECT status FROM assignments WHERE id='projection'`).Scan(&status); err != nil || status != "COMPLETED" {
		t.Fatalf("status=%s err=%v", status, err)
	}
}
func TestAssignmentProjectionQueuedCancellationHasNoAttempt(t *testing.T) {
	f := setupDelegationFixture(t)
	f.insertRootDispatch(t, "cancel", f.lead, f.work1, "PENDING")
	tx, err := f.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = acceptAssignmentTx(t.Context(), tx, "cancel")
	if err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	w := journal.NewWriter(f.db, newTestLogger(), journal.WriterOptions{FlushSize: 1})
	t.Cleanup(func() { _ = w.Close() })
	f.h.SetJournal(w)
	execOrFatal(t, f.db, `UPDATE assignments SET cancel_requested_at=datetime('now') WHERE id='cancel'`)
	rt := &AssignmentRuntime{h: f.h}
	for range 2 {
		if err = rt.Flush(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	var status string
	var attempts int
	if err = f.db.QueryRow(`SELECT a.status,w.attempts FROM assignments a JOIN work_items w ON w.domain_id=a.id WHERE a.id='cancel'`).Scan(&status, &attempts); err != nil || status != "CANCELLED" || attempts != 0 {
		t.Fatalf("status=%s attempts=%d err=%v", status, attempts, err)
	}
}
func TestAssignmentRuntimeDoesNotInventExitStatus(t *testing.T) {
	rt, store, a := assignmentProjectionFixture(t)
	execution := &assignmentExecution{assignment: dispatch.Assignment{Item: a.Item, RunID: a.RunID, Generation: a.Generation}, launch: &webhookLaunch{store: store, workID: a.Item.ID, runID: a.RunID, generation: a.Generation}}
	ctx := context.WithValue(t.Context(), assignmentExecutionKey{}, execution)
	if !rt.h.stageAssignmentResult(ctx, "projection", a.RunID, "", "synthetic failure text", nil) {
		t.Fatal("not staged")
	}
	p, owned, err := store.RunProjection(t.Context(), a.RunID)
	if err != nil || !owned || p.Ready {
		t.Fatalf("projection=%+v owned=%v err=%v", p, owned, err)
	}
	var raw string
	if err = rt.h.db.QueryRow(`SELECT run_result_json FROM work_attempts WHERE run_id=?`, a.RunID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var result work.RunResult
	if err = json.Unmarshal([]byte(raw), &result); err != nil || result.ExitCode != nil {
		t.Fatalf("invented exit raw=%s err=%v", raw, err)
	}
	if execution.runErr == nil || errors.Is(execution.runErr, context.Canceled) {
		t.Fatalf("lost failure %v", execution.runErr)
	}
}

func TestAssignmentProjectionInboxReceiptSurvivesAckLoss(t *testing.T) {
	rt, store, a := assignmentProjectionFixture(t)
	code := 0
	result := work.RunResult{ExitCode: &code, Metadata: map[string]any{"assignment_result": "---HANDOFF---\nsummary: need a decision\nconfidence: high\noutcome: NEEDS_HUMAN\n---END HANDOFF---"}}
	if err := store.StageRunResult(t.Context(), a.Item.ID, a.RunID, a.Generation, result); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkStarting(t.Context(), a.Item.ID, a.RunID, a.Generation, "agent-run:"+a.RunID); err != nil {
		t.Fatal(err)
	}
	if err := store.StartRunning(t.Context(), a.Item.ID, a.RunID, a.Generation, "agent-run:"+a.RunID); err != nil {
		t.Fatal(err)
	}
	if err := store.Transition(t.Context(), work.TransitionRequest{WorkID: a.Item.ID, RunID: a.RunID, Generation: a.Generation, To: work.StateSucceeded, Reason: "actual exit"}); err != nil {
		t.Fatal(err)
	}
	execOrFatal(t, rt.h.db, `CREATE TRIGGER refuse_inbox BEFORE INSERT ON inbox_items BEGIN SELECT RAISE(ABORT,'inbox unavailable'); END`)
	if err := rt.Flush(t.Context()); err == nil {
		t.Fatal("inbox failure acknowledged")
	}
	var ack int
	if err := rt.h.db.QueryRow(`SELECT COUNT(*) FROM assignments WHERE id='projection' AND work_projected_at IS NOT NULL`).Scan(&ack); err != nil || ack != 0 {
		t.Fatalf("premature ACK=%d err=%v", ack, err)
	}
	execOrFatal(t, rt.h.db, `DROP TRIGGER refuse_inbox`)
	execOrFatal(t, rt.h.db, `CREATE TRIGGER lose_inbox_ack BEFORE UPDATE OF work_projected_at ON assignments BEGIN SELECT RAISE(ABORT,'lost final ACK'); END`)
	if err := rt.Flush(t.Context()); err == nil {
		t.Fatal("lost final ACK accepted")
	}
	execOrFatal(t, rt.h.db, `UPDATE inbox_items SET state='resolved',read_at=datetime('now') WHERE source_id='projection'`)
	execOrFatal(t, rt.h.db, `DROP TRIGGER lose_inbox_ack`)
	for range 2 {
		if err := rt.Flush(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	var n int
	var state string
	if err := rt.h.db.QueryRow(`SELECT COUNT(*),MIN(state) FROM inbox_items WHERE source_id='projection'`).Scan(&n, &state); err != nil || n != 1 || state != "resolved" {
		t.Fatalf("inbox n=%d state=%s err=%v", n, state, err)
	}
}

func TestAssignmentMissingTerminalAfterCreationRemainsUnclear(t *testing.T) {
	rt, store, a := assignmentProjectionFixture(t)
	assignment := dispatch.Assignment{Item: a.Item, RunID: a.RunID, Generation: a.Generation}
	launch := &webhookLaunch{store: store, workID: a.Item.ID, runID: a.RunID, generation: a.Generation}
	if err := store.MarkStarting(t.Context(), a.Item.ID, a.RunID, a.Generation, "agent-run:"+a.RunID); err != nil {
		t.Fatal(err)
	}
	if err := launch.Launch(orchestrator.RunLocation{RunID: a.RunID}); err != nil {
		t.Fatal(err)
	}
	if err := launch.RequestCreation(t.Context()); err != nil {
		t.Fatal(err)
	}
	execution := &assignmentExecution{assignment: assignment, launch: launch}
	ctx := context.WithValue(t.Context(), assignmentExecutionKey{}, execution)
	rt.h.stageAssignmentResult(ctx, "projection", a.RunID, "", "", nil)
	if execution.stageErr != nil {
		t.Fatal(execution.stageErr)
	}
	runtime := &agentWorkRuntime{WebhookRuntime: rt.base, assignment: rt}
	if got := runtime.Classify(assignment, execution.runErr); got != dispatch.OutcomeUnclear {
		t.Fatalf("requested execution without terminal evidence classified %s", got)
	}
}

// Retained recovery compares the staged completion time with the protected
// source byte for byte. Assignment staging must carry the capture's own time,
// as chat and webhook staging already do, or the run is never acknowledged.
func TestAssignmentStagesProtectedCaptureCompletionTime(t *testing.T) {
	rt, store, a := assignmentProjectionFixture(t)
	launch := &webhookLaunch{store: store, workID: a.Item.ID, runID: a.RunID, generation: a.Generation}
	execution := &assignmentExecution{assignment: dispatch.Assignment{Item: a.Item, RunID: a.RunID, Generation: a.Generation}, launch: launch}
	ctx := context.WithValue(t.Context(), assignmentExecutionKey{}, execution)
	var req orchestrator.AgentRunRequest
	bindAssignmentExitObservers(ctx, &req)
	if req.OnExecTerminal == nil || req.CapturedExit == nil {
		t.Fatal("assignment run does not observe the protected exit")
	}
	const captured = "2026-11-01T02:57:59.922634143Z"
	req.OnExecTerminal(0)
	req.CapturedExit(captured)
	if !rt.h.stageAssignmentResult(ctx, "projection", a.RunID, "done", "", nil) || execution.stageErr != nil {
		t.Fatalf("not staged: %v", execution.stageErr)
	}
	var raw string
	if err := rt.h.db.QueryRow(`SELECT run_result_json FROM work_attempts WHERE run_id=?`, a.RunID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var result work.RunResult
	if err := json.Unmarshal([]byte(raw), &result); err != nil || result.CompletedAt != captured || result.ExitCode == nil || *result.ExitCode != 0 {
		t.Fatalf("staged result=%s err=%v", raw, err)
	}
}

// Older capture records can carry a complete-looking handoff and checkpoint
// even when the process later failed or the work authority cancelled it.
func TestAssignmentProjectionRetainedAnswer(t *testing.T) {
	const answer = livenessHandoff + "\n---CHECKPOINT---\ndone: shipped\nconfidence: high\n---END CHECKPOINT---"
	for _, tc := range []struct {
		name          string
		state         work.State
		unknown, live bool
		wantOutcome   string
	}{
		{"success", work.StateSucceeded, false, false, "SUCCEEDED"},
		{"failed", work.StateFailed, false, false, "FAILED"},
		{"cancelled", work.StateCancelled, false, false, "CANCELLED"},
		{"unconfirmed", work.StateFailed, true, false, "FAILED"},
		{"live diagnostic", work.StateFailed, false, true, "FAILED"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			rt, store, a := assignmentProjectionFixture(t)
			db := rt.h.db
			mission := seedIssue(t, db, a.Item.WorkspaceID, a.Item.CrewID, a.Item.AgentID, "ENG-1", "TODO")
			session, err := resolveOrCreateIssueAgentSessionTx(ctx, db, a.Item.WorkspaceID, mission, a.Item.AgentID)
			if err != nil {
				t.Fatal(err)
			}
			execOrFatal(t, db, `UPDATE assignments SET session_id=?,mission_id=? WHERE id='projection'`, session, mission)
			code := 0
			observed := work.RunResult{ExitCode: &code, Metadata: map[string]any{"assignment_result": answer}}
			if !tc.live {
				observed.Metadata["semantic_terminal_observed"] = !tc.unknown
			}
			if tc.unknown {
				observed.Metadata["terminal_envelope_missing"] = true
			}
			const detail = "execution stopped"
			if tc.state != work.StateSucceeded {
				msg := detail
				observed.ErrorMessage = &msg
			}
			if err = store.StageRunResult(ctx, a.Item.ID, a.RunID, a.Generation, observed); err != nil {
				t.Fatal(err)
			}
			if err = store.MarkStarting(ctx, a.Item.ID, a.RunID, a.Generation, "agent-run:"+a.RunID); err != nil {
				t.Fatal(err)
			}
			if err = store.StartRunning(ctx, a.Item.ID, a.RunID, a.Generation, "agent-run:"+a.RunID); err != nil {
				t.Fatal(err)
			}
			if err = store.Transition(ctx, work.TransitionRequest{WorkID: a.Item.ID, RunID: a.RunID, Generation: a.Generation, To: tc.state, Reason: "terminal"}); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if err = rt.Flush(ctx); err != nil {
					t.Fatal(err)
				}
			}
			var result, outcome, message, stored string
			if err = db.QueryRow(`SELECT result_summary,outcome,COALESCE(error_message,''),json_extract(t.run_result_json,'$.metadata.assignment_result') FROM assignments a JOIN work_attempts t ON t.run_id=? WHERE a.id='projection'`, a.RunID).Scan(&result, &outcome, &message, &stored); err != nil {
				t.Fatal(err)
			}
			if outcome != tc.wantOutcome || stored != answer || tc.state != work.StateSucceeded && message != detail {
				t.Fatalf("outcome=%s diagnostic=%q or stored observation changed", outcome, message)
			}
			cp, ok, err := latestCheckpointFor(ctx, db, session)
			if err != nil || !ok {
				t.Fatalf("missing checkpoint receipt: %v", err)
			}
			if tc.state == work.StateSucceeded || tc.live {
				if result != answer || !cp.Parsed || cp.Done != "shipped" {
					t.Fatal("lost original result or checkpoint")
				}
			} else if result != "" || cp.Parsed || cp.Done != "" {
				t.Fatal("partial text projected as assignment result or parsed checkpoint")
			}
		})
	}
}

// A lead that could not wait has ended, so the chat is where its person reads
// the result. Work asked for in another chat keeps that chat's readers.
func TestFinishedWorkShowsItsResultInTheChatThatAskedForIt(t *testing.T) {
	for origin, shown := range map[string]bool{"": true, "here": true, "elsewhere": false} {
		t.Run("asked "+origin, func(t *testing.T) {
			rt, store, a := assignmentProjectionFixture(t)
			rt.h.hub = startedTestHub(t)
			var chat string
			if err := rt.h.db.QueryRow(`SELECT chat_id FROM assignments WHERE id='projection'`).Scan(&chat); err != nil {
				t.Fatal(err)
			}
			if origin != "" {
				from := chat
				if origin == "elsewhere" {
					from = "another-chat"
				}
				execOrFatal(t, rt.h.db, `INSERT INTO execution_origins(id,workspace_id,root_run_id,chat_id,trigger_message_id,human_authority,created_at) VALUES('asked-in',?,'root',?,'m','{}',datetime('now'))`, a.Item.WorkspaceID, from)
				execOrFatal(t, rt.h.db, `UPDATE assignments SET chat_origin_id='asked-in' WHERE id='projection'`)
			}
			channel := "session:" + chat
			observer := rt.h.hub.AddObserver(channel, "reader", 16)
			defer rt.h.hub.RemoveObserver(channel, observer)
			everybody := rt.h.hub.AddObserver("workspace:"+a.Item.WorkspaceID, "reader", 16)
			defer rt.h.hub.RemoveObserver("workspace:"+a.Item.WorkspaceID, everybody)
			// Every frame of the chat's channel goes to those who may read the chat.
			execOrFatal(t, rt.h.db, `INSERT INTO users(id,email) VALUES('chat-author','chat-author@example.com'),('chat-stranger','chat-stranger@example.com')`)
			execOrFatal(t, rt.h.db, `INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('m-author',?1,'chat-author','MEMBER'),('m-stranger',?1,'chat-stranger','MEMBER')`, a.Item.WorkspaceID)
			execOrFatal(t, rt.h.db, `UPDATE chats SET created_by='chat-author' WHERE id=?`, chat)
			for user, may := range map[string]bool{"chat-author": true, "chat-stranger": false} {
				if got, err := ws.NewDBChannelAuthorizer(rt.h.db).CanSubscribe(t.Context(), user, channel); err != nil || got != may {
					t.Errorf("%s reads the chat's events: %v, %v", user, got, err)
				}
			}
			code := 0
			locator := "agent-run:" + a.RunID
			token := "ghp_" + strings.Repeat("a1B2", 9)
			for _, err := range []error{
				store.StageRunResult(t.Context(), a.Item.ID, a.RunID, a.Generation, work.RunResult{ExitCode: &code, Metadata: map[string]any{"assignment_result": "PELICAN " + token + strings.Repeat(" é", 3000) + " END"}}),
				store.MarkStarting(t.Context(), a.Item.ID, a.RunID, a.Generation, locator),
				store.StartRunning(t.Context(), a.Item.ID, a.RunID, a.Generation, locator),
				store.Transition(t.Context(), work.TransitionRequest{WorkID: a.Item.ID, RunID: a.RunID, Generation: a.Generation, To: work.StateSucceeded, Reason: "ended"}),
				rt.Flush(t.Context()),
			} {
				if err != nil {
					t.Fatal(err)
				}
			}
			deadline := time.After(5 * time.Second)
			for {
				select {
				case raw := <-observer.Frames():
					if !strings.Contains(string(raw), "assignment_completed") {
						continue
					}
					if got := strings.Contains(string(raw), "PELICAN"); got != shown {
						t.Errorf("result shown %v, want %v: %.300s", got, shown, raw)
					}
					if text := string(raw); strings.Contains(text, token) || strings.Contains(text, " END") || strings.Contains(text, "shortened") != shown {
						t.Errorf("the result is not masked and shortened: %.300s", text)
					}
					// The workspace learns only that the work ended.
					for {
						select {
						case raw := <-everybody.Frames():
							if strings.Contains(string(raw), "PELICAN") {
								t.Errorf("the whole workspace reads the result: %.300s", raw)
							}
							continue
						case <-time.After(200 * time.Millisecond):
						}
						break
					}
					return
				case <-deadline:
					t.Fatal("the chat is not told that the work ended")
				}
			}
		})
	}
}
