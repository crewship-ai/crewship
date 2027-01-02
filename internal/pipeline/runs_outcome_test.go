package pipeline

// Tests for the §9.6 outcome contract on pipeline_runs (work package B6,
// #2349) — the routine-run twin of internal/api/assignments_run_outcome_test.go.
// Same three accept clauses: NO_CHANGE creates no inbox item, NEEDS_HUMAN
// creates exactly one with a valid action contract, and a run ending
// without an outcome is FAILED with the stated reason.

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/inbox"
	"github.com/crewship-ai/crewship/internal/orchestrator"
)

// A routine that DID contain an agent (HasOutcomeCapableStep) and still
// reported nothing keeps the strict §9.6 default — that is a real missing
// hand-off. The agentless counterpart, where nobody could have reported
// one, is TestMarkTerminal_AgentlessRunWithNoOutcome_IsSucceeded below.
func TestMarkTerminal_NoOutcomeReported_DefaultsToFailedWithReason(t *testing.T) {
	store, db := openRunsTestDB(t)
	defer db.Close()
	ctx := context.Background()
	if err := store.Insert(ctx, &RunRecord{ID: "run_no_outcome", WorkspaceID: "ws_runs", PipelineID: "pln_a", PipelineSlug: "demo"}); err != nil {
		t.Fatalf("insert: %v", err)
	}

	if err := store.MarkTerminal(ctx, MarkTerminalInput{
		RunID:                 "run_no_outcome",
		Status:                RunStatusCompleted,
		Output:                "everything ran fine, nothing special to report",
		HasOutcomeCapableStep: true,
	}); err != nil {
		t.Fatalf("MarkTerminal: %v", err)
	}

	got, err := store.Get(ctx, "run_no_outcome")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Status != RunStatusCompleted {
		t.Errorf("status = %q, want completed (unaffected by outcome defaulting)", got.Status)
	}
	if got.Outcome != orchestrator.OutcomeFailed {
		t.Errorf("outcome = %q, want %q", got.Outcome, orchestrator.OutcomeFailed)
	}
	if got.ErrorMessage != orchestrator.ReasonNoOutcomeReported {
		t.Errorf("error_message = %q, want the stated reason %q", got.ErrorMessage, orchestrator.ReasonNoOutcomeReported)
	}
}

func TestMarkTerminal_RealFailure_KeepsOwnErrorMessage(t *testing.T) {
	store, db := openRunsTestDB(t)
	defer db.Close()
	ctx := context.Background()
	if err := store.Insert(ctx, &RunRecord{ID: "run_real_fail", WorkspaceID: "ws_runs", PipelineID: "pln_a", PipelineSlug: "demo"}); err != nil {
		t.Fatalf("insert: %v", err)
	}
	if err := store.MarkTerminal(ctx, MarkTerminalInput{
		RunID:        "run_real_fail",
		Status:       RunStatusFailed,
		ErrorMessage: "step \"deploy\" exited 1",
	}); err != nil {
		t.Fatalf("MarkTerminal: %v", err)
	}
	got, err := store.Get(ctx, "run_real_fail")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Outcome != orchestrator.OutcomeFailed {
		t.Errorf("outcome = %q, want %q", got.Outcome, orchestrator.OutcomeFailed)
	}
	if got.ErrorMessage != `step "deploy" exited 1` {
		t.Errorf("error_message = %q, must keep the REAL failure reason", got.ErrorMessage)
	}
}

func TestMarkTerminal_CancelledStatus_OutcomeCancelled(t *testing.T) {
	store, db := openRunsTestDB(t)
	defer db.Close()
	ctx := context.Background()
	if err := store.Insert(ctx, &RunRecord{ID: "run_cancel", WorkspaceID: "ws_runs", PipelineID: "pln_a", PipelineSlug: "demo"}); err != nil {
		t.Fatalf("insert: %v", err)
	}
	if err := store.MarkTerminal(ctx, MarkTerminalInput{RunID: "run_cancel", Status: RunStatusCancelled}); err != nil {
		t.Fatalf("MarkTerminal: %v", err)
	}
	got, err := store.Get(ctx, "run_cancel")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Outcome != orchestrator.OutcomeCancelled {
		t.Errorf("outcome = %q, want %q", got.Outcome, orchestrator.OutcomeCancelled)
	}
}

