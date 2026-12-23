package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/mooring"
	"github.com/crewship-ai/crewship/internal/sheetresults"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

// While a Sheet's current file has no usable formula results, nobody may change
// it and an agent may not read it: an editor would calculate from the results
// the file has and save a wrong total. Reading, history and download stay open
// to people. Where Crewship does not know a function, a person who may edit the
// Sheet can decide to edit it anyway, and its owner to share it; the warning
// stays, and an agent may only read it. A calculation that did not finish leaves
// nothing to decide: the person tries again or downloads the file.

const (
	auditActionSheetEditAnyway      = "artifact.sheet_edit_anyway"
	auditActionSheetShareAnyway     = "artifact.sheet_share_anyway"
	auditActionSheetCalculateSigned = "artifact.sheet_calculate_signed"
	// What a person's decision is for.
	sheetToEdit  = "edit"
	sheetToShare = "share"
	// sheetEarlierVersion marks a version that was shared without its results
	// and is not the current one, so it is never calculated.
	sheetEarlierVersion = "earlier_version"
	// sheetUnchecked marks a current file that was saved from a calculated one
	// and not looked at itself. Editing goes on; the next gate checks it.
	sheetUnchecked = "unchecked"
	// sheetSigned marks a digitally signed file without usable results. It is
	// not calculated by itself, because that would end its signature.
	sheetSigned = "signed"
	// sheetAsked marks a pending file whose calculation a person asked for, so
	// a signature does not stop it.
	sheetAsked = "asked"
	// sheetForeign marks a file with every result where some come from functions
	// only another program knows. They are right until somebody edits it here.
	sheetForeign = "foreign"
	// sheetAccepted marks a pending file a person decided to edit although it
	// calls such functions, or holds no result for some formulas. Only then do
	// its formulas get to show #NAME?, or whatever the engine answers.
	sheetAccepted = "accepted"
)

// sheetNotCalculated is what is known about a file without usable results. As
// an error it is the refusal to change such a Sheet.
type sheetNotCalculated struct {
	State  string   // pending, incomplete or failed
	Reason string   // why there is no result; see message
	Cells  []string // the formulas without one, when known
	Kept   int      // how many there are; Cells may name fewer
	// Unknown names the first formula with a function nobody here knows, while
	// the file holds another result for it than #NAME?.
	Unknown string
	// again: the current file counted as an earlier version, which is never
	// calculated. It is pending once somebody asks for it.
	again bool
	// replacing: refused a restore or an import, which waits only for this.
	replacing bool
	// Confirmed: this person, in this editor, decided to go on although this is so.
	Confirmed bool
}

// sheetPerson is who a decision belongs to: a person in one editor. The zero
// value is an agent, or anybody else who never decided anything.
type sheetPerson struct{ user, editor string }

func sheetPersonOf(entry *craftNativeSession) sheetPerson {
	return sheetPerson{user: entry.source.UserID, editor: entry.editorID()}
}

func (e *sheetNotCalculated) Error() string { return "Sheet results are not calculated: " + e.State }

func (e *sheetNotCalculated) calculating() bool {
	return e.State == "pending" && (e.Reason == "" || e.Reason == sheetAsked || e.Reason == sheetAccepted)
}

// signed: only a person's decision starts the calculation.
func (e *sheetNotCalculated) signed() bool { return e.State == "failed" && e.Reason == sheetSigned }

// mayRetry: another calculation could end differently.
func (e *sheetNotCalculated) mayRetry() bool {
	switch e.Reason {
	case "timeout", "engine", "attempts", "storage":
		return e.State == "failed"
	}
	return false
}

// mayConfirm: everything is calculated but the formulas named here, so a
// person can judge what is in doubt.
func (e *sheetNotCalculated) mayConfirm() bool {
	return e.State == "incomplete" && (e.Reason == "functions" || e.foreign())
}

// foreign: the results are those of the program that made the file.
func (e *sheetNotCalculated) foreign() bool { return e.Reason == sheetForeign }

// unknown is what a person has to know before they edit such a Sheet.
func (e *sheetNotCalculated) unknown() string {
	what := e.Unknown
	switch more := e.Kept - 1; {
	case more == 1:
		what += " and 1 more cell"
	case more > 1:
		what += fmt.Sprintf(" and %d more cells", more)
	}
	return "This workbook uses functions Crewship can't calculate: " + what + "."
}

// formulas names the formulas without a result: "Sheet1!C5 and 2 more cells".
func (e *sheetNotCalculated) formulas() string {
	if len(e.Cells) == 0 {
		return "some cells"
	}
	switch more := max(e.Kept, len(e.Cells)) - 1; more {
	case 0:
		return e.Cells[0]
	case 1:
		return e.Cells[0] + " and 1 more cell"
	default:
		return fmt.Sprintf("%s and %d more cells", e.Cells[0], more)
	}
}

