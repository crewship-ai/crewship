package pipeline

import (
	"context"
	"database/sql"
	"fmt"
)

const startPhasePreHooks = "pre_hooks"

// The row and phase become visible together. A missing row therefore proves
// that neither setup hooks nor the body passed the durable start boundary.
// admit answers in the same transaction whether the run may start.
func (s *RunStore) insertBeforeHooks(ctx context.Context, record *RunRecord, in *RunInput, admit func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return NewStartCheckFailed(err) // Nothing is written yet.
	}
	defer tx.Rollback()
	if err := admit(tx); err != nil {
		return err
	}
	if err := s.insert(ctx, tx, record); err != nil {
		return err
	}
	// Older queued occurrences may lack due_at. A one-time start names
	// its own pending row as the trigger, while a cron names its schedule.
	queuedCron := in.cronOrigin.pendingID != "" && in.cronOrigin.pendingID != record.TriggeredByID
	if record.TriggeredVia == TriggeredViaSchedule && (in.ArtifactScheduleID != "" || record.DueAt != nil || queuedCron) && record.ReplayOf == "" {
		if err := in.cronOrigin.record(ctx, tx, "routine", record.ID, record.WorkspaceID, record.TriggeredByID); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE pipeline_runs SET start_phase=? WHERE id=?`, startPhasePreHooks, record.ID); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *RunStore) startPhase(ctx context.Context, runID string) (string, error) {
	var phase sql.NullString
	err := s.db.QueryRowContext(ctx, `SELECT start_phase FROM pipeline_runs WHERE id=?`, runID).Scan(&phase)
	return phase.String, err
}

func (s *RunStore) enterBody(ctx context.Context, runID string) error {
	result, err := s.db.ExecContext(ctx, `UPDATE pipeline_runs SET start_phase='body' WHERE id=? AND start_phase='pre_hooks' AND status='running'`, runID)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return fmt.Errorf("routine %s cannot enter body: durable start is no longer active", runID)
	}
	return nil
}