func TestMarkTerminal_DryRun_OutcomeNoChange(t *testing.T) {
	store, db := openRunsTestDB(t)
	defer db.Close()
	ctx := context.Background()
	if err := store.Insert(ctx, &RunRecord{ID: "run_dry", WorkspaceID: "ws_runs", PipelineID: "pln_a", PipelineSlug: "demo", Mode: ModeDryRun}); err != nil {
		t.Fatalf("insert: %v", err)
	}
	if err := store.MarkTerminal(ctx, MarkTerminalInput{RunID: "run_dry", Status: RunStatusDryRunOK}); err != nil {
		t.Fatalf("MarkTerminal: %v", err)
	}
	got, err := store.Get(ctx, "run_dry")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Outcome != orchestrator.OutcomeNoChange {
		t.Errorf("outcome = %q, want %q (a dry run makes no real change)", got.Outcome, orchestrator.OutcomeNoChange)
	}
}

func TestMarkTerminal_CheckpointOutcomeInOutput_IsRespected(t *testing.T) {
	store, db := openRunsTestDB(t)
	defer db.Close()
	ctx := context.Background()
	if err := store.Insert(ctx, &RunRecord{ID: "run_checkpoint_out", WorkspaceID: "ws_runs", PipelineID: "pln_a", PipelineSlug: "demo"}); err != nil {
		t.Fatalf("insert: %v", err)
	}
	output := "Rotated the API key.\n\n---CHECKPOINT---\ndone: rotated key\nnext_step: none\nconfidence: high\noutcome: SUCCEEDED\n---END CHECKPOINT---\n"
	if err := store.MarkTerminal(ctx, MarkTerminalInput{RunID: "run_checkpoint_out", Status: RunStatusCompleted, Output: output}); err != nil {
		t.Fatalf("MarkTerminal: %v", err)
	}
	got, err := store.Get(ctx, "run_checkpoint_out")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Outcome != orchestrator.OutcomeSucceeded {
		t.Errorf("outcome = %q, want %q", got.Outcome, orchestrator.OutcomeSucceeded)
	}
	if got.ErrorMessage != "" {
		t.Errorf("error_message = %q, want empty (a reported outcome needs no default reason)", got.ErrorMessage)
	}
}

// ── NO_CHANGE creates no inbox item; NEEDS_HUMAN creates exactly one ────

