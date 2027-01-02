package pipeline

// Per-workspace retention sweep for pipeline_runs (+ run_tags, which
// cascade-deletes via ON DELETE CASCADE — see migrate_consts_v122 — and
// warnings_json, which is a column on the row itself, not a separate
// table). Modeled directly on internal/memory/retention.go's
// SweepStaleVersions/SweepAllWorkspaces/StartRetentionSweeper shape.
//
// Without this sweep, run history on a long-lived self-hosted instance
// grows without bound — journal_entries has no bulk-delete sweep either,
// but pipeline_runs is the smaller, query-optimized projection this repo
// actually pages through, so it's the one that needs pruning first. See
// issue #1407.
//
// What this sweep protects, regardless of age:
//   - any run NOT in a terminal status (queued/running/waiting) — an
//     in-flight run is never eligible no matter how old started_at is;
//   - the most recent DefaultKeepLastNRunsPerPipeline runs per pipeline_id,
//     so a low-traffic pipeline's whole history doesn't vanish just
//     because its runs are old;
//   - any run referenced by a pending pipeline_waitpoint (an approval
//     still awaiting a decision must stay resolvable);
//   - any run that is the replay_of target of another run still present
//     in the table — deleting it would leave that other run's
//     provenance pointer dangling;
//   - any run that called another run still present in the table, because the
//     called run is read by the audience of its caller.
import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/quiesce"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

// DefaultRunRetentionDays is the cutoff applied when a workspace has no
// run_retention_days override (NULL or <= 0).
const DefaultRunRetentionDays = 90

// DefaultKeepLastNRunsPerPipeline is the always-keep floor per pipeline_id,
// independent of age or the configured retention window. Not currently
// per-workspace configurable — the window (run_retention_days) is the
// operator-facing knob; this floor exists so a low-traffic pipeline never
// loses its entire history to a strict window.
const DefaultKeepLastNRunsPerPipeline = 10

// runRetentionRanked numbers each workspace's runs 1..N per pipeline_id,
// newest first; runRetentionEligible is the WHERE clause both the sweep and
// CountRunRetention apply to it, so a preview cannot disagree with what the
// sweep then deletes. Arguments, in order: workspace_id (CTE), workspace_id,
// cutoff, keepLastN.
const runRetentionRanked = `
WITH ranked AS (
    SELECT id, ROW_NUMBER() OVER (
        PARTITION BY pipeline_id ORDER BY started_at DESC, id DESC
    ) AS rn
    FROM pipeline_runs
    WHERE workspace_id = ?
)`

// runRetentionNotCaller keeps a run while the row of a run it called exists: a
// called run is read by the audience of its caller. The caller goes with the
// sweep after the one that deletes the last run it called, so each kept run
// holds back at most the runs above it. triggered_by_id is indexed.
const runRetentionNotCaller = `
  AND NOT EXISTS (
      SELECT 1 FROM pipeline_runs called
      WHERE called.workspace_id = pipeline_runs.workspace_id
        AND called.triggered_by_id = pipeline_runs.id
        AND +called.triggered_via = 'call_pipeline'
  )`

const runRetentionEligible = `workspace_id = ?
  AND status IN ('completed', 'failed', 'cancelled', 'interrupted')
  AND started_at < ?
  AND id IN (SELECT id FROM ranked WHERE rn > ?)
  AND NOT EXISTS (
      SELECT 1 FROM pipeline_waitpoints wp
      WHERE wp.pipeline_run_id = pipeline_runs.id AND wp.status = 'pending'
  )
  AND id NOT IN (
      SELECT replay_of FROM pipeline_runs WHERE replay_of IS NOT NULL
  )` + runRetentionNotCaller

// runRetentionBatch is how many runs one DELETE removes. Each batch is its own
// commit, so other writers get their turn between batches.
const runRetentionBatch = 200