// message is what a person reads.
func (e *sheetNotCalculated) message() string {
	switch {
	case e.calculating() && e.replacing:
		return "Calculating this Sheet. Try again in a moment, when that is done."
	case e.calculating() && !e.Confirmed:
		return "Calculating this Sheet. You can edit it when that is done."
	case e.Reason == "engine_off":
		return "This Sheet has to be calculated before it can be edited, but Sheets are turned off on this server. Ask an administrator."
	case e.mayConfirm() && e.Unknown != "":
		return e.unknown() + " If you edit it here, those cells and the totals that use them will show #NAME? or a result without them. The file as it is now stays in the version history."
	case len(e.Cells) > 0:
		return "Crewship cannot calculate " + e.formulas() + ". Cells that use it may show wrong results."
	case e.Reason == "storage":
		return "There is not enough storage to save the calculated Sheet."
	case e.Reason == "unreadable", e.Reason == "invalid":
		return "Crewship cannot calculate this Sheet, so it cannot be edited here. You can download it."
	case e.signed():
		return "This workbook is digitally signed and some of its formulas have no result. Calculating it saves a new version whose signature is no longer valid. The signed file stays as it is, and you can download it."
	case e.Reason == sheetEarlierVersion:
		return "Some totals in this version may be missing or wrong."
	}
	return "Crewship could not calculate this Sheet. Its totals may be wrong."
}

func (e *sheetNotCalculated) agentReason() string {
	if e.calculating() {
		return CraftSheetReasonCalculating
	}
	return CraftSheetReasonNotCalculated
}

// agentWarning goes with every answer about a Sheet with such formulas.
func (e *sheetNotCalculated) agentWarning() string {
	return e.agentFileWarning() + " You can read it, but not change it or propose a change."
}

// agentFileWarning goes with the Sheet as a file.
func (e *sheetNotCalculated) agentFileWarning() string {
	if e.foreign() {
		return e.unknown() + " Their results come from the program that made the file, and Crewship did not check them. Say so whenever you report one of them."
	}
	what := "Crewship could not calculate this Sheet, so any result in it may be wrong."
	if e.signed() {
		what = "This workbook is digitally signed, so Crewship did not calculate it, and results in it may be missing or wrong."
	} else if len(e.Cells) > 0 {
		what = "Crewship cannot calculate " + e.formulas() + ". The results of cells that use it may be wrong."
	}
	return what + " Say so whenever you report a result from this Sheet."
}

func replySheetNotCalculated(w http.ResponseWriter, e *sheetNotCalculated) {
	w.Header().Set("Cache-Control", "no-store")
	out := map[string]string{"error": e.message(), "code": e.agentReason(), "reason": e.agentReason()}
	if len(e.Cells) > 0 {
		out["cell"] = e.Cells[0]
	}
	writeJSON(w, http.StatusConflict, out)
}

type sheetQuery interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// sheetResultsKnown reads what is recorded about a version's file; version 0 is
// the current one. known is false when the file was never checked; that is not
// a healthy one. A healthy or a foreign one gives nil.
func sheetResultsKnown(ctx context.Context, q sheetQuery, scope mooring.EditLeaseScope, version int64) (found *sheetNotCalculated, known bool, err error) {
	return sheetResultsFor(ctx, q, scope, version, sheetPerson{}, sheetToEdit)
}

// sheetResultsFor is sheetResultsKnown with what the person decided.
func sheetResultsFor(ctx context.Context, q sheetQuery, scope mooring.EditLeaseScope, version int64, by sheetPerson, purpose string) (found *sheetNotCalculated, known bool, err error) {
	found, record, err := sheetResults(ctx, q, scope, version, by, purpose)
	return found, record == sheetRecordChecked, err
}

type sheetRecord int

const (
	sheetRecordNone      sheetRecord = iota // nothing is known about the file
	sheetRecordUnchecked                    // see sheetUnchecked
	sheetRecordChecked
)

func sheetResults(ctx context.Context, q sheetQuery, scope mooring.EditLeaseScope, version int64, by sheetPerson, purpose string) (found *sheetNotCalculated, record sheetRecord, err error) {
	var state, reason, cells, unknown, seenCells sql.NullString
	var kept, seenKept sql.NullInt64
	var current bool
	err = q.QueryRowContext(ctx, `SELECT r.state,r.reason,r.cells,r.kept,r.unknown,c.cells,c.kept,v.version=h.latest_version`+sheetVersionFrom+`
		LEFT JOIN sheet_recalculations r ON r.page_id=h.page_id AND r.source_sha256=json_extract(f.value,'$.hash')
		LEFT JOIN sheet_calculation_confirmations c ON c.page_id=h.page_id AND c.workspace_id=h.workspace_id AND c.source_sha256=json_extract(f.value,'$.hash')
			AND c.user_id=? AND c.editor=? AND c.purpose=? AND c.version=v.version`+sheetHeadWhere+` AND h.page_id=? AND h.workspace_id=?`,
		version, by.user, by.editor, purpose, scope.ArtifactID, scope.WorkspaceID).Scan(&state, &reason, &cells, &kept, &unknown, &seenCells, &seenKept, &current)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, sheetRecordChecked, nil // not a workbook
	}
	if err != nil || !state.Valid {
		return nil, sheetRecordNone, err
	}
	if state.String == "current" {
		if reason.String == sheetUnchecked {
			return nil, sheetRecordUnchecked, nil
		}
		return nil, sheetRecordChecked, nil
	}
	if found, err = sheetRecorded(state.String, reason.String, cells.String, int(kept.Int64), current); err != nil {
		return nil, sheetRecordNone, err
	}
	found.Unknown = unknown.String
	// With Unknown, nothing is saved before its formulas show #NAME?, whatever
	// the person decided, nor while an accepted file is prepared for editing.
	// Sharing changes nothing.
	if seenCells.Valid && (found.Unknown == "" && reason.String != sheetAccepted || purpose == sheetToShare) {
		var seen []string
		if err := json.Unmarshal([]byte(seenCells.String), &seen); err != nil {
			return nil, sheetRecordNone, err
		}
		found.Confirmed = found.confirmedBy(seen, int(seenKept.Int64)) && (purpose == sheetToEdit || found.mayConfirm())
	}
	return found, sheetRecordChecked, nil
}