// openRunsTestDBWithInbox layers a minimal inbox_items table onto
// openRunsTestDB's schema — inbox.Insert's own target — so MarkTerminal's
// outcome-routed inbox write has somewhere to land.
func openRunsTestDBWithInbox(t *testing.T) (*RunStore, *sql.DB) {
	t.Helper()
	store, db := openRunsTestDB(t)
	if _, err := db.ExecContext(context.Background(), `
CREATE TABLE inbox_items (
    id                  TEXT PRIMARY KEY,
    workspace_id        TEXT NOT NULL,
    kind                TEXT NOT NULL,
    source_id           TEXT NOT NULL,
    target_user_id      TEXT,
    target_role         TEXT,
    title               TEXT NOT NULL,
    body_md             TEXT,
    sender_type         TEXT,
    sender_id           TEXT,
    sender_name         TEXT,
    state               TEXT NOT NULL DEFAULT 'unread',
    priority            TEXT NOT NULL DEFAULT 'medium',
    blocking            INTEGER NOT NULL DEFAULT 1,
    payload_json        TEXT NOT NULL DEFAULT '{}',
    thread_key          TEXT,
    attention_class     TEXT,
    actions_json        TEXT NOT NULL DEFAULT '[]',
    read_at TEXT, read_by_user_id TEXT, resolved_at TEXT, resolved_by_user_id TEXT, resolved_action TEXT,
    created_at          TEXT NOT NULL,
    updated_at          TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS inbox_item_reads (
    inbox_item_id TEXT NOT NULL,
    user_id       TEXT NOT NULL,
    read_at       TEXT NOT NULL DEFAULT (datetime('now','subsec')),
    PRIMARY KEY (inbox_item_id, user_id)
);

CREATE UNIQUE INDEX idx_inbox_items_workspace_kind_source ON inbox_items (workspace_id, kind, source_id);
CREATE TABLE IF NOT EXISTS execution_origins (id TEXT PRIMARY KEY, workspace_id TEXT, chat_id TEXT, human_authority TEXT);
CREATE TABLE IF NOT EXISTS chats (id TEXT PRIMARY KEY, workspace_id TEXT, created_by TEXT, mode TEXT, origin TEXT, pipeline_run_id TEXT, pipeline_step_id TEXT);
CREATE TABLE _migrations (version INTEGER PRIMARY KEY, applied_at TEXT);
INSERT INTO _migrations VALUES (20261013174958, '2026-01-01T00:00:00Z');
CREATE TABLE pipeline_schedules (id TEXT PRIMARY KEY, workspace_id TEXT);
CREATE TABLE pending_runs (id TEXT PRIMARY KEY, workspace_id TEXT, metadata_json TEXT, triggered_via TEXT, fired_run_id TEXT);
CREATE TABLE missions (id TEXT PRIMARY KEY, workspace_id TEXT, identifier TEXT, chat_origin_id TEXT, authored_via TEXT, created_by_user_id TEXT, author_chat_id TEXT, created_at TEXT);
INSERT INTO missions VALUES
 ('issue-app', 'ws_runs', 'ENG-42', NULL, 'user_api', 'person', NULL, '2026-06-01T00:00:00Z'),
 ('issue-chat', 'ws_runs', 'ENG-43', NULL, 'agent_tool_call', NULL, 'private-chat', '2026-06-01T00:00:00Z');
CREATE TABLE assignments (id TEXT PRIMARY KEY, workspace_id TEXT, chat_id TEXT, chat_origin_id TEXT);
CREATE TABLE page_panel_alerts (id TEXT PRIMARY KEY, issue_id TEXT);
`); err != nil {
		t.Fatalf("inbox schema: %v", err)
	}
	return store, db
}

