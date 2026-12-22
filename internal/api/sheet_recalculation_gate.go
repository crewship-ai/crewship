package api

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"time"

	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/mooring"
	"github.com/crewship-ai/crewship/internal/sheetresults"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

// While a Sheet's current file has no usable formula results, nobody may change
// it and an agent may not read it: an editor would calculate from the results
// the file has and save a wrong total. Reading, history and download stay open
// to people.

// sheetNotCalculated is the refusal for such a Sheet.
type sheetNotCalculated struct {
	State  string // pending, incomplete or failed
	Reason string // why there is no result; see message
	Cell   string // the first formula without one, when known
}

func (e *sheetNotCalculated) Error() string { return "Sheet results are not calculated: " + e.State }

func (e *sheetNotCalculated) calculating() bool { return e.State == "pending" && e.Reason == "" }

// message is what a person reads.
func (e *sheetNotCalculated) message() string {
	switch {
	case e.calculating():
		return "Crewship is calculating this Sheet. You can edit it when that is done."
	case e.Reason == "engine_off":
		return "This Sheet needs to be calculated before it can be edited, and Sheets are turned off or not installed on this server. Ask an administrator."
	case e.Reason == "functions":
		return "Crewship cannot calculate " + e.Cell + ", so totals in this Sheet could be wrong. You can download the file and edit it in Excel."
	case e.Reason == "timeout":
		return "This Sheet took too long to calculate, so it cannot be edited here. You can download the file."
	case e.Reason == "storage":
		return "There is not enough storage to save the calculated Sheet, so it cannot be edited yet."
	}
	return "Crewship could not calculate this Sheet, so it cannot be edited here. You can download the file."
}

func (e *sheetNotCalculated) agentReason() string {
	if e.calculating() {
		return CraftSheetReasonCalculating
	}
	return CraftSheetReasonNotCalculated
}

func replySheetNotCalculated(w http.ResponseWriter, e *sheetNotCalculated) {
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusConflict, map[string]string{"error": e.message(), "code": e.agentReason(), "reason": e.agentReason(), "cell": e.Cell})
}

// sheetResultsKnown reads what is recorded about the current file. known is
// false when the file was never checked; that is not a healthy one.
func sheetResultsKnown(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, scope mooring.EditLeaseScope) (refusal *sheetNotCalculated, known bool, err error) {
	var state, reason, cell sql.NullString
	err = q.QueryRowContext(ctx, `SELECT r.state,r.reason,r.cell`+sheetHeadFrom+`
		LEFT JOIN sheet_recalculations r ON r.page_id=h.page_id AND r.source_sha256=b.hash`+sheetHeadWhere+` AND h.page_id=? AND h.workspace_id=?`,
		scope.ArtifactID, scope.WorkspaceID).Scan(&state, &reason, &cell)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, true, nil // not a workbook
	}
	if err != nil || !state.Valid {
		return nil, false, err
	}
	if state.String == "current" {
		return nil, true, nil
	}
	return &sheetNotCalculated{State: state.String, Reason: reason.String, Cell: cell.String}, true, nil
}

// gate checks a Sheet before somebody starts to change it, or an agent reads
// it. A file nobody checked yet is checked here: a request can be lost to a
// full queue or a restart, so a missing record never counts as healthy. The
// error is a *sheetNotCalculated, or a fault.
func (p *sheetRecalculations) gate(ctx context.Context, scope mooring.EditLeaseScope) error {
	if p == nil {
		return nil
	}
	refusal, known, err := sheetResultsKnown(ctx, p.db, scope)
	if err != nil {
		return err
	}
	if !known {
		if refusal, err = p.check(ctx, scope); err != nil {
			return err
		}
	}
	if refusal == nil {
		return nil
	}
	if refusal.State == "pending" {
		if !p.available(ctx) {
			refusal.Reason = "engine_off"
			return refusal
		}
		p.request(scope) // wakes the worker
	}
	return refusal
}

// fence is gate inside a transaction that changes the Sheet: what is recorded
// decides, nothing is checked anew. The version the transaction itself writes
// has no record yet.
func (p *sheetRecalculations) fence(ctx context.Context, tx *sql.Tx, scope mooring.EditLeaseScope) error {
	if p == nil {
		return nil
	}
	refusal, _, err := sheetResultsKnown(ctx, tx, scope)
	if err != nil {
		return err
	}
	if refusal != nil {
		return refusal
	}
	return nil
}

// available reports whether this server can calculate a Sheet now.
func (p *sheetRecalculations) available(ctx context.Context) bool {
	_, ok := p.d.application(craftapps.Sheet)
	profile, known := p.d.profile(craftapps.Sheet)
	return p.calculate != nil && ok && known && profile.Workbook && p.d.human.apps.allows(ctx, craftapps.Sheet, craftapps.OpContinue)
}

// check looks at a file without a record and writes one.
func (p *sheetRecalculations) check(ctx context.Context, scope mooring.EditLeaseScope) (*sheetNotCalculated, error) {
	select {
	case p.checks <- struct{}{}:
		defer func() { <-p.checks }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	// Somebody else may have checked it while this waited.
	if refusal, known, err := sheetResultsKnown(ctx, p.db, scope); err != nil || known {
		return refusal, err
	}
	var hash string
	var file []byte
	err := p.db.QueryRowContext(ctx, `SELECT b.hash,b.content`+sheetHeadFile+` AND h.page_id=? AND h.workspace_id=?`, scope.ArtifactID, scope.WorkspaceID).Scan(&hash, &file)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	state, reason := "current", ""
	report, err := sheetresults.Scan(file)
	switch {
	case err != nil:
		state, reason = "failed", "unreadable"
	case report.Needed():
		state = "pending"
	}
	now := tsformat.Format(time.Now())
	if _, err = p.db.ExecContext(ctx, `INSERT INTO sheet_recalculations(page_id,source_sha256,workspace_id,state,reason,created_at,updated_at) VALUES(?,?,?,?,?,?,?) ON CONFLICT DO NOTHING`,
		scope.ArtifactID, hash, scope.WorkspaceID, state, reason, now, now); err != nil {
		return nil, err
	}
	if state == "current" {
		return nil, nil
	}
	return &sheetNotCalculated{State: state, Reason: reason}, nil
}

// sheetGate is gate for the agent paths: the reason an agent gets, or "".
func (m *craftNativeAgentManager) sheetGate(ctx context.Context, e *craftNativeAgentEntry) (string, error) {
	if m.documents == nil || e.grant.Application != craftapps.Sheet {
		return "", nil
	}
	err := m.documents.recalculations.gate(ctx, e.grant.Scope)
	var refusal *sheetNotCalculated
	if errors.As(err, &refusal) {
		return refusal.agentReason(), err
	}
	if err != nil {
		return CraftSheetReasonEngineFailed, err
	}
	return "", nil
}
