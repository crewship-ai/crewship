package api

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/mooring"
	"github.com/crewship-ai/crewship/internal/quiesce"
	"github.com/crewship-ai/crewship/internal/sheetresults"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

// Recalculation of Sheets whose file does not hold usable formula results
// (internal/sheetresults). A program that writes a workbook stores no results,
// or 0, and asks the reader to calculate; the editor and the agent's engine
// open a workbook with the results it has, so a total could be wrong after the
// first change.
//
// One worker checks a Sheet's current file and, when it needs it, calculates
// the workbook in a process of its own and saves the results as a new version
// by the system. It does one Sheet at a time in the whole server, holds no
// transaction while it calculates, and keeps every state in
// sheet_recalculations, so a restart continues with what was pending.

const (
	sheetRecalculationTimeout  = 2 * time.Minute
	sheetRecalculationAttempts = 3
	sheetRecalculationRetry    = time.Minute
	// A Sheet somebody is editing is looked at again soon; nothing is calculated for that.
	sheetRecalculationWait = 5 * time.Second
	// How long nobody has saved from a chat before a Sheet with formulas Crewship
	// cannot calculate is calculated again. A chat editor holds no edit lease.
	sheetRecalculationQuiet = time.Minute
	sheetRecalculationSweep = time.Hour
	// A full queue drops the request; the next one for the same Sheet asks again.
	sheetRecalculationQueue = 256
	// How many formulas without a result a record names.
	sheetRecalculationCells = 10000
)

// CraftSheetRecalculate calculates a workbook file and returns it with the
// results the report asks for. Ending ctx must end the calculation.
type CraftSheetRecalculate func(context.Context, CraftNativeDocumentProfile, []byte, sheetresults.Report) ([]byte, sheetresults.Written, error)

type sheetRecalculations struct {
	d         *craftNativeDocumentsHTTP
	db        *sql.DB
	logger    *slog.Logger
	calculate CraftSheetRecalculate
	timeout   time.Duration
	queue     chan mooring.EditLeaseScope
	// queued holds what is in the queue, so repeated requests for one Sheet
	// take one place.
	queued sync.Map
	// turn is the workspace of the last calculation; the others come first. Only
	// the worker uses it, and evaluated, the evaluator of the last sweep.
	turn, evaluated string
	// checks bounds how many files are read at once to see whether they need work.
	checks chan struct{}
}

func newSheetRecalculations(d *craftNativeDocumentsHTTP, db *sql.DB, logger *slog.Logger, calculate CraftSheetRecalculate) *sheetRecalculations {
	if db == nil {
		return nil
	}
	return &sheetRecalculations{d: d, db: db, logger: logger, calculate: calculate, timeout: sheetRecalculationTimeout, queue: make(chan mooring.EditLeaseScope, sheetRecalculationQueue), checks: make(chan struct{}, 2)}
}

// request asks the worker to look at a Sheet's current file. It never blocks.
func (p *sheetRecalculations) request(scope mooring.EditLeaseScope) {
	if p == nil {
		return
	}
	if _, waiting := p.queued.LoadOrStore(scope, true); waiting {
		return
	}
	select {
	case p.queue <- scope:
	default:
		p.queued.Delete(scope)
	}
}

// StartSheetRecalculations starts the worker; it ends with ctx.
func (r *Router) StartSheetRecalculations(ctx context.Context) {
	if r == nil || r.craftNativeDocuments == nil || r.craftNativeDocuments.recalculations == nil {
		return
	}
	p := r.craftNativeDocuments.recalculations
	done := beginBackgroundWork()
	go func() {
		defer done()
		p.run(ctx)
	}()
}

func (p *sheetRecalculations) run(ctx context.Context) {
	sweep := time.NewTicker(sheetRecalculationSweep)
	defer sweep.Stop()
	retry := time.NewTicker(sheetRecalculationWait)
	defer retry.Stop()
	p.report(ctx, p.sweep(ctx))
	for {
		p.report(ctx, p.drain(ctx))
		select {
		case <-ctx.Done():
			return
		case scope := <-p.queue:
			p.report(ctx, p.admit(ctx, scope))
		case <-sweep.C:
			p.report(ctx, p.sweep(ctx))
		case <-retry.C:
			if p.evaluator() != p.evaluated { // another engine was installed
				p.report(ctx, p.sweep(ctx))
			}
		}
	}
}

