package api

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// An agent that works for a person reaches no more than that person. This is
// the one place that decides it for work a person started or asked for: a
// chat, work handed on from it, and a routine they started. Who the person is
// comes from the run's own record (internal/runauthority).

// runPersonMay reports whether the person may read this page now, or edit it,
// as an ordinary member: access held only through the ADMIN or OWNER role does
// not pass to an agent. live is false for a person who left, is suspended or
// is restricted.
func (h *PageHandler) runPersonMay(ctx context.Context, workspace, person string, rec *pageRecord, edit bool) (may, live bool, err error) {
	if person == "" {
		return false, false, nil
	}
	if _, err = h.liveContentHumanRole(ctx, workspace, person); errors.Is(err, sql.ErrNoRows) {
		return false, false, nil
	} else if err != nil {
		return false, false, err
	}
	if edit {
		may, err = h.delegableEdit(ctx, workspace, person, rec)
		return may, true, err
	}
	viewer, err := h.delegableViewer(ctx, workspace, person)
	if err != nil {
		return false, true, err
	}
	may, err = h.delegableRead(ctx, workspace, rec.ID, viewer)
	return may, true, err
}

// routineStarterMay is runPersonMay for the person who started the routine of
// this run. One whose access was revoked since the routine started lends
// nothing.
func (h *PageHandler) routineStarterMay(ctx context.Context, workspace, run, person string, rec *pageRecord, edit bool) (may, live bool, err error) {
	var started string
	var revoked sql.NullString
	err = h.pageAuthReader(ctx).QueryRowContext(ctx, `SELECT COALESCE((SELECT p.started_at FROM pipeline_runs p WHERE json_valid(s.payload) AND p.id=json_extract(s.payload,'$.metadata.pipeline_run_id') AND p.workspace_id=s.workspace_id),s.ts),u.access_revoked_at FROM journal_entries s JOIN users u ON u.id=? WHERE s.trace_id=? AND s.workspace_id=? AND s.entry_type='run.started'`, person, run, workspace).Scan(&started, &revoked)
	if errors.Is(err, sql.ErrNoRows) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	if revoked.Valid {
		at, e1 := time.Parse(time.RFC3339Nano, revoked.String) // tsformat:allow: comparing two stored instants; nothing is written
		since, e2 := time.Parse(time.RFC3339Nano, started)     // tsformat:allow: comparing two stored instants; nothing is written
		if e1 != nil || e2 != nil || !at.Before(since) {
			return false, false, nil
		}
	}
	return h.runPersonMay(ctx, workspace, person, rec, edit)
}
