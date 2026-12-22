package api

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/crewship-ai/crewship/internal/mooring"
	"github.com/crewship-ai/crewship/internal/sheetresults"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

// Restoring a version and importing a file put another file in place of the
// current one. Nothing is calculated from the results of the file they replace,
// so they are allowed over one that could not be calculated: that is the way
// out of it. The new file starts as pending, written with the new version, and
// whoever saves next meets the ordinary rules again.

type sheetReplacementKey struct{}

// sheetReplacement travels in the context of one such request.
type sheetReplacement struct {
	// engine: this server can calculate a Sheet, so a pending one will finish.
	// Read before the transaction, see mayDecide.
	engine bool
	// written is the transaction that already holds the new file. Its rights are
	// checked once more before it commits, and by then the new file is current.
	written *sql.Tx
}

// refuses reports whether the current file stands in the way: only while it is
// being calculated, which ends by itself.
func (r *sheetReplacement) refuses(found *sheetNotCalculated) bool {
	return found != nil && !found.Confirmed && found.calculating() && r.engine
}

// replacing admits a request that replaces the current file and returns the
// context it has to run with. Rights and the edit lease are checked by the
// store, as for every write.
func (p *sheetRecalculations) replacing(ctx context.Context, scope mooring.EditLeaseScope, by sheetPerson) (context.Context, error) {
	if p == nil {
		return ctx, nil
	}
	found, record, err := sheetResults(ctx, p.db, scope, 0, by, sheetToEdit)
	if err == nil && record == sheetRecordNone {
		found, err = p.check(ctx, scope, 0)
	}
	if err != nil {
		return ctx, err
	}
	r := &sheetReplacement{engine: p.available(ctx)}
	if r.refuses(found) {
		p.request(scope)
		found.replacing = true
		return ctx, found
	}
	return context.WithValue(ctx, sheetReplacementKey{}, r), nil
}

// recordSheetReplacement makes the file of the version just written wait to be
// checked. What is known about the same file from before stays known; a
// calculation of it that failed is tried again.
func recordSheetReplacement(ctx context.Context, tx *sql.Tx, scope mooring.EditLeaseScope, version int64) error {
	r, _ := ctx.Value(sheetReplacementKey{}).(*sheetReplacement)
	if r == nil {
		return nil
	}
	now := tsformat.Format(time.Now())
	if _, err := tx.ExecContext(ctx, `INSERT INTO sheet_recalculations(page_id,source_sha256,workspace_id,created_at,updated_at)
		SELECT h.page_id,json_extract(f.value,'$.hash'),h.workspace_id,?,?`+sheetVersionFrom+sheetHeadWhere+` AND h.page_id=? AND h.workspace_id=?
		ON CONFLICT(page_id,source_sha256) DO UPDATE SET state='pending',reason='',attempts=0,created_at=excluded.created_at,updated_at=excluded.updated_at
		WHERE sheet_recalculations.state='failed' OR sheet_recalculations.reason='`+sheetUnchecked+`'`,
		now, now, version, scope.ArtifactID, scope.WorkspaceID); err != nil {
		return err
	}
	r.written = tx
	return nil
}

// replaced checks a file that was just put in place of another one, before the
// answer, so the editor that did it can go on when the file is healthy. It
// reports whether it can; if not, the worker goes on from the record.
func (p *sheetRecalculations) replaced(ctx context.Context, scope mooring.EditLeaseScope) bool {
	if p == nil {
		return true
	}
	err := p.settle(ctx, scope)
	if err == nil {
		err = p.gate(ctx, scope, sheetPerson{})
	}
	if err == nil {
		return true
	}
	p.request(scope)
	var refusal *sheetNotCalculated
	if !errors.As(err, &refusal) {
		p.logger.Warn("Sheet recalculation check", "error", err)
	}
	return false
}

// settle looks at a pending current file and clears it when there is nothing to
// calculate. A file with formulas nobody could calculate waits for the worker:
// nothing in the file says so.
func (p *sheetRecalculations) settle(ctx context.Context, scope mooring.EditLeaseScope) error {
	select {
	case p.checks <- struct{}{}:
		defer func() { <-p.checks }()
	case <-ctx.Done():
		return ctx.Err()
	}
	var hash string
	var file []byte
	err := p.db.QueryRowContext(ctx, `SELECT b.hash,b.content`+sheetHeadFrom+`
		JOIN sheet_recalculations r ON r.page_id=h.page_id AND r.source_sha256=b.hash AND r.state='pending' AND r.cells='[]'`+sheetHeadWhere+` AND h.page_id=? AND h.workspace_id=?`,
		scope.ArtifactID, scope.WorkspaceID).Scan(&hash, &file)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	report, err := sheetresults.Scan(file)
	if err != nil || report.Needed() {
		return nil // the worker records why
	}
	return p.exec(ctx, `UPDATE sheet_recalculations SET state='current',reason='',updated_at=? WHERE page_id=? AND source_sha256=? AND state='pending' AND cells='[]'`,
		tsformat.Format(time.Now()), scope.ArtifactID, hash)
}