func (p *sheetRecalculations) report(ctx context.Context, err error) {
	if err != nil && ctx.Err() == nil {
		p.logger.Warn("Sheet recalculation", "error", err)
	}
}

// exec writes outside an instance backup's quiet window. A calculation itself
// writes nothing, so a backup never waits for one.
func (p *sheetRecalculations) exec(ctx context.Context, query string, args ...any) error {
	return quiesce.Do(ctx, func(ctx context.Context) error {
		_, err := p.db.ExecContext(ctx, query, args...)
		return err
	})
}

// sheetHeadFile selects a Sheet's current workbook file.
const sheetHeadFile = sheetHeadFrom + sheetHeadWhere

const sheetHeadFrom = ` FROM artifact_version_heads h
	JOIN artifact_versions v ON v.workspace_id=h.workspace_id AND v.page_id=h.page_id AND v.version=h.latest_version
	JOIN json_each(v.manifest_json,'$.files') f ON f.key=json_extract(v.manifest_json,'$.entry_point')
	JOIN artifact_version_blobs b ON b.workspace_id=v.workspace_id AND b.page_id=v.page_id AND b.hash=json_extract(f.value,'$.hash')`

// sheetVersionFrom is sheetHeadFrom for one version of a Sheet, 0 for the
// current one, without the file itself.
const sheetVersionFrom = ` FROM artifact_version_heads h
	JOIN artifact_versions v ON v.workspace_id=h.workspace_id AND v.page_id=h.page_id AND v.version=COALESCE(NULLIF(?,0),h.latest_version)
	JOIN json_each(v.manifest_json,'$.files') f ON f.key=json_extract(v.manifest_json,'$.entry_point')`

const sheetHeadWhere = `
	WHERE h.content_type='gridcraft' AND f.key IN ('workbook.xlsx','workbook.xlsm')`

// sweep forgets every file that is neither a Sheet's current nor its shared one,
// and the decisions about them. One without usable results is remembered as long
// as a version has it, for the warning in the history.
func (p *sheetRecalculations) sweep(ctx context.Context) error {
	if err := p.reevaluate(ctx); err != nil {
		return err
	}
	err := p.exec(ctx, `DELETE FROM sheet_recalculations WHERE NOT EXISTS(SELECT 1 FROM artifact_version_heads h
		JOIN artifact_versions v ON v.workspace_id=h.workspace_id AND v.page_id=h.page_id AND v.version IN (h.latest_version,h.shared_version)
		JOIN json_each(v.manifest_json,'$.files') f ON f.key=json_extract(v.manifest_json,'$.entry_point')`+sheetHeadWhere+`
		AND h.page_id=sheet_recalculations.page_id AND h.workspace_id=sheet_recalculations.workspace_id AND json_extract(f.value,'$.hash')=sheet_recalculations.source_sha256)
		AND (state='current' OR NOT EXISTS(SELECT 1 FROM artifact_versions v JOIN json_each(v.manifest_json,'$.files') f ON f.key=json_extract(v.manifest_json,'$.entry_point')
			WHERE v.page_id=sheet_recalculations.page_id AND v.workspace_id=sheet_recalculations.workspace_id AND json_extract(f.value,'$.hash')=sheet_recalculations.source_sha256))`)
	if err != nil {
		return err
	}
	// An editor lasts a day; one that was reopened may last longer.
	return p.exec(ctx, `DELETE FROM sheet_calculation_confirmations WHERE created_at<? OR NOT EXISTS(SELECT 1 FROM sheet_recalculations r
		WHERE r.page_id=sheet_calculation_confirmations.page_id AND r.source_sha256=sheet_calculation_confirmations.source_sha256)`, tsformat.Format(time.Now().Add(-7*24*time.Hour)))
}

// evaluator names what finds out about a file: the reader, the list of functions
// it trusts, and the engine.
func (p *sheetRecalculations) evaluator() string {
	profile, _ := p.d.profile(craftapps.Sheet)
	return fmt.Sprintf("%d:%s:%s:%s", sheetresults.Version, craftComputedFunctionsSHA256, craftExcelFunctionsSHA256, profile.CLISHA256)
}