// runRetentionStillEligible is checked again for every listed run when its
// batch is deleted, since a run can be resumed, gain a pending approval or be
// replayed after it was listed. Two parts of the listing are not repeated:
//   - Rank. New runs only push an old one further down, and nothing but this
//     sweep deletes history, so a run past the keep floor stays past it.
//   - Replays that existed at listing time, which the listing already excluded.
//     replay_of has no index, so only runs started since are searched, through
//     the (workspace_id, started_at) index.
//
// The unary plus keeps SQLite on the primary key; otherwise it walks every
// finished run of the workspace through the (workspace_id, status) index for
// each batch.
//
// Arguments, in order: JSON array of ids, workspace_id, workspace_id, start of
// the search for new replays.
const runRetentionStillEligible = `id IN (SELECT value FROM json_each(?))
  AND +workspace_id = ?
  AND +status IN ('completed', 'failed', 'cancelled', 'interrupted')
  AND NOT EXISTS (
      SELECT 1 FROM pipeline_waitpoints wp
      WHERE wp.pipeline_run_id = pipeline_runs.id AND wp.status = 'pending'
  )
  AND id NOT IN (
      SELECT replay_of FROM pipeline_runs
      WHERE workspace_id = ? AND started_at >= ? AND replay_of IS NOT NULL
  )` + runRetentionNotCaller

// RowQuerier is what CountRunRetention reads through: a *sql.DB or a *sql.Tx.
type RowQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// CountRunRetention reports how many pipeline_runs rows SweepRunRetention
// would delete for one workspace under the given window, deleting nothing.
// retentionDays <= 0 counts nothing, because the sweep then deletes nothing.
func CountRunRetention(ctx context.Context, q RowQuerier, workspaceID string, retentionDays, keepLastN int, now time.Time) (int64, error) {
	if retentionDays <= 0 || workspaceID == "" {
		return 0, nil
	}
	if keepLastN < 0 {
		keepLastN = 0
	}
	cutoff := tsformat.Format(now.Add(-time.Duration(retentionDays) * 24 * time.Hour).UTC())
	var n int64
	if err := q.QueryRowContext(ctx, runRetentionRanked+`
SELECT COUNT(*) FROM pipeline_runs
WHERE `+runRetentionEligible, workspaceID, workspaceID, cutoff, keepLastN).Scan(&n); err != nil {
		return 0, fmt.Errorf("count pipeline_runs retention for %s: %w", workspaceID, err)
	}
	return n, nil
}

// SweepRunRetention deletes terminal pipeline_runs rows for one workspace
// older than (now - retentionDays), excluding the most recent keepLastN
// runs per pipeline_id and any run protected by a pending waitpoint or a
// surviving replay child. Returns the deleted row count.
//
// The runs are ranked and listed once, then deleted in batches. A sweep that
// stops midway returns and journals what it did delete along with the error;
// the next one lists what is left.
//
// Idempotent: re-running with the same arguments after a successful sweep
// deletes 0 rows.
func SweepRunRetention(
	ctx context.Context,
	db *sql.DB,
	emitter journal.Emitter,
	workspaceID string,
	retentionDays int,
	keepLastN int,
) (int, error) {
	if db == nil {
		return 0, errors.New("sweep pipeline_runs: db is nil")
	}
	if workspaceID == "" {
		return 0, errors.New("sweep pipeline_runs: workspace_id required")
	}
	if retentionDays <= 0 {
		return 0, nil
	}
	if keepLastN < 0 {
		keepLastN = 0
	}

	// tsformat (fixed-width, lex-sortable): cutoff is compared
	// `started_at < cutoff`, and pipeline_runs.started_at is stored via
	// tsformat. A variable-width format would mis-compare across the
	// fractional-second boundary and purge the wrong rows.
	cutoff := tsformat.Format(time.Now().Add(-time.Duration(retentionDays) * 24 * time.Hour).UTC())

	deleted, sweepErr := deleteExpiredRuns(ctx, db, workspaceID, cutoff, keepLastN)
	if sweepErr != nil {
		sweepErr = fmt.Errorf("sweep pipeline_runs for %s: %w", workspaceID, sweepErr)
	}
	if deleted == 0 || emitter == nil {
		return deleted, sweepErr
	}

	// Committed batches are gone even when ctx ended the sweep, so their record
	// must not depend on it.
	if _, emitErr := emitter.Emit(context.WithoutCancel(ctx), journal.Entry{
		WorkspaceID: workspaceID,
		Type:        journal.EntryPipelineRunsSwept,
		Severity:    journal.SeverityInfo,
		ActorType:   journal.ActorSystem,
		ActorID:     "run_retention_sweeper",
		Summary: fmt.Sprintf(
			"swept %d pipeline_runs row(s) older than %d day(s) (keeping last %d per pipeline)",
			deleted, retentionDays, keepLastN,
		),
		Payload: map[string]any{
			"workspace_id":             workspaceID,
			"deleted_count":            deleted,
			"retention_days":           retentionDays,
			"keep_last_n_per_pipeline": keepLastN,
		},
	}); emitErr != nil {
		// Journal-emit failure is operationally annoying but not fatal —
		// the rows are already gone. Log + continue, matching the memory
		// sweep's contract.
		slog.Warn("pipeline run retention sweep: journal emit failed",
			"workspace_id", workspaceID,
			"deleted", deleted,
			"err", emitErr,
		)
	}
	return deleted, sweepErr
}

