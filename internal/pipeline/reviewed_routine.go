package pipeline

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// ReviewedRoutine is the routine a right was checked against. The write that
// follows compares it inside its own transaction, so a routine that became
// live, changed its steps or moved to another crew in between is not written on
// the strength of the older check.
type ReviewedRoutine struct{ live *Pipeline }

// ReviewedAs names the routine that was read, nil when there was none.
func ReviewedAs(live *Pipeline) *ReviewedRoutine { return &ReviewedRoutine{live: live} }

func (r *ReviewedRoutine) unchanged(ctx context.Context, tx *sql.Tx, id string) error {
	var status, crew, definition string
	err := tx.QueryRowContext(ctx, `SELECT COALESCE(status, 'active'), COALESCE(author_crew_id, ''), definition_json
		FROM pipelines WHERE id = ? AND deleted_at IS NULL`, id).Scan(&status, &crew, &definition)
	if errors.Is(err, sql.ErrNoRows) {
		if r.live == nil {
			return nil
		}
		return ErrRoutineChanged
	}
	if err != nil {
		return fmt.Errorf("pipeline: read reviewed routine: %w", err)
	}
	if r.live == nil || r.live.ID != id || r.live.Status != status || r.live.AuthorCrewID != crew || r.live.DefinitionJSON != definition {
		return ErrRoutineChanged
	}
	return nil
}