// reevaluate makes the current files wait again that another evaluator could not
// read or calculate. An earlier version that could not be read is forgotten, and
// checked when somebody opens it. A signed workbook got this far because a
// person asked, which stays so.
func (p *sheetRecalculations) reevaluate(ctx context.Context) error {
	by := p.evaluator()
	if p.available(ctx) {
		now := tsformat.Format(time.Now())
		// What a person decided about the answer of another evaluator is asked
		// again: an earlier one did not prepare the file for editing.
		if err := p.exec(ctx, `DELETE FROM sheet_calculation_confirmations WHERE purpose='edit' AND EXISTS(SELECT 1 FROM sheet_recalculations r
			WHERE r.page_id=sheet_calculation_confirmations.page_id AND r.source_sha256=sheet_calculation_confirmations.source_sha256 AND r.state<>'current' AND r.evaluated_by<>?)`, by); err != nil {
			return err
		}
		if err := p.exec(ctx, `UPDATE sheet_recalculations SET state='pending',reason=CASE WHEN reason IN ('unreadable','`+sheetForeign+`') THEN '' ELSE '`+sheetAsked+`' END,attempts=0,created_at=?,updated_at=?
			WHERE reason IN ('invalid','unreadable','functions','`+sheetForeign+`') AND evaluated_by<>? AND source_sha256=(SELECT b.hash`+sheetHeadFile+`
			AND h.page_id=sheet_recalculations.page_id AND h.workspace_id=sheet_recalculations.workspace_id)`, now, now, by); err != nil {
			return err
		}
		if err := p.exec(ctx, `DELETE FROM sheet_recalculations WHERE reason IN ('unreadable','`+sheetForeign+`') AND state<>'pending' AND evaluated_by<>?`, by); err != nil {
			return err
		}
	}
	// A healthy one is looked at again before somebody edits it.
	if err := p.exec(ctx, `UPDATE sheet_recalculations SET reason='`+sheetUnchecked+`' WHERE state='current' AND reason='' AND evaluated_by<>?`, by); err != nil {
		return err
	}
	p.evaluated = by
	return nil
}

// admit records the current file as pending unless it is known already. One that
// was only looked at as an earlier version can be the current one again.
func (p *sheetRecalculations) admit(ctx context.Context, scope mooring.EditLeaseScope) error {
	p.queued.Delete(scope)
	now := tsformat.Format(time.Now())
	return p.exec(ctx, `INSERT INTO sheet_recalculations(page_id,source_sha256,workspace_id,created_at,updated_at)
		SELECT h.page_id,b.hash,h.workspace_id,?,?`+sheetHeadFile+` AND h.page_id=? AND h.workspace_id=?
		ON CONFLICT(page_id,source_sha256) DO UPDATE SET state='pending',reason='',attempts=0,created_at=excluded.created_at,updated_at=excluded.updated_at WHERE reason IN ('`+sheetEarlierVersion+`','`+sheetUnchecked+`')`,
		now, now, scope.ArtifactID, scope.WorkspaceID)
}

type sheetRecalculationJob struct {
	scope    mooring.EditLeaseScope
	sha256   string
	attempts int
	// known: the file has formulas nobody could calculate, so reading it again
	// before there is a chance to calculate it finds nothing new.
	known bool
	// evaluator is what works on it, see sheetRecalculations.evaluator.
	evaluator string
	// asked: a person asked for this calculation, see sheetAsked.
	asked bool
	// accepted: a person decided to edit it, see sheetAccepted.
	accepted bool
}

// sheetOutcome is what a calculation found out about a file.
type sheetOutcome struct {
	reason  string   // why it is incomplete, or ""
	cells   []string // the formulas without a result
	unknown string   // see sheetNotCalculated.Unknown
}

func (o sheetOutcome) state() string {
	if o.reason == "" {
		return "current"
	}
	return "incomplete"
}

// sheetForeignFormulas describes a file that has every result, some of them from
// functions only another program knows.
func sheetForeignFormulas(file []byte) (sheetOutcome, error) {
	found, err := sheetresults.UnknownFunctions(file, craftKnownFunction)
	if err != nil || len(found) == 0 {
		return sheetOutcome{}, err
	}
	out := sheetOutcome{reason: sheetForeign, unknown: found[0].Name + " (" + found[0].Cell + ")"}
	for _, f := range found {
		out.cells = append(out.cells, f.Cell)
	}
	return out, nil
}

