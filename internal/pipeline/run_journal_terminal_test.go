package pipeline

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/testutil"
)

// /runs reads routine status from the journal only. These tests pin that a
// run settled by a table-only path (interrupted, recovered at boot, cancelled
// while resuming, or left terminal-less by an earlier lifetime) gets the
// pipeline.run.* terminal /runs needs, exactly once, and that the step
// loop's own terminals survive a cancelled run ctx.

type terminalRig struct {
	db     *sql.DB
	writer *journal.Writer
	rs     *RunStore
}

func newTerminalRig(t *testing.T) *terminalRig {
	t.Helper()
	db := testutil.MigratedSQLDB(t)
	if _, err := db.Exec(`INSERT INTO workspaces (id, name, slug) VALUES ('ws_term', 'Term', 'term')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO pipelines (id, workspace_id, slug, name, definition_json, definition_hash)
VALUES ('pl_term', 'ws_term', 'nightly', 'Nightly', '{}', 'h')`); err != nil {
		t.Fatal(err)
	}
	writer := journal.NewWriter(db, slog.New(slog.NewTextHandler(io.Discard, nil)), journal.WriterOptions{FlushSize: 1})
	t.Cleanup(func() { writer.Close() })
	rs := NewRunStore(db)
	rs.SetJournal(writer)
	return &terminalRig{db: db, writer: writer, rs: rs}
}

// seedStartedRun inserts a pipeline_runs row plus the pipeline.run.started
// entry a previous lifetime would have journalled for it.
func (r *terminalRig) seedStartedRun(t *testing.T, runID, status, endedAt, errMsg string) {
	t.Helper()
	var ended any
	if endedAt != "" {
		ended = endedAt
	}
	if _, err := r.db.Exec(`
INSERT INTO pipeline_runs (id, workspace_id, pipeline_id, pipeline_slug, status, started_at, ended_at, error_message)
VALUES (?, 'ws_term', 'pl_term', 'nightly', ?, '2026-01-01T00:00:00.000Z', ?, ?)`,
		runID, status, ended, nullableStr(errMsg)); err != nil {
		t.Fatalf("seed run: %v", err)
	}
	if _, err := r.writer.Emit(context.Background(), journal.Entry{
		WorkspaceID: "ws_term",
		Type:        journal.EntryPipelineRunStarted,
		Severity:    journal.SeverityInfo,
		ActorType:   journal.ActorOrchestrator,
		ActorID:     runID,
		Summary:     "Pipeline nightly started",
		Payload:     map[string]any{"run_id": runID, "pipeline_slug": "nightly"},
	}); err != nil {
		t.Fatalf("seed started entry: %v", err)
	}
	r.flush(t)
}

func (r *terminalRig) flush(t *testing.T) {
	t.Helper()
	if err := r.writer.Flush(context.Background()); err != nil {
		t.Fatalf("flush: %v", err)
	}
}

func (r *terminalRig) listed(t *testing.T, runID string) journal.RunAggregated {
	t.Helper()
	r.flush(t)
	runs, _, err := journal.ListRuns(context.Background(), r.db, journal.RunsQuery{WorkspaceID: "ws_term", Limit: 100})
	if err != nil {
		t.Fatalf("ListRuns: %v", err)
	}
	for _, run := range runs {
		if run.ID == runID {
			return run
		}
	}
	t.Fatalf("run %s not listed by /runs", runID)
	return journal.RunAggregated{}
}

