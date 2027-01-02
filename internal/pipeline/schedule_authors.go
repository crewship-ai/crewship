package pipeline

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// Read together with the inputs. Keep values rather than pointers so a later
// choice of version cannot change the snapshot we compare against.
type cronSnapshot struct {
	founder, editor sql.NullString
	target, inputs  string
	version         sql.NullInt64
}

type cronOrigin struct {
	cronSnapshot
	pendingID string
	changed   bool
}

// WithScheduleOrigin carries the authors and inputs read by Run now to admission.
func (in RunInput) WithScheduleOrigin(s *Schedule) RunInput {
	in.cronOrigin = s.authors
	return in
}

// Check both when choosing a version and in the transaction accepting the
// work. A change seen at either point makes the contributors uncertain, even
// if someone restores the old values before the run is inserted.
func (a *cronOrigin) compare(ctx context.Context, tx *sql.Tx, workspace, schedule string) (cronSnapshot, error) {
	var current cronSnapshot
	err := tx.QueryRowContext(ctx, `SELECT s.target_pipeline_id,s.inputs_json,s.target_pipeline_version,t.founder_user_id,t.editor_user_id
		FROM pipeline_schedules s LEFT JOIN trigger_authors t ON t.kind='routine_schedule'
		  AND t.trigger_id=s.id AND t.workspace_id=s.workspace_id
		WHERE s.workspace_id=? AND s.id=? AND s.deleted_at IS NULL`, workspace, schedule).Scan(
		&current.target, &current.inputs, &current.version, &current.founder, &current.editor)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return current, err
	}
	a.changed = a.changed || err != nil || current != a.cronSnapshot
	return current, nil
}

func (a *cronOrigin) schedulePin(ctx context.Context, tx *sql.Tx, workspace, schedule, target string) (*int, error) {
	current, err := a.compare(ctx, tx, workspace, schedule)
	if err != nil {
		return nil, err
	}
	if current.target != target {
		return nil, ErrScheduleTargetChanged
	}
	if !current.version.Valid {
		return nil, nil
	}
	pin := int(current.version.Int64)
	return &pin, nil
}

// The insert trigger copies the current authors. Keep that copy only for an
// unchanged schedule. A queued start inherits the accepted copy even when the
// later fired_run_id link fails.
func (a cronOrigin) record(ctx context.Context, tx *sql.Tx, runKind, ref, workspace, schedule string) error {
	if a.pendingID == "" {
		if _, err := a.compare(ctx, tx, workspace, schedule); err != nil {
			return fmt.Errorf("compare accepted schedule: %w", err)
		}
		if !a.changed {
			return nil
		}
		_, err := tx.ExecContext(ctx, `UPDATE run_trigger_authors SET founder_user_id=NULL,editor_user_id=NULL
		WHERE run_kind=? AND run_ref=? AND workspace_id=?`, runKind, ref, workspace)
		if err != nil {
			return fmt.Errorf("clear uncertain schedule authors: %w", err)
		}
		return nil
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM run_trigger_authors
		WHERE run_kind='routine' AND run_ref=? AND workspace_id=?`, ref, workspace); err != nil {
		return fmt.Errorf("clear current schedule authors: %w", err)
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO run_trigger_authors
		(run_kind,run_ref,workspace_id,kind,trigger_id,founder_user_id,editor_user_id)
		SELECT 'routine',?,workspace_id,kind,trigger_id,founder_user_id,editor_user_id
		FROM run_trigger_authors WHERE run_kind='pending' AND run_ref=? AND workspace_id=? AND kind='routine_schedule' AND trigger_id=?`, ref, a.pendingID, workspace, schedule)
	if err != nil {
		return fmt.Errorf("record accepted schedule authors: %w", err)
	}
	return nil
}