// sheetCalculated describes the calculated file.
func sheetCalculated(file []byte, report sheetresults.Report, written sheetresults.Written) (sheetOutcome, error) {
	foreign := sheetOutcome{}
	if !report.Show && (!report.Requested || len(written.Unsaved) > 0) {
		var err error
		if foreign, err = sheetForeignFormulas(file); err != nil {
			return foreign, err
		}
	}
	if len(written.Kept) == 0 {
		return foreign, nil
	}
	out := sheetOutcome{reason: "functions", cells: written.Kept}
	switch {
	case len(written.Unsaved) > 0:
		out.unknown = written.Unsaved[0] // a name that is not a function
		if foreign.unknown != "" {
			out.unknown = foreign.unknown
		}
	case !report.Requested:
		out.unknown = foreign.unknown
	}
	seen := map[string]bool{}
	for _, cell := range out.cells {
		seen[cell] = true
	}
	if !report.Requested {
		for _, cell := range foreign.cells {
			if !seen[cell] {
				out.cells = append(out.cells, cell)
			}
		}
	}
	return out, nil
}

// drain works through what is pending, one Sheet after another. The workspaces
// take turns, so one with many Sheets does not hold up the others. One that was
// tried already waits sheetRecalculationRetry since its last attempt, one that
// only had to wait sheetRecalculationWait.
func (p *sheetRecalculations) drain(ctx context.Context) error {
	for ctx.Err() == nil {
		var job sheetRecalculationJob
		err := p.db.QueryRowContext(ctx, `SELECT workspace_id,page_id,source_sha256,attempts,cells<>'[]',reason IN ('`+sheetAsked+`','`+sheetAccepted+`'),reason='`+sheetAccepted+`' FROM sheet_recalculations
			WHERE state='pending' AND (attempts=0 AND (updated_at=created_at OR updated_at<=?) OR updated_at<=?) ORDER BY workspace_id<=?, workspace_id, updated_at LIMIT 1`,
			tsformat.Format(time.Now().Add(-sheetRecalculationWait)), tsformat.Format(time.Now().Add(-sheetRecalculationRetry)), p.turn).Scan(&job.scope.WorkspaceID, &job.scope.ArtifactID, &job.sha256, &job.attempts, &job.known, &job.asked, &job.accepted)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		p.turn = job.scope.WorkspaceID
		job.evaluator = p.evaluator()
		if err := p.process(ctx, job); err != nil {
			return err
		}
	}
	return ctx.Err()
}

var (
	errSheetRecalculationGone    = errors.New("the Sheet's file changed")
	errSheetRecalculationWait    = errors.New("the Sheet cannot be recalculated now")
	errSheetRecalculationInvalid = errors.New("the recalculated workbook is not valid")
	errSheetRecalculationPanic   = errors.New("recalculation panicked")
	errSheetRecalculationSigned  = errors.New("the workbook is signed and nobody asked to calculate it")
)