func (r *terminalRig) terminalCount(t *testing.T, runID string) int {
	t.Helper()
	r.flush(t)
	var n int
	if err := r.db.QueryRow(`SELECT COUNT(*) FROM journal_entries
WHERE actor_id = ? AND entry_type IN ('pipeline.run.completed','pipeline.run.failed')`, runID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestMarkInterrupted_JournalsTerminalOnce(t *testing.T) {
	r := newTerminalRig(t)
	r.seedStartedRun(t, "run_mi", "running", "", "")
	if got := r.listed(t, "run_mi").Status; got != journal.RunStatusRunning {
		t.Fatalf("precondition: /runs status = %s, want RUNNING", got)
	}

	if err := r.rs.MarkInterrupted(context.Background(), "run_mi", "not resumable after restart: definition changed"); err != nil {
		t.Fatal(err)
	}
	// Second call is a guarded no-op on the row and must not journal again.
	if err := r.rs.MarkInterrupted(context.Background(), "run_mi", "again"); err != nil {
		t.Fatal(err)
	}

	run := r.listed(t, "run_mi")
	if run.Status != journal.RunStatusFailed {
		t.Fatalf("/runs status = %s, want FAILED", run.Status)
	}
	if run.ErrorMessage != "not resumable after restart: definition changed" {
		t.Fatalf("/runs error = %q", run.ErrorMessage)
	}
	if n := r.terminalCount(t, "run_mi"); n != 1 {
		t.Fatalf("terminal entries = %d, want 1", n)
	}
}

func TestMarkInterrupted_CancelledCallerCtxStillJournals(t *testing.T) {
	r := newTerminalRig(t)
	r.seedStartedRun(t, "run_mi_ctx", "waiting", "", "")
	// A mark ctx that ends right after the UPDATE (shutdown, a 5 s
	// timeout) must not cost the journal entry; simulate the worst case
	// with an emitter that refuses done contexts.
	em := &ctxRefusingEmitter{}
	ctx, cancel := context.WithCancel(context.Background())
	r.rs.SetJournal(cancelAfterUpdateEmitter{inner: em, cancel: cancel})
	if err := r.rs.MarkInterrupted(ctx, "run_mi_ctx", "not resumable after event"); err != nil {
		t.Fatal(err)
	}
	if len(em.recorded()) != 1 {
		t.Fatalf("recorded %d entries, want 1", len(em.recorded()))
	}
}

func TestRecoverInterruptedAtBoot_JournalsTerminal(t *testing.T) {
	r := newTerminalRig(t)
	r.seedStartedRun(t, "run_boot", "running", "", "")
	n, err := r.rs.RecoverInterruptedAtBoot(context.Background())
	if err != nil || n != 1 {
		t.Fatalf("RecoverInterruptedAtBoot = %d, %v", n, err)
	}
	if got := r.listed(t, "run_boot").Status; got != journal.RunStatusFailed {
		t.Fatalf("/runs status = %s, want FAILED", got)
	}
	if n := r.terminalCount(t, "run_boot"); n != 1 {
		t.Fatalf("terminal entries = %d, want 1", n)
	}
}

func TestResumeAdmissionFailed_JournalsCancelled(t *testing.T) {
	r := newTerminalRig(t)
	r.seedStartedRun(t, "run_adm", "running", "", "")
	reg := NewRunRegistry()
	_, release, err := reg.Acquire(context.Background(), AcquireOpts{RunID: "run_adm", WorkspaceID: "ws_term"})
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if err := reg.Cancel("run_adm"); err != nil {
		t.Fatal(err)
	}
	e := &Executor{runs: reg, runStore: r.rs}
	res, err := e.resumeAdmissionFailed("run_adm", "pl_term", errors.New("admission refused"))
	if err != nil || res == nil || res.Status != "CANCELLED" {
		t.Fatalf("resumeAdmissionFailed = %+v, %v", res, err)
	}
	// A repeat finds the row already terminal and must not journal again.
	_, _ = e.resumeAdmissionFailed("run_adm", "pl_term", errors.New("admission refused"))
	if got := r.listed(t, "run_adm").Status; got != journal.RunStatusCancelled {
		t.Fatalf("/runs status = %s, want CANCELLED", got)
	}
	if n := r.terminalCount(t, "run_adm"); n != 1 {
		t.Fatalf("terminal entries = %d, want 1", n)
	}
}

func TestReconcileJournalTerminals(t *testing.T) {
	r := newTerminalRig(t)
	past := "2026-01-01T01:00:00.000Z"
	r.seedStartedRun(t, "run_rc_interrupted", "interrupted", "2026-01-01 01:00:00.000", "process restarted with run in flight")
	r.seedStartedRun(t, "run_rc_cancelled", "cancelled", past, "cancelled by user")
	r.seedStartedRun(t, "run_rc_completed", "completed", past, "")
	r.seedStartedRun(t, "run_rc_live", "running", "", "")
	// Ended after the cutoff: this lifetime owns it, the reconcile must not.
	r.seedStartedRun(t, "run_rc_new", "failed", "2026-06-01T00:00:00.000Z", "boom")
	// Already has its terminal: must not get a second one.
	r.seedStartedRun(t, "run_rc_done", "failed", past, "boom")
	if _, err := r.writer.Emit(context.Background(), journal.Entry{
		WorkspaceID: "ws_term", Type: journal.EntryPipelineRunFailed, Severity: journal.SeverityError,
		ActorType: journal.ActorOrchestrator, ActorID: "run_rc_done", Summary: "failed",
		Payload: map[string]any{"status": "FAILED", "error_message": "boom", "run_id": "run_rc_done"},
	}); err != nil {
		t.Fatal(err)
	}
	r.flush(t)
	if _, err := r.db.Exec(`UPDATE pipeline_runs SET failed_at_step = 'fetch' WHERE id = 'run_rc_interrupted'`); err != nil {
		t.Fatal(err)
	}

	cutoff := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	n, err := r.rs.ReconcileJournalTerminals(context.Background(), cutoff)
	if err != nil {
		t.Fatal(err)
	}
	if n != 3 {
		t.Fatalf("reconciled %d runs, want 3", n)
	}
	r.flush(t)
	// Idempotent: a second pass finds nothing left to repair.
	if n, err := r.rs.ReconcileJournalTerminals(context.Background(), cutoff); err != nil || n != 0 {
		t.Fatalf("second reconcile = %d, %v; want 0", n, err)
	}

	want := map[string]journal.RunStatus{
		"run_rc_interrupted": journal.RunStatusFailed,
		"run_rc_cancelled":   journal.RunStatusCancelled,
		"run_rc_completed":   journal.RunStatusCompleted,
		"run_rc_live":        journal.RunStatusRunning,
		"run_rc_new":         journal.RunStatusRunning,
		"run_rc_done":        journal.RunStatusFailed,
	}
	for id, status := range want {
		if got := r.listed(t, id).Status; got != status {
			t.Errorf("%s: /runs status = %s, want %s", id, got, status)
		}
	}
	if got := r.listed(t, "run_rc_interrupted").ErrorMessage; got != "process restarted with run in flight" {
		t.Errorf("interrupted error = %q", got)
	}
	if n := r.terminalCount(t, "run_rc_done"); n != 1 {
		t.Errorf("run_rc_done terminal entries = %d, want 1", n)
	}

	// finished_at is the run's ended_at, not the reconciling boot's clock.
	wantFinished := map[string]time.Time{
		"run_rc_interrupted": time.Date(2026, 1, 1, 1, 0, 0, 0, time.UTC),
		"run_rc_cancelled":   time.Date(2026, 1, 1, 1, 0, 0, 0, time.UTC),
		"run_rc_completed":   time.Date(2026, 1, 1, 1, 0, 0, 0, time.UTC),
	}
	for id, want := range wantFinished {
		got := r.listed(t, id).FinishedAt
		if got == nil || !got.Equal(want) {
			t.Errorf("%s: /runs finished_at = %v, want %v", id, got, want)
		}
	}

	payloads := r.terminalPayloads(t)
	for _, id := range []string{"run_rc_interrupted", "run_rc_cancelled", "run_rc_completed"} {
		if got := payloads[id]["settled_by"]; got != "boot_reconcile" {
			t.Errorf("%s: payload settled_by = %v, want boot_reconcile", id, got)
		}
		if got := payloads[id]["run_id"]; got != id {
			t.Errorf("%s: payload run_id = %v", id, got)
		}
	}
	if got := payloads["run_rc_interrupted"]["failed_at_step"]; got != "fetch" {
		t.Errorf("interrupted payload failed_at_step = %v, want fetch", got)
	}
	if got := payloads["run_rc_interrupted"]["run_status"]; got != "interrupted" {
		t.Errorf("interrupted payload run_status = %v", got)
	}
	if got := payloads["run_rc_cancelled"]["status"]; got != "CANCELLED" {
		t.Errorf("cancelled payload status = %v, want CANCELLED", got)
	}
	if got := payloads["run_rc_completed"]["self_announced"]; got != true {
		t.Errorf("completed payload self_announced = %v, want true", got)
	}
	if _, ok := payloads["run_rc_interrupted"]["self_announced"]; ok {
		t.Error("a failed terminal must not carry self_announced")
	}
}

// terminalPayloads maps run id to the payload of its run-level terminal.
func (r *terminalRig) terminalPayloads(t *testing.T) map[string]map[string]any {
	t.Helper()
	r.flush(t)
	rows, err := r.db.Query(`SELECT actor_id, payload FROM journal_entries
WHERE entry_type IN ('pipeline.run.completed','pipeline.run.failed')`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]map[string]any{}
	for rows.Next() {
		var id, raw string
		if err := rows.Scan(&id, &raw); err != nil {
			t.Fatal(err)
		}
		var p map[string]any
		if err := json.Unmarshal([]byte(raw), &p); err != nil {
			t.Fatal(err)
		}
		out[id] = p
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// A previous lifetime journalled the terminal and died before MarkTerminal:
// the row is still running, so the next boot interrupts it. The journal
// already has its terminal and must not get a second.
func TestMarkInterrupted_SkipsRunAlreadyJournalledTerminal(t *testing.T) {
	r := newTerminalRig(t)
	r.seedStartedRun(t, "run_dup", "running", "", "")
	if _, err := r.writer.Emit(context.Background(), journal.Entry{
		WorkspaceID: "ws_term", Type: journal.EntryPipelineRunCompleted, Severity: journal.SeverityInfo,
		ActorType: journal.ActorOrchestrator, ActorID: "run_dup", Summary: "completed",
		Payload: map[string]any{"run_id": "run_dup", "pipeline_id": "pl_term"},
	}); err != nil {
		t.Fatal(err)
	}
	r.flush(t)
	if err := r.rs.MarkInterrupted(context.Background(), "run_dup", "process restarted with run in flight"); err != nil {
		t.Fatal(err)
	}
	if n := r.terminalCount(t, "run_dup"); n != 1 {
		t.Fatalf("terminal entries = %d, want 1", n)
	}
	// Same lookup in another workspace must not suppress the emit.
	if r.rs.hasJournalTerminal(context.Background(), "ws_other", "run_dup") {
		t.Fatal("hasJournalTerminal matched across workspaces")
	}
}

// The reconcile runs synchronously at boot, before the resume scan and the
// scheduler, against a journal that holds every LLM call and egress record.
// Its journal probes must seek idx_journal_ws_run, never walk the table.
func TestReconcileJournalTerminals_PlanNeverScansTheJournal(t *testing.T) {
	r := newTerminalRig(t)
	check := func(label string) {
		t.Helper()
		for _, q := range []struct {
			name, sql string
			args      []any
		}{
			{"reconcile", reconcileJournalTerminalsSQL, []any{"2026-03-01T00:00:00.000Z", "", reconcileBatchSize}},
			{"has-terminal", hasJournalTerminalSQL, []any{"ws_term", "r1"}},
		} {
			plan := explainPlan(t, r.db, q.sql, q.args...)
			if bad := journalStepsOffRunIndex(plan); len(bad) > 0 {
				t.Errorf("%s/%s: journal read not keyed by (workspace_id, run_id): %q\n%s", label, q.name, bad, strings.Join(plan, "\n"))
			}
		}
	}
	// The check must reject the earlier uncorrelated form, which read every
	// workspace's pipeline terminals through idx_journal_type_ts per boot.
	old := `SELECT id FROM pipeline_runs WHERE id NOT IN (SELECT actor_id FROM journal_entries
WHERE entry_type IN ('pipeline.run.completed','pipeline.run.failed') AND actor_id IS NOT NULL)`
	if plan := explainPlan(t, r.db, old); len(journalStepsOffRunIndex(plan)) == 0 {
		t.Fatalf("the plan check accepts the uncorrelated form: %q", plan)
	}
	if plan := explainPlan(t, r.db, `SELECT id FROM journal_entries WHERE summary = 'x'`); len(journalStepsOffRunIndex(plan)) == 0 {
		t.Fatalf("the plan check accepts a full scan: %q", plan)
	}

	check("empty")
	for i := range 300 {
		run := fmt.Sprintf("run_plan_%d", i)
		r.seedStartedRun(t, run, "failed", "2026-01-01T01:00:00.000Z", "boom")
		for range 5 {
			if _, err := r.writer.Emit(context.Background(), journal.Entry{
				WorkspaceID: "ws_term", Type: journal.EntryLLMCall, Severity: journal.SeverityInfo,
				ActorType: journal.ActorOrchestrator, ActorID: run, Summary: "call",
				Payload: map[string]any{"run_id": run},
			}); err != nil {
				t.Fatal(err)
			}
		}
	}
	r.flush(t)
	check("populated")
	if _, err := r.db.Exec("ANALYZE"); err != nil {
		t.Fatal(err)
	}
	check("after ANALYZE")
}

// journalStepsOffRunIndex returns the plan steps that read journal_entries
// other than by an equality seek into idx_journal_ws_run.
func journalStepsOffRunIndex(plan []string) []string {
	var bad []string
	for _, step := range plan {
		if !strings.Contains(step, "journal_entries") && !strings.HasPrefix(step, "SCAN j") && !strings.HasPrefix(step, "SEARCH j ") {
			continue
		}
		if strings.HasPrefix(step, "SEARCH ") && strings.Contains(step, "INDEX idx_journal_ws_run (workspace_id=? AND run_id=?)") {
			continue
		}
		bad = append(bad, step)
	}
	return bad
}

func explainPlan(t *testing.T, db *sql.DB, query string, args ...any) []string {
	t.Helper()
	rows, err := db.Query("EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, detail)
	}
	if err := rows.Err(); err != nil || len(plan) == 0 {
		t.Fatalf("no plan: %v", err)
	}
	return plan
}

// ctxRefusingEmitter behaves like journal.Writer.Emit at its worst: a done
// ctx loses the entry. It records only what it accepted.
type ctxRefusingEmitter struct {
	mu      sync.Mutex
	entries []journal.Entry
}

func (c *ctxRefusingEmitter) Emit(ctx context.Context, e journal.Entry) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries = append(c.entries, e)
	return "id", nil
}

func (c *ctxRefusingEmitter) recorded() []journal.Entry {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]journal.Entry(nil), c.entries...)
}

// cancelAfterUpdateEmitter cancels the caller's ctx the moment the emit is
// attempted, i.e. after the status UPDATE committed.
type cancelAfterUpdateEmitter struct {
	inner  Emitter
	cancel context.CancelFunc
}

func (c cancelAfterUpdateEmitter) Emit(ctx context.Context, e journal.Entry) (string, error) {
	c.cancel()
	return c.inner.Emit(ctx, e)
}

func TestRunTerminalEmits_SurviveCancelledRunCtx(t *testing.T) {
	em := &ctxRefusingEmitter{}
	c := &pipelineEmitContext{emitter: em, workspaceID: "ws", pipelineSlug: "nightly", runID: "run_cx"}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	c.emitStepFailed(ctx, Step{ID: "a"}, "agent_run_error", "context canceled")
	c.emitRunFailed(ctx, "a", "context canceled")
	c.emitRunCompleted(ctx, 1, 0, false)

	got := em.recorded()
	if len(got) != 3 {
		t.Fatalf("recorded %d entries with a cancelled run ctx, want 3", len(got))
	}
	var failed *journal.Entry
	for i := range got {
		if got[i].Type == journal.EntryPipelineRunFailed {
			failed = &got[i]
		}
	}
	if failed == nil {
		t.Fatal("pipeline.run.failed was dropped")
	}
	// Status is still classified from the cancelled ctx.
	if s, _ := failed.Payload["status"].(string); s != "CANCELLED" {
		t.Fatalf("payload status = %q, want CANCELLED", s)
	}
}

// refuseNthEmitter refuses the nth entry and passes the others on.
type refuseNthEmitter struct {
	inner Emitter
	n     int
	mu    sync.Mutex
	seen  int
}

func (e *refuseNthEmitter) Emit(ctx context.Context, entry journal.Entry) (string, error) {
	e.mu.Lock()
	e.seen++
	refuse := e.seen == e.n
	e.mu.Unlock()
	if refuse {
		return "", errors.New("journal queue closed")
	}
	return e.inner.Emit(ctx, entry)
}

// A refused terminal is reported, not counted, and the next boot writes it.
// More candidates than one batch all get theirs.
func TestReconcileJournalTerminals_CountsOnlyAcceptedEntries(t *testing.T) {
	r := newTerminalRig(t)
	const runs = reconcileBatchSize + 5
	for i := range runs {
		r.seedStartedRun(t, fmt.Sprintf("run_rf_%03d", i), "failed", "2026-01-01T01:00:00.000Z", "boom")
	}
	r.flush(t)
	r.rs.SetJournal(&refuseNthEmitter{inner: r.writer, n: 2})
	cutoff := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	n, err := r.rs.ReconcileJournalTerminals(context.Background(), cutoff)
	if err == nil || n != runs-1 {
		t.Fatalf("first boot = %d, %v; want %d and the refusal", n, err, runs-1)
	}
	r.flush(t)
	r.rs.SetJournal(r.writer)
	if n, err := r.rs.ReconcileJournalTerminals(context.Background(), cutoff); err != nil || n != 1 {
		t.Fatalf("next boot = %d, %v; want the refused run", n, err)
	}
}