func TestMarkTerminal_NoChangeOutcome_CreatesNoInboxItem(t *testing.T) {
	store, db := openRunsTestDBWithInbox(t)
	defer db.Close()
	ctx := context.Background()
	if err := store.Insert(ctx, &RunRecord{ID: "run_ibx_nochange", WorkspaceID: "ws_runs", PipelineID: "pln_a", PipelineSlug: "demo"}); err != nil {
		t.Fatalf("insert: %v", err)
	}
	output := "---CHECKPOINT---\ndone: checked\nnext_step: none\nconfidence: high\noutcome: NO_CHANGE\n---END CHECKPOINT---\n"
	if err := store.MarkTerminal(ctx, MarkTerminalInput{RunID: "run_ibx_nochange", Status: RunStatusCompleted, Output: output}); err != nil {
		t.Fatalf("MarkTerminal: %v", err)
	}

	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM inbox_items WHERE kind = ? AND source_id = 'run_ibx_nochange'`, inbox.KindRunNeedsHuman).Scan(&n); err != nil {
		t.Fatalf("query: %v", err)
	}
	if n != 0 {
		t.Errorf("inbox items = %d, want 0", n)
	}
}

func TestMarkTerminal_NeedsHumanOutcome_CreatesExactlyOneInboxItemWithActionContract(t *testing.T) {
	store, db := openRunsTestDBWithInbox(t)
	defer db.Close()
	ctx := context.Background()
	if err := store.Insert(ctx, &RunRecord{
		ID: "run_ibx_needs_human", WorkspaceID: "ws_runs", PipelineID: "pln_a", PipelineSlug: "nightly-sync",
		TriggeredVia: TriggeredViaIssue, TriggeredByID: "ENG-42", InvokingUserID: "person",
	}); err != nil {
		t.Fatalf("insert: %v", err)
	}
	output := "---CHECKPOINT---\ndone: half the sync\nblockers: rate limited by the upstream API\nnext_step: retry after cooldown\nconfidence: medium\noutcome: NEEDS_HUMAN\n---END CHECKPOINT---\n"
	if err := store.MarkTerminal(ctx, MarkTerminalInput{RunID: "run_ibx_needs_human", Status: RunStatusCompleted, Output: output}); err != nil {
		t.Fatalf("MarkTerminal: %v", err)
	}

	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM inbox_items WHERE kind = ? AND source_id = 'run_ibx_needs_human'`, inbox.KindRunNeedsHuman).Scan(&n); err != nil {
		t.Fatalf("query count: %v", err)
	}
	if n != 1 {
		t.Fatalf("inbox items = %d, want exactly 1", n)
	}

	// attention_class/thread_key/actions are real columns now (B10, #2364)
	// — payload only still carries who_can_act/context, which have no
	// dedicated column.
	var payloadRaw, attentionClass, threadKey, actionsRaw string
	if err := db.QueryRow(
		`SELECT payload_json, COALESCE(attention_class,''), COALESCE(thread_key,''), actions_json
		   FROM inbox_items WHERE kind = ? AND source_id = 'run_ibx_needs_human'`,
		inbox.KindRunNeedsHuman,
	).Scan(&payloadRaw, &attentionClass, &threadKey, &actionsRaw); err != nil {
		t.Fatalf("query row: %v", err)
	}
	var payload struct {
		WhoCanAct []string       `json:"who_can_act"`
		Context   map[string]any `json:"context"`
	}
	if err := json.Unmarshal([]byte(payloadRaw), &payload); err != nil {
		t.Fatalf("unmarshal payload: %v; raw=%s", err, payloadRaw)
	}
	var actions []map[string]any
	if err := json.Unmarshal([]byte(actionsRaw), &actions); err != nil {
		t.Fatalf("unmarshal actions: %v; raw=%s", err, actionsRaw)
	}
	if attentionClass != "input" {
		t.Errorf("attention_class = %q, want input", attentionClass)
	}
	if threadKey == "" {
		t.Error("thread_key is empty")
	}
	if len(payload.WhoCanAct) == 0 {
		t.Error("who_can_act is empty")
	}
	if len(actions) == 0 {
		t.Fatal("actions is empty")
	}
	if payload.Context["issue"] != "ENG-42" {
		t.Errorf("context.issue = %v, want ENG-42 (from triggered_by_id)", payload.Context["issue"])
	}

	// The card's body must come from the run's OWN output (the checkpoint's
	// blockers, here) — not be empty and not be the run's error_message
	// (empty on this clean-but-blocked completion).
	var bodyMD string
	if err := db.QueryRow(`SELECT COALESCE(body_md,'') FROM inbox_items WHERE kind = ? AND source_id = 'run_ibx_needs_human'`, inbox.KindRunNeedsHuman).Scan(&bodyMD); err != nil {
		t.Fatalf("query body_md: %v", err)
	}
	if !strings.Contains(bodyMD, "rate limited by the upstream API") {
		t.Errorf("body_md = %q, want it to carry the checkpoint's blockers", bodyMD)
	}

	// The card goes to every manager, so a run of an issue from somebody's chat
	// asks for a person without repeating what the run said.
	if err := store.Insert(ctx, &RunRecord{
		ID: "run_ibx_from_chat", WorkspaceID: "ws_runs", PipelineID: "pln_b", PipelineSlug: "from-chat",
		TriggeredVia: TriggeredViaIssue, TriggeredByID: "ENG-43", InvokingUserID: "person",
	}); err != nil {
		t.Fatalf("insert: %v", err)
	}
	if err := store.MarkTerminal(ctx, MarkTerminalInput{RunID: "run_ibx_from_chat", Status: RunStatusCompleted, Output: output}); err != nil {
		t.Fatalf("MarkTerminal: %v", err)
	}
	if err := db.QueryRow(`SELECT COALESCE(body_md,'') FROM inbox_items WHERE kind = ? AND source_id = 'run_ibx_from_chat'`, inbox.KindRunNeedsHuman).Scan(&bodyMD); err != nil {
		t.Fatalf("query body_md: %v", err)
	}
	if bodyMD == "" || strings.Contains(bodyMD, "rate limited") {
		t.Errorf("body_md = %q, want a sentence without the text of the run", bodyMD)
	}
}