func (p *sheetRecalculations) process(ctx context.Context, job sheetRecalculationJob) error {
	if job.attempts >= sheetRecalculationAttempts {
		// The last attempt never came back: the process ended during it.
		return p.finish(ctx, job, "failed", "attempts", sheetOutcome{})
	}
	// Counted before the work, so a file that ends the process is counted too.
	if err := p.exec(ctx, `UPDATE sheet_recalculations SET attempts=attempts+1,updated_at=? WHERE page_id=? AND source_sha256=? AND state='pending'`,
		tsformat.Format(time.Now()), job.scope.ArtifactID, job.sha256); err != nil {
		return err
	}
	jobCtx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	found, err := p.recalculate(jobCtx, job)
	switch {
	case ctx.Err() != nil:
		// The server is stopping, which says nothing about the file.
		after, done := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer done()
		_, _ = p.db.ExecContext(after, `UPDATE sheet_recalculations SET attempts=?,updated_at=created_at WHERE page_id=? AND source_sha256=? AND state='pending'`, job.attempts, job.scope.ArtifactID, job.sha256)
		return ctx.Err()
	case err == nil:
		return p.finish(ctx, job, found.state(), found.reason, found)
	case errors.Is(err, errSheetRecalculationGone), errors.Is(err, artifacts.ErrVersionConflict), errors.Is(err, artifacts.ErrVersionNotFound):
		// Somebody saved in the meantime: this file no longer matters, the new one may.
		if job.accepted { // its results are what they were, see check
			if err := p.exec(ctx, `DELETE FROM sheet_recalculations WHERE page_id=? AND source_sha256=?`, job.scope.ArtifactID, job.sha256); err != nil {
				return err
			}
		}
		if err := p.exec(ctx, `UPDATE sheet_recalculations SET state='failed',reason='`+sheetEarlierVersion+`' WHERE page_id=? AND source_sha256=? AND cells<>'[]'`, job.scope.ArtifactID, job.sha256); err != nil {
			return err
		}
		if err := p.exec(ctx, `DELETE FROM sheet_recalculations WHERE page_id=? AND source_sha256=? AND cells='[]'`, job.scope.ArtifactID, job.sha256); err != nil {
			return err
		}
		return p.admit(ctx, job.scope)
	case errors.Is(err, errSheetRecalculationWait), errors.Is(err, mooring.ErrEditLeaseBusy):
		return p.exec(ctx, `UPDATE sheet_recalculations SET attempts=? WHERE page_id=? AND source_sha256=? AND state='pending'`, job.attempts, job.scope.ArtifactID, job.sha256)
	case errors.Is(err, artifacts.ErrStorageQuota), errors.Is(err, artifacts.ErrVersionQuota):
		return p.finish(ctx, job, "failed", "storage", sheetOutcome{})
	case errors.Is(err, errSheetRecalculationSigned):
		return p.finish(ctx, job, "failed", sheetSigned, sheetOutcome{})
	case errors.Is(err, sheetresults.ErrUnreadable):
		return p.finish(ctx, job, "failed", "unreadable", sheetOutcome{})
	case errors.Is(err, errSheetRecalculationPanic), errors.Is(err, errSheetRecalculationInvalid), errors.Is(err, mooring.ErrNativeValidation), errors.Is(err, mooring.ErrInvalid):
		p.logger.Error("Sheet recalculation", "page", job.scope.ArtifactID, "error", err)
		return p.finish(ctx, job, "failed", "invalid", sheetOutcome{})
	case jobCtx.Err() != nil:
		return p.finish(ctx, job, "failed", "timeout", sheetOutcome{})
	case job.attempts+1 >= sheetRecalculationAttempts:
		return p.finish(ctx, job, "failed", "engine", sheetOutcome{})
	}
	p.logger.Warn("Sheet recalculation will be tried again", "page", job.scope.ArtifactID, "error", err)
	return nil
}

func (p *sheetRecalculations) finish(ctx context.Context, job sheetRecalculationJob, state, reason string, found sheetOutcome) error {
	if job.accepted && state != "failed" {
		// The person accepted whatever shows #NAME?, also the totals made from it.
		if err := p.exec(ctx, `UPDATE sheet_calculation_confirmations SET cells=?,kept=? WHERE page_id=? AND source_sha256=? AND purpose='edit'`,
			sheetRecalculationList(found.cells), len(found.cells), job.scope.ArtifactID, job.sha256); err != nil {
			return err
		}
	} else if job.accepted {
		// Nothing was prepared, so the decision must not open the file as it is.
		// The person is asked again, and that prepares it.
		if err := p.exec(ctx, `DELETE FROM sheet_calculation_confirmations WHERE page_id=? AND source_sha256=? AND purpose='edit'`, job.scope.ArtifactID, job.sha256); err != nil {
			return err
		}
	}
	return p.exec(ctx, `UPDATE sheet_recalculations SET state=?,reason=?,cells=?,kept=?,unknown=?,evaluated_by=?,updated_at=? WHERE page_id=? AND source_sha256=? AND state='pending'`,
		state, reason, sheetRecalculationList(found.cells), len(found.cells), found.unknown, job.evaluator, tsformat.Format(time.Now()), job.scope.ArtifactID, job.sha256)
}

// sheetRecalculationList is the JSON a record keeps of the formulas without a result.
func sheetRecalculationList(kept []string) string {
	if len(kept) > sheetRecalculationCells {
		kept = kept[:sheetRecalculationCells]
	}
	if len(kept) == 0 {
		return "[]"
	}
	raw, _ := json.Marshal(kept)
	return string(raw)
}