// deleteExpiredRuns lists the runs past retention and deletes them batch by
// batch. The count covers the batches that committed, also on error.
func deleteExpiredRuns(ctx context.Context, db *sql.DB, workspaceID, cutoff string, keepLastN int) (int, error) {
	// An hour of slack: a run takes its started_at before its row is written,
	// and that write may have to wait for the lock.
	replaysSince := tsformat.Format(time.Now().Add(-time.Hour))
	ids, err := listExpiredRuns(ctx, db, workspaceID, cutoff, keepLastN)
	if err != nil {
		return 0, err
	}
	if len(ids) == 0 {
		return 0, nil
	}
	// Asked before anything is deleted: the audience of a run can depend on the
	// other runs of the list.
	openChats, err := chataudience.OpenStepChats(ctx, db, workspaceID, ids)
	if err != nil {
		return 0, err
	}
	deleted := 0
	for batch := range slices.Chunk(ids, runRetentionBatch) {
		// An instance backup waiting for writers to drain goes first.
		if err := quiesce.Yield(ctx); err != nil {
			return deleted, err
		}
		idsJSON, err := json.Marshal(batch)
		if err != nil {
			return deleted, err
		}
		batchChats := []string{}
		for _, id := range batch {
			batchChats = append(batchChats, openChats[id]...)
		}
		chatsJSON, err := json.Marshal(batchChats)
		if err != nil {
			return deleted, err
		}
		n, err := deleteRunBatch(ctx, db, workspaceID, string(idsJSON), replaysSince, string(chatsJSON))
		if err != nil {
			return deleted, err
		}
		deleted += n
	}
	return deleted, nil
}

// deleteRunBatch deletes one batch. The chats of its steps lose their run by
// the foreign key; those that belonged to the workspace lose the step's name too, so the
// work handed on from them stays readable (chataudience.OpenStepChats). Inbox
// items keep where their text came from (chataudience.KeepInboxOrigins).
func deleteRunBatch(ctx context.Context, db *sql.DB, workspaceID, idsJSON, replaysSince, openChatsJSON string) (int, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := chataudience.KeepInboxOrigins(ctx, tx, workspaceID, idsJSON); err != nil {
		return 0, err
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM pipeline_runs WHERE `+runRetentionStillEligible,
		idsJSON, workspaceID, workspaceID, replaysSince)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE chats SET pipeline_step_id=''
WHERE id IN (SELECT value FROM json_each(?)) AND pipeline_run_id IS NULL AND pipeline_step_id IS NOT NULL`, openChatsJSON); err != nil {
		return 0, err
	}
	return int(n), tx.Commit()
}