// sheetRecorded is what a record of a file without usable results says about a
// version with that file.
func sheetRecorded(state, reason, cells string, kept int, current bool) (*sheetNotCalculated, error) {
	found := &sheetNotCalculated{State: state, Reason: reason, Kept: kept}
	if err := json.Unmarshal([]byte(cells), &found.Cells); err != nil {
		return nil, err
	}
	if !current && (found.State == "pending" || found.signed()) {
		// Only the current file is calculated; this one was replaced before that.
		found.State, found.Reason = "failed", sheetEarlierVersion
	} else if current && found.State == "failed" && found.Reason == sheetEarlierVersion {
		found.State, found.Reason, found.again = "pending", "", true
	}
	return found, nil
}

// confirmedBy reports whether a person who was shown cells was shown all of
// this. A file saved from a confirmed one waits to be calculated again with the
// cells of the file before it.
func (e *sheetNotCalculated) confirmedBy(cells []string, kept int) bool {
	if !e.mayConfirm() && (e.State != "pending" || len(e.Cells) == 0) || e.Kept > kept {
		return false
	}
	seen := make(map[string]bool, len(cells))
	for _, cell := range cells {
		seen[cell] = true
	}
	for _, cell := range e.Cells {
		if !seen[cell] {
			return false
		}
	}
	return true
}

// carrySheetCalculation keeps what is known about a version for the one saved
// from it: a formula nobody could calculate is still there. Formulas are
// calculated again when the editing ends; a calculation that failed is not
// repeated after every save. A file saved from a healthy one is not read inside
// this transaction, only marked, so the next save finds a record.
func carrySheetCalculation(ctx context.Context, tx *sql.Tx, scope mooring.EditLeaseScope, version int64) error {
	now := tsformat.Format(time.Now())
	_, err := tx.ExecContext(ctx, `INSERT INTO sheet_recalculations(page_id,source_sha256,workspace_id,state,reason,cells,kept,evaluated_by,created_at,updated_at)
		SELECT r.page_id,json_extract(f.value,'$.hash'),r.workspace_id,
			CASE r.state WHEN 'pending' THEN 'pending' WHEN 'incomplete' THEN 'pending' ELSE r.state END,CASE r.state WHEN 'failed' THEN r.reason WHEN 'current' THEN '`+sheetUnchecked+`' ELSE '' END,r.cells,r.kept,r.evaluated_by,?,?
		FROM artifact_versions v
		JOIN json_each(v.manifest_json,'$.files') f ON f.key=json_extract(v.manifest_json,'$.entry_point')
		JOIN artifact_versions b ON b.workspace_id=v.workspace_id AND b.page_id=v.page_id AND b.version=v.version-1
		JOIN json_each(b.manifest_json,'$.files') g ON g.key=json_extract(b.manifest_json,'$.entry_point')
		JOIN sheet_recalculations r ON r.page_id=v.page_id AND r.source_sha256=json_extract(g.value,'$.hash')
		WHERE v.workspace_id=? AND v.page_id=? AND v.version=? ON CONFLICT DO NOTHING`,
		now, now, scope.WorkspaceID, scope.ArtifactID, version)
	return err
}

// carrySheetConfirmation moves a person's decision to edit to the version they
// just saved from the same editor. A version from anywhere else asks again:
// another editor, a restored version, an agent.
func carrySheetConfirmation(ctx context.Context, tx *sql.Tx, scope mooring.EditLeaseScope, version int64) error {
	entry, _ := ctx.Value(craftNativeContextKey{}).(*craftNativeSession)
	if entry == nil || entry.scope != scope {
		return nil
	}
	_, err := tx.ExecContext(ctx, `UPDATE sheet_calculation_confirmations SET version=?1,source_sha256=(
			SELECT json_extract(f.value,'$.hash') FROM artifact_versions v JOIN json_each(v.manifest_json,'$.files') f ON f.key=json_extract(v.manifest_json,'$.entry_point')
			WHERE v.workspace_id=?2 AND v.page_id=?3 AND v.version=?1)
		WHERE workspace_id=?2 AND page_id=?3 AND user_id=?4 AND editor=?5 AND purpose='edit' AND source_sha256=(
			SELECT json_extract(f.value,'$.hash') FROM artifact_versions v JOIN json_each(v.manifest_json,'$.files') f ON f.key=json_extract(v.manifest_json,'$.entry_point')
			WHERE v.workspace_id=?2 AND v.page_id=?3 AND v.version=?1-1)`,
		version, scope.WorkspaceID, scope.ArtifactID, entry.source.UserID, entry.editorID())
	return err
}

// gate checks a Sheet before somebody starts to change it, or an agent reads
// it. A file nobody checked yet is checked here: a request can be lost to a
// full queue or a restart, so a missing record never counts as healthy. The
// error is a *sheetNotCalculated, or a fault.
func (p *sheetRecalculations) gate(ctx context.Context, scope mooring.EditLeaseScope, by sheetPerson) error {
	if p == nil {
		return nil
	}
	found, known, err := sheetResultsFor(ctx, p.db, scope, 0, by, sheetToEdit)
	if err == nil && !known {
		found, err = p.check(ctx, scope, 0)
	}
	if err != nil || found == nil {
		return err
	}
	if found.State == "pending" {
		p.request(scope) // wakes the worker
	}
	if found.Confirmed {
		return nil
	}
	if found.calculating() && !p.available(ctx) {
		found.Reason = "engine_off"
	}
	return found
}