// recalculate checks one file and saves its results when they are not usable.
// found names the formulas the engine has no result for. The other results are
// saved all the same.
func (p *sheetRecalculations) recalculate(ctx context.Context, job sheetRecalculationJob) (found sheetOutcome, err error) {
	defer func() {
		if v := recover(); v != nil {
			found, err = sheetOutcome{}, fmt.Errorf("%w: %v", errSheetRecalculationPanic, v)
		}
	}()
	application, _ := p.d.application(craftapps.Sheet)
	profile, _ := p.d.profile(craftapps.Sheet)
	store := p.store(application)
	possible := func() error {
		if !p.available(ctx) {
			return errSheetRecalculationWait
		}
		return store.CheckRecalculation(ctx, job.scope)
	}
	if job.known {
		if err := possible(); err != nil {
			return found, err
		}
		// Only such a file is saved from while it waits, after "Edit anyway".
		// Somebody who just decided that has not saved yet.
		if !job.accepted {
			editing, err := p.savedInChat(ctx, job.scope, time.Now().Add(-sheetRecalculationQuiet))
			if err != nil {
				return found, err
			}
			if editing {
				return found, errSheetRecalculationWait
			}
		}
	}
	var version int64
	var file []byte
	err = p.db.QueryRowContext(ctx, `SELECT v.version,b.content`+sheetHeadFile+` AND h.page_id=? AND h.workspace_id=? AND b.hash=?`,
		job.scope.ArtifactID, job.scope.WorkspaceID, job.sha256).Scan(&version, &file)
	if errors.Is(err, sql.ErrNoRows) {
		return found, errSheetRecalculationGone
	}
	if err != nil {
		return found, err
	}
	scan := sheetresults.Scan
	if job.accepted {
		scan = sheetresults.ScanToShow
	}
	report, err := scan(file)
	if err != nil {
		return found, err
	}
	if !report.Needed() && !job.accepted {
		return sheetForeignFormulas(file)
	}
	signed := craftWorkbookSigned(file)
	if signed && !job.asked {
		// Results written into the file end its signature. Only a person decides
		// that; once somebody changed the workbook there is no signature to keep.
		broken, err := p.signatureBroken(ctx, job)
		if err != nil {
			return found, err
		}
		if !broken {
			return found, errSheetRecalculationSigned
		}
	}
	if err := possible(); err != nil {
		return found, err
	}
	out, written, err := p.calculate(ctx, profile, file, report)
	if err != nil {
		return found, err
	}
	if found, err = sheetCalculated(out, report, written); err != nil {
		return found, err
	}
	if len(written.Kept) > 0 && bytes.Equal(out, file) {
		return found, nil // the file already says all there is to say
	}
	if left, err := sheetresults.Scan(out); err != nil || left.Needed() && len(written.Kept) == 0 {
		return found, errSheetRecalculationInvalid
	}
	return found, quiesce.Do(ctx, func(ctx context.Context) error {
		return p.save(ctx, store, job, version, out, written.Changed, found, signed, report)
	})
}

// savedInChat reports whether a person saved the current version from a chat
// after since.
func (p *sheetRecalculations) savedInChat(ctx context.Context, scope mooring.EditLeaseScope, since time.Time) (saved bool, err error) {
	err = p.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM artifact_version_heads h
		JOIN craft_version_ops o ON o.workspace_id=h.workspace_id AND o.page_id=h.page_id AND o.version=h.latest_version
		WHERE h.workspace_id=? AND h.page_id=? AND o.actor_kind='human' AND o.chat_id<>'' AND o.created_at>?)`,
		scope.WorkspaceID, scope.ArtifactID, tsformat.Format(since)).Scan(&saved)
	return saved, err
}

// signatureBroken reports whether a version with this file was already saved
// over a signed one, so its signature does not match it any more.
func (p *sheetRecalculations) signatureBroken(ctx context.Context, job sheetRecalculationJob) (broken bool, err error) {
	err = p.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM craft_version_signature_breaks s
		JOIN artifact_versions v ON v.workspace_id=s.workspace_id AND v.page_id=s.page_id AND v.version=s.version
		JOIN json_each(v.manifest_json,'$.files') f ON f.key=json_extract(v.manifest_json,'$.entry_point')
		WHERE s.workspace_id=? AND s.page_id=? AND json_extract(f.value,'$.hash')=?)`,
		job.scope.WorkspaceID, job.scope.ArtifactID, job.sha256).Scan(&broken)
	return broken, err
}

