package pipeline

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/crewship-ai/crewship/internal/journal"
)

// Journal terminals for runs settled outside the step loop.
//
// /runs reads a routine's status from the journal only: a pipeline.run.*
// group with no pipeline.run.completed / pipeline.run.failed entry is
// RUNNING. The live step loop emits that terminal itself (emitRunCompleted /
// emitRunFailed), but several paths settle a run by writing pipeline_runs
// alone: MarkInterrupted (boot resume scan, approval / event resume, resume
// failures), RecoverInterruptedAtBoot, and a cancel that lands while a resume
// is being admitted. Without the entries below those routines stayed RUNNING
// in /runs forever while the routine page said interrupted.
//
// The hooks hang off the status transitions in RunStore, for the same reason
// the waitpoint cascade does: one invariant at one place rather than at every
// caller. Each emit is gated on the guarded UPDATE having moved the row, and
// on the journal holding no terminal for the run yet (an indexed lookup on
// (workspace_id, run_id)), so a run that some other path already
// terminalised and journalled is never given a second terminal.

// settledByBootReconcile marks the payload of a terminal written by
// ReconcileJournalTerminals. Consumers that announce news (group chat
// activity) skip it: the run ended in an earlier process lifetime.
const settledByBootReconcile = "boot_reconcile"

// journalTerminalTypesSQL is the IN list of the run-level terminal types.
const journalTerminalTypesSQL = `('pipeline.run.completed','pipeline.run.failed')`

const hasJournalTerminalSQL = `SELECT 1 FROM journal_entries
WHERE workspace_id = ? AND run_id = ? AND +entry_type IN ` + journalTerminalTypesSQL + ` LIMIT 1`

// SetJournal registers the emitter that receives the terminal entry for a run
// settled by a table-only path. Nil (the default, and what tests that do not
// care pass) disables the emits.
func (s *RunStore) SetJournal(em Emitter) {
	s.journal = em
}

// emitSettledTerminal loads runID and writes its journal terminal.
// Best-effort: the row is already committed, and a lost entry is repaired by
// ReconcileJournalTerminals on the next boot.
func (s *RunStore) emitSettledTerminal(ctx context.Context, runID, settledBy string) {
	if s.journal == nil {
		return
	}
	// The status write has already happened; a caller ctx that is about to
	// end (shutdown, a 5 s mark timeout) must not cost the journal entry.
	ctx = context.WithoutCancel(ctx)
	rec, err := s.Get(ctx, runID)
	if err != nil || rec == nil {
		return
	}
	// A previous lifetime's step loop may have journalled the terminal and
	// died before its MarkTerminal; the row then stays running and the next
	// boot interrupts it. /runs already shows that terminal, so a second one
	// would only make its error message ambiguous.
	if s.hasJournalTerminal(ctx, rec.WorkspaceID, rec.ID) {
		return
	}
	_ = s.emitTerminalFor(ctx, rec, settledBy)
}

// hasJournalTerminal reports whether the journal already holds a
// pipeline.run.completed / pipeline.run.failed entry for the run. It probes
// idx_journal_ws_run (workspace_id, run_id); every pipeline.run.* entry
// carries payload.run_id. The unary + on entry_type keeps the planner on that
// index (see ReconcileJournalTerminals). A lookup error counts as "no terminal": a duplicate
// entry is the lesser harm next to a run stuck RUNNING in /runs.
func (s *RunStore) hasJournalTerminal(ctx context.Context, workspaceID, runID string) bool {
	var one int
	err := s.db.QueryRowContext(ctx, hasJournalTerminalSQL, workspaceID, runID).Scan(&one)
	return err == nil
}