// listExpiredRuns returns the ids CountRunRetention counts.
func listExpiredRuns(ctx context.Context, db *sql.DB, workspaceID, cutoff string, keepLastN int) ([]string, error) {
	rows, err := db.QueryContext(ctx, runRetentionRanked+`
SELECT id FROM pipeline_runs
WHERE `+runRetentionEligible+`
ORDER BY started_at, id`, workspaceID, workspaceID, cutoff, keepLastN)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// SweepAllWorkspacesRunRetention enumerates every workspace and runs
// SweepRunRetention against each with that workspace's configured window
// (workspaces.run_retention_days; NULL or <= 0 falls back to
// DefaultRunRetentionDays). keepLastN is currently a single value applied
// to every workspace (DefaultKeepLastNRunsPerPipeline in production).
//
// Errors are accumulated with errors.Join so one bad workspace doesn't
// stop the sweep for the rest.
func SweepAllWorkspacesRunRetention(ctx context.Context, db *sql.DB, emitter journal.Emitter, keepLastN int) error {
	// Never delete under an instance backup's consistent copy: the whole sweep
	// is a writer in the quiet window's barrier, and it yields between
	// workspaces so a backup's drain never waits on it.
	wr, err := quiesce.EnterWait(ctx)
	if err != nil {
		return err
	}
	defer wr.Leave()
	ctx = wr.Context()
	if db == nil {
		return errors.New("sweep all workspaces (runs): db is nil")
	}
	rows, err := db.QueryContext(ctx, `SELECT id, run_retention_days FROM workspaces`)
	if err != nil {
		return fmt.Errorf("list workspaces: %w", err)
	}
	defer rows.Close()

	type wsEntry struct {
		ID        string
		Retention int
	}
	var entries []wsEntry
	for rows.Next() {
		var id string
		var retention sql.NullInt64
		if scanErr := rows.Scan(&id, &retention); scanErr != nil {
			return fmt.Errorf("scan workspace row: %w", scanErr)
		}
		days := DefaultRunRetentionDays
		if retention.Valid && retention.Int64 > 0 {
			days = int(retention.Int64)
		}
		entries = append(entries, wsEntry{ID: id, Retention: days})
	}
	if rowsErr := rows.Err(); rowsErr != nil {
		return fmt.Errorf("iterate workspaces: %w", rowsErr)
	}

	var errs []error
	for _, e := range entries {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		if yieldErr := wr.Yield(ctx); yieldErr != nil {
			return yieldErr
		}
		if _, sweepErr := SweepRunRetention(ctx, db, emitter, e.ID, e.Retention, keepLastN); sweepErr != nil {
			errs = append(errs, fmt.Errorf("workspace %s: %w", e.ID, sweepErr))
		}
	}
	return errors.Join(errs...)
}

// StartRunRetentionSweeper launches a background goroutine that fires
// SweepAllWorkspacesRunRetention every `interval`, with an immediate first
// sweep so a freshly started server doesn't wait a full day. Mirrors
// memory.StartRetentionSweeper's shape. interval <= 0 falls back to 24h.
func StartRunRetentionSweeper(
	ctx context.Context,
	db *sql.DB,
	emitter journal.Emitter,
	interval time.Duration,
) {
	if interval <= 0 {
		interval = 24 * time.Hour
	}
	go func() {
		if err := SweepAllWorkspacesRunRetention(ctx, db, emitter, DefaultKeepLastNRunsPerPipeline); err != nil {
			slog.Warn("pipeline run retention sweeper: initial sweep failed", "err", err)
		}
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if err := SweepAllWorkspacesRunRetention(ctx, db, emitter, DefaultKeepLastNRunsPerPipeline); err != nil {
					slog.Warn("pipeline run retention sweeper: tick failed", "err", err)
				}
			}
		}
	}()
}