func (p *sheetRecalculations) store(application craftNativeApplication) *mooring.NativeStore {
	cfg := application.Store
	cfg.Enabled = true
	cfg.Leases = p.d.human.leases
	cfg.Published = p.d.human.versionPublished()
	cfg.Authorize = func(context.Context, *sql.Tx, mooring.EditLeaseScope, string) (mooring.EditLeasePrincipal, error) {
		return mooring.EditLeasePrincipal{}, errCraftNativeAccess // this store only saves a recalculation
	}
	return mooring.NewNativeStore(p.db, cfg)
}

func (p *sheetRecalculations) save(ctx context.Context, store *mooring.NativeStore, job sheetRecalculationJob, base int64, file []byte, changed int, found sheetOutcome, signed bool, report sheetresults.Report) error {
	message := fmt.Sprintf("Recalculated automatically (%d results changed)", changed)
	if changed == 1 {
		message = "Recalculated automatically (1 result changed)"
	}
	if job.accepted {
		message = "Prepared for editing: Crewship cannot calculate some of the formulas"
	}
	_, err := store.SaveRecalculated(ctx, job.scope, base, file, message, func(ctx context.Context, tx *sql.Tx, r artifacts.VersionReceipt, native []byte) error {
		if err := recordCraftSheetSaved(ctx, tx, craftSheetSaved{WorkspaceID: job.scope.WorkspaceID, PageID: job.scope.ArtifactID, Version: r.Version,
			Source: craftSheetSavedByRecalculation, Application: craftapps.Sheet, Native: native}); err != nil {
			return err
		}
		if signed {
			if err := recordCraftSignatureBreak(ctx, tx, job.scope.WorkspaceID, job.scope.ArtifactID, r.Version); err != nil {
				return err
			}
		}
		now := tsformat.Format(time.Now())
		_, err := tx.ExecContext(ctx, `INSERT INTO sheet_recalculations(page_id,source_sha256,workspace_id,state,reason,cells,kept,unknown,evaluated_by,created_at,updated_at)
			SELECT h.page_id,b.hash,h.workspace_id,?,?,?,?,?,?,?,?`+sheetHeadFile+` AND h.page_id=? AND h.workspace_id=?
			ON CONFLICT(page_id,source_sha256) DO UPDATE SET state=excluded.state,reason=excluded.reason,cells=excluded.cells,kept=excluded.kept,unknown=excluded.unknown,evaluated_by=excluded.evaluated_by,updated_at=excluded.updated_at`,
			found.state(), found.reason, sheetRecalculationList(found.cells), len(found.cells), found.unknown, job.evaluator, now, now, job.scope.ArtifactID, job.scope.WorkspaceID)
		if err != nil {
			return err
		}
		// The file this was calculated from stays as it was, in the history or
		// even shared: its own results are still not to be trusted. Those of a
		// file another program calculated are what they were.
		before, why := "failed", sheetEarlierVersion
		if job.accepted {
			before, why = "incomplete", "functions"
			if !report.Requested && report.Missing == 0 {
				why = sheetForeign
			}
		}
		if _, err = tx.ExecContext(ctx, `UPDATE sheet_recalculations SET state=?,reason=?,updated_at=? WHERE page_id=? AND source_sha256=?
			AND source_sha256<>(SELECT b.hash`+sheetHeadFile+` AND h.page_id=? AND h.workspace_id=?)`, before, why, now, job.scope.ArtifactID, job.sha256, job.scope.ArtifactID, job.scope.WorkspaceID); err != nil {
			return err
		}
		// Whoever decided to edit it saw the formulas without a result. When
		// there are no others now, they are not asked again.
		// Who accepted #NAME? accepted it in the totals too.
		if job.accepted {
			if _, err = tx.ExecContext(ctx, `UPDATE sheet_calculation_confirmations SET cells=?,kept=? WHERE page_id=? AND source_sha256=? AND purpose='edit'`,
				sheetRecalculationList(found.cells), len(found.cells), job.scope.ArtifactID, job.sha256); err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, `UPDATE sheet_calculation_confirmations SET version=?,source_sha256=(SELECT b.hash`+sheetHeadFile+` AND h.page_id=? AND h.workspace_id=?)
			WHERE page_id=? AND source_sha256=? AND purpose='edit'`, r.Version, job.scope.ArtifactID, job.scope.WorkspaceID, job.scope.ArtifactID, job.sha256)
		return err
	})
	return err
}