// fence is gate inside a transaction: what is recorded decides, nothing is
// checked anew. saving is set for a change of the document. That one is refused
// over a file without a record: whoever saves passed gate before, unless the
// file was replaced since or the lease is older than the records. Everything
// else lets such a file pass, so that looking at a Sheet does not hide Edit. A
// change that replaces the file has its own rule, see sheetReplacement.
func (p *sheetRecalculations) fence(ctx context.Context, tx *sql.Tx, scope mooring.EditLeaseScope, saving bool, by sheetPerson) error {
	if p == nil {
		return nil
	}
	replacement, _ := ctx.Value(sheetReplacementKey{}).(*sheetReplacement)
	if replacement != nil && replacement.written == tx {
		return nil
	}
	found, record, err := sheetResults(ctx, tx, scope, 0, by, sheetToEdit)
	if err != nil {
		return err
	}
	if saving && record == sheetRecordNone {
		p.request(scope) // only a channel; the worker writes after this transaction
		return &sheetNotCalculated{State: "pending"}
	}
	if replacement != nil && !replacement.refuses(found) {
		return nil
	}
	if found != nil && !found.Confirmed {
		found.replacing = replacement != nil
		return found
	}
	return nil
}

// available reports whether this server can calculate a Sheet now.
func (p *sheetRecalculations) available(ctx context.Context) bool {
	_, ok := p.d.application(craftapps.Sheet)
	profile, known := p.d.profile(craftapps.Sheet)
	return p.calculate != nil && ok && known && profile.Workbook && p.d.human.apps.allows(ctx, craftapps.Sheet, craftapps.OpContinue)
}