// A second MarkTerminal call on an already-terminal row must not overwrite
// its outcome — a duplicate or competing terminalization landing after a
// NEEDS_HUMAN inbox item already exists must not silently change the row to
// something else, leaving the two disagreeing. Caught by code review.
func TestMarkTerminal_SecondCallOnTerminalRow_DoesNotOverwriteOutcome(t *testing.T) {
	store, db := openRunsTestDB(t)
	defer db.Close()
	ctx := context.Background()
	if err := store.Insert(ctx, &RunRecord{ID: "run_terminal_twice", WorkspaceID: "ws_runs", PipelineID: "pln_a", PipelineSlug: "demo"}); err != nil {
		t.Fatalf("insert: %v", err)
	}

	needsHumanOutput := "---CHECKPOINT---\ndone: x\nblockers: waiting on approval\nnext_step: y\nconfidence: high\noutcome: NEEDS_HUMAN\n---END CHECKPOINT---\n"
	if err := store.MarkTerminal(ctx, MarkTerminalInput{RunID: "run_terminal_twice", Status: RunStatusCompleted, Output: needsHumanOutput}); err != nil {
		t.Fatalf("first MarkTerminal: %v", err)
	}
	got, err := store.Get(ctx, "run_terminal_twice")
	if err != nil {
		t.Fatalf("get after first call: %v", err)
	}
	if got.Outcome != orchestrator.OutcomeNeedsHuman {
		t.Fatalf("outcome after first call = %q, want NEEDS_HUMAN", got.Outcome)
	}

	// A second, later call — a duplicate driver, a race — reports something
	// else entirely. It must be a no-op: the row already terminalized.
	if err := store.MarkTerminal(ctx, MarkTerminalInput{RunID: "run_terminal_twice", Status: RunStatusFailed, ErrorMessage: "late duplicate call"}); err != nil {
		t.Fatalf("second MarkTerminal: %v", err)
	}
	got, err = store.Get(ctx, "run_terminal_twice")
	if err != nil {
		t.Fatalf("get after second call: %v", err)
	}
	if got.Status != RunStatusCompleted {
		t.Errorf("status after second call = %q, want it unchanged at completed", got.Status)
	}
	if got.Outcome != orchestrator.OutcomeNeedsHuman {
		t.Errorf("outcome after second call = %q, want it unchanged at NEEDS_HUMAN — a later call must not overwrite an already-terminal row", got.Outcome)
	}
}