// emitTerminalFor writes the journal terminal for an already-terminal row.
// completed maps to pipeline.run.completed; failed and interrupted to
// pipeline.run.failed with payload status FAILED; cancelled to
// pipeline.run.failed with payload status CANCELLED (there is no
// pipeline.run.cancelled type, see emitRunFailed). Any other status is left
// alone. It returns the journal's error when the entry was refused.
func (s *RunStore) emitTerminalFor(ctx context.Context, rec *RunRecord, settledBy string) error {
	if s.journal == nil || rec == nil {
		return nil
	}
	base := []any{"pipeline_id", rec.PipelineID, "pipeline_slug", rec.PipelineSlug, "run_id", rec.ID}
	entry := journal.Entry{
		WorkspaceID: rec.WorkspaceID,
		CrewID:      rec.InvokingCrewID,
		AgentID:     rec.InvokingAgentID,
		ActorType:   journal.ActorOrchestrator,
		ActorID:     rec.ID,
	}
	// A reconciled terminal is dated when the run ended, not when this boot
	// noticed: /runs takes finished_at (and so the duration and the run
	// insights percentiles) from the terminal's ts. The live hooks keep the
	// writer's now, which is ended_at to within the UPDATE.
	if settledBy == settledByBootReconcile {
		if ended, ok := s.runEndedAt(ctx, rec); ok {
			entry.TS = ended
		}
	}
	switch rec.Status {
	case RunStatusCompleted:
		entry.Type = journal.EntryPipelineRunCompleted
		entry.Severity = journal.SeverityInfo
		entry.Summary = "Pipeline " + rec.PipelineSlug + " completed"
		// self_announced keeps the outbound "routine completed" notification
		// quiet: by the time a missing completion is reconciled the news is
		// old, and paging a channel with it at boot would be noise.
		entry.Payload = mergePayload(map[string]any{
			"total_duration_ms": rec.DurationMs,
			"total_cost_usd":    rec.CostUSD,
			"self_announced":    true,
			"settled_by":        settledBy,
		}, base...)
	case RunStatusFailed, RunStatusInterrupted, RunStatusCancelled:
		status := "FAILED"
		if rec.Status == RunStatusCancelled {
			status = "CANCELLED"
		}
		entry.Type = journal.EntryPipelineRunFailed
		entry.Severity = journal.SeverityError
		entry.Summary = "Pipeline " + rec.PipelineSlug + " " + string(rec.Status)
		entry.Payload = mergePayload(map[string]any{
			"failed_at_step": rec.FailedAtStep,
			"error_message":  truncateForPreview(scrubStepOutput(rec.ErrorMessage)),
			"status":         status,
			"run_status":     string(rec.Status),
			"settled_by":     settledBy,
		}, base...)
	default:
		return nil
	}
	ctx, _, audienceErr := withRunChatAudience(ctx, s.db, rec.WorkspaceID, rec.ID)
	if audienceErr != nil {
		slog.Default().Warn("pipeline terminal: read chat audience", "run_id", rec.ID, "error", audienceErr)
	}
	_, err := s.journal.Emit(ctx, entry)
	return err
}

// runEndedAt returns the run's ended_at in UTC. The status hooks stamp it
// with SQLite's datetime('now','subsec') ("YYYY-MM-DD HH:MM:SS.SSS"), which
// scanRun's RFC 3339 parser leaves zero, so the zero case asks SQLite to
// normalise the stored value instead.
func (s *RunStore) runEndedAt(ctx context.Context, rec *RunRecord) (time.Time, bool) {
	if rec.EndedAt != nil && !rec.EndedAt.IsZero() {
		return rec.EndedAt.UTC(), true
	}
	var raw sql.NullString
	if err := s.db.QueryRowContext(ctx, `SELECT strftime('%Y-%m-%dT%H:%M:%fZ', ended_at)
FROM pipeline_runs WHERE id = ?`, rec.ID).Scan(&raw); err != nil || !raw.Valid {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339Nano, raw.String)
	if err != nil {
		return time.Time{}, false
	}
	return t.UTC(), true
}