// check looks at a version's file without a record and writes one. Only the
// current file is calculated; an earlier one is remembered as it is.
func (p *sheetRecalculations) check(ctx context.Context, scope mooring.EditLeaseScope, version int64) (*sheetNotCalculated, error) {
	select {
	case p.checks <- struct{}{}:
		defer func() { <-p.checks }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	// Somebody else may have checked it while this waited.
	if found, known, err := sheetResultsKnown(ctx, p.db, scope, version); err != nil || known {
		return found, err
	}
	var hash string
	var file []byte
	var current bool
	err := p.db.QueryRowContext(ctx, `SELECT b.hash,b.content,v.version=h.latest_version`+sheetVersionFrom+`
		JOIN artifact_version_blobs b ON b.workspace_id=v.workspace_id AND b.page_id=v.page_id AND b.hash=json_extract(f.value,'$.hash')`+sheetHeadWhere+` AND h.page_id=? AND h.workspace_id=?`,
		version, scope.ArtifactID, scope.WorkspaceID).Scan(&hash, &file, &current)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var found sheetOutcome
	report, err := sheetresults.Scan(file)
	if err == nil && !report.Needed() {
		found, err = sheetForeignFormulas(file)
	}
	state, reason := found.state(), found.reason
	switch {
	case err != nil:
		found = sheetOutcome{}
		state, reason = "failed", "unreadable"
	case report.Needed() && current:
		state = "pending"
	case report.Needed():
		state, reason = "failed", sheetEarlierVersion
	}
	now := tsformat.Format(time.Now())
	if err = p.exec(ctx, `INSERT INTO sheet_recalculations(page_id,source_sha256,workspace_id,state,reason,cells,kept,unknown,evaluated_by,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(page_id,source_sha256) DO UPDATE SET state=excluded.state,reason=excluded.reason,cells=excluded.cells,kept=excluded.kept,unknown=excluded.unknown,evaluated_by=excluded.evaluated_by,updated_at=excluded.updated_at WHERE sheet_recalculations.reason='`+sheetUnchecked+`'`,
		scope.ArtifactID, hash, scope.WorkspaceID, state, reason, sheetRecalculationList(found.cells), len(found.cells), found.unknown, p.evaluator(), now, now); err != nil {
		return nil, err
	}
	if state == "current" {
		return nil, nil
	}
	return &sheetNotCalculated{State: state, Reason: reason, Cells: found.cells, Kept: len(found.cells), Unknown: found.unknown}, nil
}

// Why a version cannot be shared now. The person decides about the first one.
const (
	sheetShareUnconfirmed = "share_unconfirmed"
	sheetShareRestore     = "restore_first"
)

// sheetShareRefused is the refusal to share a version, with what to do.
type sheetShareRefused struct{ code, message string }

func (e *sheetShareRefused) Error() string { return e.message }

func (e *sheetNotCalculated) sharing() error {
	switch {
	case e.foreign() || e.mayConfirm() && e.Confirmed:
		return nil
	case e.mayConfirm():
		return &sheetShareRefused{sheetShareUnconfirmed, "Crewship cannot calculate " + e.formulas() + ". People you share this version with may see wrong totals."}
	case e.Reason == sheetEarlierVersion:
		return &sheetShareRefused{sheetShareRestore, "The totals in this version are not calculated, so it cannot be shared. Restore it first: Crewship then calculates it, and you can share the result."}
	case e.State == "pending":
		return &sheetShareRefused{CraftSheetReasonCalculating, "This Sheet has to be calculated before it can be shared. Finish editing, then share it when that is done."}
	}
	if e.signed() {
		return &sheetShareRefused{CraftSheetReasonNotCalculated, "This signed workbook has formulas without a result, so it cannot be shared. Calculate it first, or download it."}
	}
	return &sheetShareRefused{CraftSheetReasonNotCalculated, "Crewship could not calculate this Sheet, so it cannot be shared. Try again, or download it."}
}

// shareGate refuses to share a version whose results are not known. Where only
// a function is unknown its owner decides, for this version alone. A version
// that is shared already stays shared, and its readers see a warning.
func (p *sheetRecalculations) shareGate(ctx context.Context, scope mooring.EditLeaseScope, version int64, by sheetPerson) error {
	if p == nil {
		return nil
	}
	found, known, err := sheetResultsFor(ctx, p.db, scope, version, by, sheetToShare)
	if err == nil && !known {
		found, err = p.check(ctx, scope, version)
	}
	if err != nil || found == nil {
		return err
	}
	if found.again {
		p.request(scope)
	}
	return found.sharing()
}

// shareFence is shareGate inside the transaction that shares.
func (p *sheetRecalculations) shareFence(ctx context.Context, tx *sql.Tx, scope mooring.EditLeaseScope, version int64, by sheetPerson) error {
	if p == nil {
		return nil
	}
	found, known, err := sheetResultsFor(ctx, tx, scope, version, by, sheetToShare)
	if err != nil {
		return err
	}
	if !known {
		found = &sheetNotCalculated{State: "pending"}
	}
	if found == nil {
		return nil
	}
	return found.sharing()
}

// about is what is known about a version's results, for whoever takes it out of
// the editor: a reader, a download, an agent. A version nobody checked is checked.
func (p *sheetRecalculations) about(ctx context.Context, scope mooring.EditLeaseScope, version int64) (*sheetNotCalculated, error) {
	if p == nil {
		return nil, nil
	}
	found, known, err := sheetResultsKnown(ctx, p.db, scope, version)
	if err == nil && !known {
		// Also a version shared before anybody looked at its results.
		found, err = p.check(ctx, scope, version)
	}
	if err != nil || found == nil {
		return nil, err
	}
	if found.again {
		p.request(scope)
	}
	return found, nil
}

// warning is what a reader of a version sees when its results are in doubt.
func (p *sheetRecalculations) warning(ctx context.Context, scope mooring.EditLeaseScope, version int64) (string, error) {
	found, err := p.about(ctx, scope, version)
	if err != nil || found == nil {
		return "", err
	}
	return found.warning(), nil
}

func (e *sheetNotCalculated) warning() string {
	if e.foreign() {
		return ""
	}
	if len(e.Cells) > 0 {
		return "Crewship cannot calculate " + e.formulas() + ". Cells that use it may show wrong results."
	}
	if e.calculating() {
		return "This Sheet is being calculated. Its totals may be missing."
	}
	if e.signed() {
		return "This workbook is digitally signed, so Crewship did not calculate it. Its totals may be missing or wrong."
	}
	return e.message()
}

// warnings is warning for every version that has one on record. Nothing is
// checked for a list: a version nobody looked at yet is checked when it is
// opened, downloaded or shared.
func (p *sheetRecalculations) warnings(ctx context.Context, scope mooring.EditLeaseScope) (map[int64]string, error) {
	if p == nil {
		return nil, nil
	}
	rows, err := p.db.QueryContext(ctx, `SELECT v.version,r.state,r.reason,r.cells,r.kept,v.version=h.latest_version FROM artifact_version_heads h
		JOIN artifact_versions v ON v.workspace_id=h.workspace_id AND v.page_id=h.page_id
		JOIN json_each(v.manifest_json,'$.files') f ON f.key=json_extract(v.manifest_json,'$.entry_point')
		JOIN sheet_recalculations r ON r.page_id=h.page_id AND r.source_sha256=json_extract(f.value,'$.hash') AND r.state<>'current'`+sheetHeadWhere+` AND h.page_id=? AND h.workspace_id=?`,
		scope.ArtifactID, scope.WorkspaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]string{}
	for rows.Next() {
		var version int64
		var state, reason, cells string
		var kept int
		var current bool
		if err := rows.Scan(&version, &state, &reason, &cells, &kept, &current); err != nil {
			return nil, err
		}
		found, err := sheetRecorded(state, reason, cells, kept, current)
		if err != nil {
			return nil, err
		}
		if warning := found.warning(); warning != "" {
			out[version] = warning
		}
	}
	return out, rows.Err()
}

// craftSheetCalculationResponse is the state of a Sheet's formula results.
type craftSheetCalculationResponse struct {
	// State is current, unchecked, pending, incomplete or failed.
	State   string `json:"state"`
	Version string `json:"version"`
	Message string `json:"message,omitempty"`
	// Cell is the first formula without a result and Count how many there are.
	Cell  string `json:"cell,omitempty"`
	Count int    `json:"count,omitempty"`
	// CanEdit: the results do not stand in the way of editing.
	CanEdit    bool `json:"canEdit"`
	Confirmed  bool `json:"confirmed,omitempty"`
	CanRetry   bool `json:"canRetry,omitempty"`
	CanConfirm bool `json:"canConfirm,omitempty"`
	// CanCalculate: the workbook is signed and is calculated only when the person asks.
	CanCalculate bool `json:"canCalculate,omitempty"`
	// CanRestore: an earlier version can be restored although this one cannot be edited.
	CanRestore bool `json:"canRestore,omitempty"`
}

type craftSheetCalculationBody struct {
	Action  string `json:"action"`
	Version string `json:"version"`
}

// calculation answers the state of the current file to a person who may read
// the document. One nobody checked yet is handed to the worker.
func (d *craftNativeDocumentsHTTP) calculation(w http.ResponseWriter, r *http.Request) {
	r, entry, store, _, err := d.bind(r)
	if err != nil {
		craftNativeDocumentError(w, err)
		return
	}
	d.replyCalculation(w, r, entry, store)
}

func (d *craftNativeDocumentsHTTP) replyCalculation(w http.ResponseWriter, r *http.Request, entry *craftNativeSession, store *mooring.NativeStore) {
	versions, _, err := store.Versions(r.Context(), entry.scope, 1)
	if err != nil || len(versions) == 0 {
		craftNativeDocumentError(w, errors.Join(err, errCraftNativeAccess))
		return
	}
	version := versions[0].Version
	found, record, err := sheetResults(r.Context(), d.human.pages.db, entry.scope, version, sheetPersonOf(entry), sheetToEdit)
	if err != nil {
		replyError(w, 503, "Sheet calculation state unavailable")
		return
	}
	out := craftSheetCalculationResponse{State: "current", Version: strconv.FormatInt(version, 10), CanEdit: true}
	switch {
	case d.recalculations == nil || record == sheetRecordChecked:
	case record == sheetRecordUnchecked:
		// Saved from a checked file, usually by the editor that asks now.
		out.State = sheetUnchecked
	default:
		d.recalculations.request(entry.scope)
		out.State, out.CanEdit, out.Message = sheetUnchecked, false, "Checking the totals in this Sheet. You can edit it in a moment."
	}
	if found != nil {
		if found.again {
			d.recalculations.request(entry.scope)
		}
		if found.calculating() && !found.Confirmed && !d.recalculations.available(r.Context()) {
			found.Reason = "engine_off"
		}
		out = craftSheetCalculationResponse{State: found.State, Version: out.Version, Message: found.message(), Count: found.Kept,
			CanEdit: found.Confirmed, Confirmed: found.Confirmed}
		if !found.Confirmed && !found.calculating() && d.mayDecide(r.Context(), entry) {
			out.CanRetry, out.CanConfirm = found.mayRetry(), found.mayConfirm()
			if out.CanConfirm && found.Unknown != "" {
				signed, err := d.recalculations.signedFile(r.Context(), entry.scope)
				if err != nil {
					replyError(w, 503, "Sheet calculation state unavailable")
					return
				}
				if signed {
					out.Message += " This workbook is digitally signed, and the signature will no longer be valid in the new version."
				}
			}
			out.CanCalculate = found.signed() && d.recalculations.available(r.Context())
			out.CanRestore = entry.chatID == "" || entry.realtimeRestore
		}
		if len(found.Cells) > 0 {
			// The address names a sheet of the workbook: content, so an
			// administrator's look at another person's document is recorded.
			if !d.auditRead(w, r, entry, version) {
				return
			}
			out.Cell = found.Cells[0]
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 200, out)
}

// signedFile reports whether the current file has a digital signature that still holds.
func (p *sheetRecalculations) signedFile(ctx context.Context, scope mooring.EditLeaseScope) (bool, error) {
	var file []byte
	job := sheetRecalculationJob{scope: scope}
	err := p.db.QueryRowContext(ctx, `SELECT b.hash,b.content`+sheetHeadFile+` AND h.page_id=? AND h.workspace_id=?`, scope.ArtifactID, scope.WorkspaceID).Scan(&job.sha256, &file)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil || !craftWorkbookSigned(file) {
		return false, err
	}
	broken, err := p.signatureBroken(ctx, job)
	return !broken, err
}

// unanswered reports whether a version's file has to be prepared before somebody
// edits it, because it has formulas without any result. It has not while
// somebody edits it: that person was let in, so it is prepared already.
func (p *sheetRecalculations) unanswered(ctx context.Context, scope mooring.EditLeaseScope, version int64) (bool, error) {
	var file []byte
	err := p.db.QueryRowContext(ctx, `SELECT b.content`+sheetVersionFrom+`
		JOIN artifact_version_blobs b ON b.workspace_id=v.workspace_id AND b.page_id=v.page_id AND b.hash=json_extract(f.value,'$.hash')`+sheetHeadWhere+` AND h.page_id=? AND h.workspace_id=?`,
		version, scope.ArtifactID, scope.WorkspaceID).Scan(&file)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if editing, err := p.edited(ctx, scope); err != nil || editing {
		return false, err
	}
	report, err := sheetresults.Scan(file)
	if err != nil {
		return false, nil // recorded as unreadable, so there is nothing to decide
	}
	return report.Missing > 0, nil
}

// edited reports whether somebody edits the Sheet now.
func (p *sheetRecalculations) edited(ctx context.Context, scope mooring.EditLeaseScope) (bool, error) {
	application, _ := p.d.application(craftapps.Sheet)
	if err := p.store(application).CheckRecalculation(ctx, scope); errors.Is(err, mooring.ErrEditLeaseBusy) {
		return true, nil
	} else if err != nil {
		return false, err
	}
	return p.savedInChat(ctx, scope, time.Now().Add(-sheetRecalculationQuiet))
}

// mayDecide reports whether the person may edit the Sheet, its results aside.
// It only reads: the settings before the transaction, as another connection may
// never come while one is held, and ReadOnly keeps it from taking the write lock.
func (d *craftNativeDocumentsHTTP) mayDecide(ctx context.Context, entry *craftNativeSession) bool {
	if !d.human.apps.allows(ctx, entry.application, craftapps.OpContinue) {
		return false
	}
	tx, err := d.human.pages.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return false
	}
	defer tx.Rollback()
	_, err = d.human.authorizeNative(context.WithValue(ctx, sheetCalculationBypassKey{}, true), tx, entry.scope, "write")
	return err == nil
}

// sheetCalculationBypassKey marks the steps of an editor that the state of the
// results does not stop: giving up the edit lease, deciding about the state, and
// writing the first version of a new document.
type sheetCalculationBypassKey struct{}

// sheetSavingKey marks the authorization of a change of the document, see fence.
type sheetSavingKey struct{}

// decideCalculation is a person's answer to a Sheet that could not be
// calculated: calculate again, calculate a
// signed workbook, edit it anyway, or share this version anyway.
func (d *craftNativeDocumentsHTTP) decideCalculation(w http.ResponseWriter, r *http.Request) {
	r, entry, store, _, err := d.bind(r)
	if err != nil {
		craftNativeDocumentError(w, err)
		return
	}
	if entry.application != craftapps.Sheet || !store.Workbook() || d.recalculations == nil {
		replyCode(w, 404, "not_workbook", "only a Sheet is calculated")
		return
	}
	if !d.human.apps.allows(r.Context(), entry.application, craftapps.OpContinue) {
		d.human.apps.refuse(w, r.Context(), entry.application)
		return
	}
	var body craftSheetCalculationBody
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	decoder.DisallowUnknownFields()
	var trailing any
	if decoder.Decode(&body) != nil || decoder.Decode(&trailing) != io.EOF || body.Action != "retry" && body.Action != "edit_anyway" && body.Action != "share_anyway" && body.Action != "calculate_signed" {
		replyError(w, 400, "invalid Sheet calculation request")
		return
	}
	version, err := craftNativeVersion(body.Version)
	if err != nil {
		replyError(w, 400, "invalid Sheet calculation request")
		return
	}
	if err = d.decide(r.Context(), entry, version, body.Action); err != nil {
		if errors.Is(err, errSheetCalculationMoved) {
			replyCode(w, 409, "conflict", err.Error())
			return
		}
		if errors.Is(err, errCraftNativeShareOwner) {
			replyError(w, 403, errCraftNativeShareOwner.Error())
			return
		}
		craftNativeDocumentError(w, err)
		return
	}
	if body.Action != "share_anyway" {
		d.recalculations.request(entry.scope)
	}
	d.replyCalculation(w, r, entry, store)
}

var errSheetCalculationMoved = errors.New("the Sheet changed; look at its state again")

func (d *craftNativeDocumentsHTTP) decide(ctx context.Context, entry *craftNativeSession, version int64, action string) error {
	unanswered := false
	if action == "edit_anyway" {
		var err error
		if unanswered, err = d.recalculations.unanswered(ctx, entry.scope, version); err != nil {
			return err
		}
	}
	tx, err := d.human.pages.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	purpose, audited, summary := sheetToEdit, auditActionSheetEditAnyway, "Chose to edit a Sheet with formulas Crewship cannot calculate"
	authority := context.WithValue(ctx, sheetCalculationBypassKey{}, true)
	if action == "share_anyway" {
		purpose, audited, summary = sheetToShare, auditActionSheetShareAnyway, "Chose to share a Sheet version with formulas Crewship cannot calculate"
		authority = context.WithValue(authority, craftNativeShareIntentKey{}, true)
	}
	if _, err = d.human.authorizeNative(authority, tx, entry.scope, "write"); err != nil {
		return err
	}
	var latest int64
	if err = tx.QueryRowContext(ctx, `SELECT latest_version FROM artifact_version_heads WHERE page_id=? AND workspace_id=?`, entry.scope.ArtifactID, entry.scope.WorkspaceID).Scan(&latest); err != nil {
		return err
	}
	// An earlier version can be shared; everything else is about the current one.
	found, _, err := sheetResultsKnown(ctx, tx, entry.scope, version)
	if err != nil {
		return err
	}
	allowed := false
	if found != nil {
		switch action {
		case "retry":
			allowed = found.mayRetry()
		case "calculate_signed":
			allowed = found.signed()
		default:
			allowed = found.mayConfirm()
		}
	}
	if latest != version && purpose != sheetToShare || !allowed {
		return errSheetCalculationMoved
	}
	now := tsformat.Format(time.Now())
	if action == "retry" || action == "calculate_signed" {
		// A retry says nothing about a signature: the file may have failed
		// before anybody saw that it is signed.
		reason := ""
		if action == "calculate_signed" {
			reason = sheetAsked
		}
		if _, err = tx.ExecContext(ctx, `UPDATE sheet_recalculations SET state='pending',reason=?,attempts=0,created_at=?,updated_at=?
			WHERE page_id=? AND state='failed' AND source_sha256=(SELECT json_extract(f.value,'$.hash')`+sheetVersionFrom+sheetHeadWhere+` AND h.page_id=? AND h.workspace_id=?)`,
			reason, now, now, entry.scope.ArtifactID, 0, entry.scope.ArtifactID, entry.scope.WorkspaceID); err != nil {
			return err
		}
		var notify func()
		if action == "calculate_signed" {
			if notify, err = d.auditSheetDecision(ctx, tx, entry.scope, entry.source.UserID, auditActionSheetCalculateSigned, "Chose to calculate a digitally signed Sheet", version, found); err != nil {
				return err
			}
		}
		if err = tx.Commit(); err == nil && notify != nil {
			notify()
		}
		return err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO sheet_calculation_confirmations(page_id,workspace_id,user_id,editor,purpose,source_sha256,version,cells,kept,created_at)
		SELECT h.page_id,h.workspace_id,?,?,?,json_extract(f.value,'$.hash'),v.version,?,?,?`+sheetVersionFrom+sheetHeadWhere+` AND h.page_id=? AND h.workspace_id=?
		ON CONFLICT(page_id,user_id,editor,purpose) DO UPDATE SET source_sha256=excluded.source_sha256,version=excluded.version,cells=excluded.cells,kept=excluded.kept,created_at=excluded.created_at`,
		entry.source.UserID, entry.editorID(), purpose, sheetRecalculationList(found.Cells), found.Kept, now, version, entry.scope.ArtifactID, entry.scope.WorkspaceID); err != nil {
		return err
	}
	// The worker writes #NAME? where it belongs, and an answer where the file has
	// no result; the decision counts from then on.
	if purpose == sheetToEdit && (found.Unknown != "" || unanswered) {
		if _, err = tx.ExecContext(ctx, `UPDATE sheet_recalculations SET state='pending',reason='`+sheetAccepted+`',attempts=0,created_at=?,updated_at=?
			WHERE page_id=? AND state='incomplete' AND source_sha256=(SELECT json_extract(f.value,'$.hash')`+sheetVersionFrom+sheetHeadWhere+` AND h.page_id=? AND h.workspace_id=?)`,
			now, now, entry.scope.ArtifactID, 0, entry.scope.ArtifactID, entry.scope.WorkspaceID); err != nil {
			return err
		}
	}
	notify, err := d.auditSheetDecision(ctx, tx, entry.scope, entry.source.UserID, audited, summary, version, found)
	if err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	if notify != nil {
		notify()
	}
	return nil
}

// auditSheetDecision records what a person decided about a version, in the
// transaction that acts on it. notify, when not nil, runs after the commit.
func (d *craftNativeDocumentsHTTP) auditSheetDecision(ctx context.Context, tx *sql.Tx, scope mooring.EditLeaseScope, user, audited, summary string, version int64, found *sheetNotCalculated) (notify func(), err error) {
	auditID, metadata := generateCUID(), map[string]any{"version": version, "reason": found.Reason, "cells": found.Kept}
	meta, err := json.Marshal(metadata)
	if err != nil {
		return nil, err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO audit_logs(id,workspace_id,user_id,action,entity_type,entity_id,metadata,created_at) VALUES(?,?,?,?,'page',?,?,?)`,
		auditID, scope.WorkspaceID, user, audited, scope.ArtifactID, string(meta), tsformat.Format(time.Now())); err != nil {
		return nil, err
	}
	// Any member reads the journal, so a private Sheet stays out of it, as in
	// auditWorkspaceAdminArtifact: audit_logs alone keeps the record.
	var private bool
	if err = tx.QueryRowContext(ctx, `SELECT private_audience FROM pages WHERE workspace_id=? AND id=?`, scope.WorkspaceID, scope.ArtifactID).Scan(&private); err != nil || private {
		return nil, err
	}
	return appendAuthorizationAudit(ctx, tx, d.human.pages.journal, journal.Entry{
		ID: auditID, WorkspaceID: scope.WorkspaceID,
		Type: classifyAuditAction(audited), Severity: journal.SeverityNotice,
		ActorType: journal.ActorUser, ActorID: user,
		Summary: summary,
		Payload: map[string]any{"action": audited, "entity_type": "page", "entity_id": scope.ArtifactID, "metadata": metadata},
		Refs:    map[string]any{"entity_type": "page", "entity_id": scope.ArtifactID},
	})
}

// sheetGate is gate for the agent paths: the reason an agent gets, or "". A
// Sheet with formulas Crewship cannot calculate can be read, with a warning;
// what a person decided about it does not count for an agent.
func (m *craftNativeAgentManager) sheetGate(ctx context.Context, e *craftNativeAgentEntry, change bool) (string, error) {
	if m.documents == nil || e.grant.Application != craftapps.Sheet {
		return "", nil
	}
	err := m.documents.recalculations.gate(ctx, e.grant.Scope, sheetPerson{})
	var refusal *sheetNotCalculated
	if errors.As(err, &refusal) {
		if !change && refusal.mayConfirm() {
			return "", nil
		}
		return refusal.agentReason(), err
	}
	if err != nil {
		return CraftSheetReasonEngineFailed, err
	}
	return "", nil
}

// sheetWarnings is what an agent is told with an answer about a Sheet that is
// not calculated.
func (m *craftNativeAgentManager) sheetWarnings(ctx context.Context, e *craftNativeAgentEntry) []string {
	if m.documents == nil || m.documents.recalculations == nil || e.grant.Application != craftapps.Sheet {
		return nil
	}
	found, known, err := sheetResultsKnown(ctx, m.human.pages.db, e.grant.Scope, 0)
	if err != nil {
		return []string{"Crewship could not check whether every formula in this Sheet is calculated, so any result in it may be wrong. Say so whenever you report a result from this Sheet."}
	}
	if !known || found == nil {
		return nil
	}
	return []string{found.agentWarning()}
}