// TestMarkTerminal_NeedsHumanOutcome_MergesAcrossRunsOfSameRoutine is the
// code-review-caught gap: this file's producer (the pipeline_runs twin of
// internal/api/issue_outcome_inbox.go) used to key its thread_key on the
// RUN id alone, so a routine needing a human on run 1 and again on run 3
// raised two siblings instead of the one merged card §12's "recurring
// condition" contract asks for. Two DIFFERENT runs of the SAME routine
// (same pipeline_id), both landing NEEDS_HUMAN while the first is still
// open, must produce exactly one card.
func TestMarkTerminal_NeedsHumanOutcome_MergesAcrossRunsOfSameRoutine(t *testing.T) {
	store, db := openRunsTestDBWithInbox(t)
	defer db.Close()
	ctx := context.Background()

	for _, runID := range []string{"run_merge_1", "run_merge_2"} {
		if err := store.Insert(ctx, &RunRecord{
			ID: runID, WorkspaceID: "ws_runs", PipelineID: "pln_shared", PipelineSlug: "nightly-sync",
		}); err != nil {
			t.Fatalf("insert %s: %v", runID, err)
		}
	}
	output := "---CHECKPOINT---\ndone: nothing\nblockers: waiting on a credential\nnext_step: ask an operator\nconfidence: low\noutcome: NEEDS_HUMAN\n---END CHECKPOINT---\n"
	if err := store.MarkTerminal(ctx, MarkTerminalInput{RunID: "run_merge_1", Status: RunStatusCompleted, Output: output}); err != nil {
		t.Fatalf("MarkTerminal run_merge_1: %v", err)
	}
	if err := store.MarkTerminal(ctx, MarkTerminalInput{RunID: "run_merge_2", Status: RunStatusCompleted, Output: output}); err != nil {
		t.Fatalf("MarkTerminal run_merge_2: %v", err)
	}

	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM inbox_items WHERE kind = ? AND workspace_id = 'ws_runs'`, inbox.KindRunNeedsHuman).Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 1 {
		t.Fatalf("two runs of the same routine, both NEEDS_HUMAN while the first is unresolved, should merge to ONE card, got %d", n)
	}
}

// ── agentless runs settle honestly (§9.6) ──────────────────────────────

// A routine with no agent in it has NOBODY who could report a hand-off,
// so "no outcome reported" flags a bug that is unfixable by construction.
// Every routine run in a freshly seeded workspace was landing FAILED on a
// clean completion because of it — `routine logs` printed "Error: no
// outcome reported" on the happy path, and every SUCCEEDED-keyed consumer
// (the §19.3 successful-runs metric, the B10 digest) read a structural
// zero. A clean agentless completion is SUCCEEDED, with no stated reason.
func TestMarkTerminal_AgentlessRunWithNoOutcome_IsSucceeded(t *testing.T) {
	store, db := openRunsTestDB(t)
	defer db.Close()
	ctx := context.Background()
	if err := store.Insert(ctx, &RunRecord{ID: "run_agentless", WorkspaceID: "ws_runs", PipelineID: "pln_a", PipelineSlug: "ci-probe"}); err != nil {
		t.Fatalf("insert: %v", err)
	}
	if err := store.MarkTerminal(ctx, MarkTerminalInput{
		RunID:  "run_agentless",
		Status: RunStatusCompleted,
		Output: "probe ok: 3 checks passed",
		// No agent_run step in the definition — the executor passes false.
		HasOutcomeCapableStep: false,
	}); err != nil {
		t.Fatalf("MarkTerminal: %v", err)
	}
	got, err := store.Get(ctx, "run_agentless")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Status != RunStatusCompleted {
		t.Errorf("status = %q, want completed", got.Status)
	}
	if got.Outcome != orchestrator.OutcomeSucceeded {
		t.Errorf("outcome = %q, want %q — an agentless routine that ran clean did not fail", got.Outcome, orchestrator.OutcomeSucceeded)
	}
	if got.ErrorMessage != "" {
		t.Errorf("error_message = %q, want empty — there is no missing hand-off to state a reason for, and `routine logs` prints this as an Error", got.ErrorMessage)
	}
}

// The agentless success must not start raising inbox items: SUCCEEDED
// shares FAILED's "no item" routing row, and MarkTerminal's outcome-routed
// inbox write is keyed off exactly that table.
func TestMarkTerminal_AgentlessSuccess_CreatesNoInboxItem(t *testing.T) {
	store, db := openRunsTestDBWithInbox(t)
	defer db.Close()
	ctx := context.Background()
	if err := store.Insert(ctx, &RunRecord{ID: "run_agentless_ibx", WorkspaceID: "ws_runs", PipelineID: "pln_a", PipelineSlug: "ci-probe"}); err != nil {
		t.Fatalf("insert: %v", err)
	}
	if err := store.MarkTerminal(ctx, MarkTerminalInput{
		RunID:  "run_agentless_ibx",
		Status: RunStatusCompleted,
		Output: "probe ok",
	}); err != nil {
		t.Fatalf("MarkTerminal: %v", err)
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM inbox_items`).Scan(&n); err != nil {
		t.Fatalf("count inbox items: %v", err)
	}
	if n != 0 {
		t.Errorf("inbox items = %d, want 0 (§12: a SUCCEEDED run never creates one)", n)
	}
}