// ReconcileJournalTerminals writes the missing journal terminal for every run
// whose pipeline_runs row is terminal, whose pipeline.run.started entry
// exists, and which has no pipeline.run.completed / pipeline.run.failed entry.
// It repairs runs left RUNNING in /runs by an earlier version or by an entry
// that was lost (a cancelled ctx racing the journal queue, a crash before the
// writer flushed).
//
// Run it once at boot, before the resume scan and before anything can start
// a run: every row it can see then was settled by a previous process
// lifetime, whose journal writer is gone, so there is no queued terminal it
// could duplicate. The cutoff fences that further: a row that ended at or
// after it belongs to this lifetime and is skipped. Re-running it is a no-op
// once the entries are persisted.
//
// Candidates are read as IDs in batches and loaded one at a time, so an
// upgrade over a long history never holds every row's outputs in memory.
//
// Returns how many terminals the journal accepted, and the refusals joined:
// a refused run keeps no terminal and is tried again at the next boot.
func (s *RunStore) ReconcileJournalTerminals(ctx context.Context, cutoff time.Time) (int, error) {
	if s.journal == nil {
		return 0, nil
	}
	if cutoff.IsZero() {
		cutoff = time.Now()
	}
	// Both journal probes are correlated on (workspace_id, run_id), so each
	// candidate row costs one seek into idx_journal_ws_run (the generated
	// payload.run_id column every pipeline.run.* entry carries) and the scan
	// never walks journal_entries itself, which holds every LLM call and
	// egress record. The unary + on entry_type keeps it off the planner's
	// menu: after ANALYZE SQLite otherwise prefers idx_journal_type_ts and,
	// per candidate row, walks every workspace's entries of that type.
	// TestReconcileJournalTerminals_PlanNeverScansTheJournal pins the plan.
	var (
		emitted int
		refused []error
		after   string
	)
	for {
		ids, err := s.reconcileCandidates(ctx, cutoff, after)
		if err != nil {
			return emitted, errors.Join(append(refused, err)...)
		}
		for _, id := range ids {
			rec, gerr := s.Get(ctx, id)
			if gerr != nil || rec == nil {
				refused = append(refused, fmt.Errorf("pipeline_runs: journal reconcile load %s: %w", id, gerr))
				continue
			}
			if eerr := s.emitTerminalFor(ctx, rec, settledByBootReconcile); eerr != nil {
				refused = append(refused, fmt.Errorf("pipeline_runs: journal terminal for %s: %w", id, eerr))
				continue
			}
			emitted++
		}
		if len(ids) < reconcileBatchSize {
			return emitted, errors.Join(refused...)
		}
		after = ids[len(ids)-1]
	}
}

// reconcileBatchSize bounds the IDs one reconcile query returns.
const reconcileBatchSize = 200

// reconcileCandidates returns the next IDs after the given one, in ID order.
// A run whose terminal is refused stays a candidate, so the ID cursor, not the
// shrinking result, moves the scan forward.
func (s *RunStore) reconcileCandidates(ctx context.Context, cutoff time.Time, after string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, reconcileJournalTerminalsSQL, formatRFC3339(cutoff), after, reconcileBatchSize)
	if err != nil {
		return nil, fmt.Errorf("pipeline_runs: journal reconcile scan: %w", err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("pipeline_runs: journal reconcile scan: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("pipeline_runs: journal reconcile scan: %w", err)
	}
	return ids, nil
}

// reconcileJournalTerminalsSQL selects the terminal rows that ended before the
// cutoff, have a pipeline.run.started entry and no run-level terminal.
const reconcileJournalTerminalsSQL = `SELECT id FROM pipeline_runs
WHERE status IN ('completed','failed','cancelled','interrupted')
  AND (ended_at IS NULL OR julianday(ended_at) < julianday(?))
  AND EXISTS (SELECT 1 FROM journal_entries j
              WHERE j.workspace_id = pipeline_runs.workspace_id
                AND j.run_id = pipeline_runs.id
                AND +j.entry_type = 'pipeline.run.started')
  AND NOT EXISTS (SELECT 1 FROM journal_entries j
                  WHERE j.workspace_id = pipeline_runs.workspace_id
                    AND j.run_id = pipeline_runs.id
                    AND +j.entry_type IN ` + journalTerminalTypesSQL + `)
  AND id > ?
ORDER BY id
LIMIT ?`