// A recognised hand-off in the output is authoritative whether or not the
// run is believed to have had an agent: the flag only decides the DEFAULT.
// (An agentless routine cannot normally emit one, but a transform step
// echoing a nested run's output could.)
func TestMarkTerminal_AgentlessRunReportingAnOutcome_IsRespected(t *testing.T) {
	store, db := openRunsTestDB(t)
	defer db.Close()
	ctx := context.Background()
	if err := store.Insert(ctx, &RunRecord{ID: "run_agentless_reported", WorkspaceID: "ws_runs", PipelineID: "pln_a", PipelineSlug: "ci-probe"}); err != nil {
		t.Fatalf("insert: %v", err)
	}
	output := "---HANDOFF---\nsummary: nothing to do\nconfidence: high\noutcome: NO_CHANGE\n---END HANDOFF---\n"
	if err := store.MarkTerminal(ctx, MarkTerminalInput{RunID: "run_agentless_reported", Status: RunStatusCompleted, Output: output}); err != nil {
		t.Fatalf("MarkTerminal: %v", err)
	}
	got, err := store.Get(ctx, "run_agentless_reported")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Outcome != orchestrator.OutcomeNoChange {
		t.Errorf("outcome = %q, want %q (a reported outcome wins over the default either way)", got.Outcome, orchestrator.OutcomeNoChange)
	}
}

// DSLHasOutcomeCapableStep is what the executor feeds MarkTerminal, so the
// step-kind list is the real boundary between "flag the missing hand-off"
// and "there was nobody to hand one off".
func TestDSLHasOutcomeCapableStep(t *testing.T) {
	cases := []struct {
		name string
		dsl  *DSL
		want bool
	}{
		{"nil dsl", nil, false},
		{"no steps", &DSL{}, false},
		{
			"agentless probe (script + transform + notify)",
			&DSL{Agentless: true, Steps: []Step{
				{ID: "check", Type: StepScript},
				{ID: "shape", Type: StepTransform},
				{ID: "post", Type: StepNotify},
			}},
			false,
		},
		{
			"crewship verb only — the woken agent reports in its OWN assignment",
			&DSL{Steps: []Step{{ID: "mention", Type: StepCrewship}}},
			false,
		},
		{
			"http + code only",
			&DSL{Steps: []Step{{ID: "fetch", Type: StepHTTP}, {ID: "calc", Type: StepCode}}},
			false,
		},
		{
			"an agent_run anywhere in the list",
			&DSL{Steps: []Step{{ID: "fetch", Type: StepHTTP}, {ID: "think", Type: StepAgentRun}}},
			true,
		},
		{
			"call_pipeline — target resolves at runtime and may hold an agent",
			&DSL{Steps: []Step{{ID: "sub", Type: StepCallPipeline}}},
			true,
		},
		{
			"agent_run nested in a foreach body",
			&DSL{Steps: []Step{{ID: "fan", Type: StepForeach, Foreach: &ForeachStep{
				Items: "{{ inputs.xs }}",
				Steps: []Step{{ID: "think", Type: StepAgentRun}},
			}}}},
			true,
		},
		{
			"agentless foreach body",
			&DSL{Steps: []Step{{ID: "fan", Type: StepForeach, Foreach: &ForeachStep{
				Items: "{{ inputs.xs }}",
				Steps: []Step{{ID: "post", Type: StepNotify}},
			}}}},
			false,
		},
		{
			"foreach with no body",
			&DSL{Steps: []Step{{ID: "fan", Type: StepForeach}}},
			false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := DSLHasOutcomeCapableStep(tc.dsl); got != tc.want {
				t.Errorf("DSLHasOutcomeCapableStep = %v, want %v", got, tc.want)
			}
		})
	}
}
