package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/craftsession"
	"github.com/crewship-ai/crewship/internal/mooring"
	"github.com/crewship-ai/crewship/internal/sheetedit"
	"github.com/crewship-ai/crewship/internal/sheetproof"
)

// gridCraftEditTool changes a whole workbook in one call (internal/sheetedit).
// It saves through the same path as the other structural tools: ledger, lease,
// CAS and audit, and undo is the version before.
const gridCraftEditTool = "edit_workbook"

// gridCraftEditOffered: the policy does not hold the tool back.
var gridCraftEditOffered = slices.ContainsFunc(craftagent.MustPolicy(craftapps.Sheet).Tools, func(t craftagent.PolicyTool) bool {
	return t.Name == gridCraftEditTool && t.Blocked == ""
})

// sheetFormat is the file format of a workbook by its name.
func sheetFormat(name string) string {
	if strings.HasSuffix(strings.ToLower(name), ".xlsm") {
		return "xlsm"
	}
	return "xlsx"
}

// sheetAgentWrites: this run may change this workbook.
func (m *craftNativeAgentManager) sheetAgentWrites(ctx context.Context, e *craftNativeAgentEntry) bool {
	return !e.chat.viaAgentFiles && m.gridCraftMCPWriteAllowed(ctx, nil, &e.chat.authority) && m.directMandate(ctx, e) == nil && m.chatRunWritable(ctx, e)
}

// sheetEditEngine is what runs edit_workbook on a workbook of this format, nil
// where the policy, the server or the workspace does not have it.
func (m *craftNativeAgentManager) sheetEditEngine(ctx context.Context, workspaceID string, qualified qualifiedNativeDocumentProfile, format string) sheetedit.Engine {
	tool, _ := craftagent.MustPolicy(craftapps.Sheet).Tool(gridCraftEditTool)
	if !gridCraftEditOffered || !slices.Contains(tool.Formats, format) || m.config.SheetEdit == nil || m.config.GridCraftMCPStructural == nil ||
		!(craftagent.DBFlags{DB: m.human.pages.db}).Enabled(ctx, workspaceID, gridCraftStructuralFlagApp) {
		return nil
	}
	return m.config.SheetEdit(qualified.profile)
}

// sheetEditOffered: craft_tools offers edit_workbook to this run for this
// workbook. Both routes ask here before they send an agent to it.
func (m *craftNativeAgentManager) sheetEditOffered(ctx context.Context, e *craftNativeAgentEntry, qualified qualifiedNativeDocumentProfile, format string) bool {
	workspaceID := e.grant.Scope.WorkspaceID
	return qualified.application.Store.Format == mooring.NativeFormatWorkbook &&
		m.sheetEditEngine(ctx, workspaceID, qualified, format) != nil &&
		(craftagent.DBFlags{DB: m.human.pages.db}).Enabled(ctx, workspaceID, craftapps.Sheet) &&
		m.sheetAgentWrites(ctx, e)
}

// What a read of a workbook says of the tool, for one made here and for one from
// another program.
const (
	gridCraftEditNext    = "To change this workbook call edit_workbook once: it writes values, formulas and formats (bold, number formats, colours, widths) and makes charts and sheets in one saved version. Do not write values with another tool first."
	gridCraftInPlaceNext = "To change formats, colours, borders, column widths, frozen rows or the filter of this workbook call edit_workbook once for all of them; it sorts a list too, in a call of its own. For values use write_range or set_cell."
)

// gridCraftSortNote ends the description of write_range. An agent that sorts by
// itself rewrites the whole list, and gets the order of Czech letters wrong.
const gridCraftSortNote = " Never sort rows with it: call craft_tools with tool=\"edit_workbook\", then craft_call with its sort, which moves whole rows and knows the order of Czech and Slovak letters."

// craftDocumentsStartWait bounds the reading for craft_documents, which
// answers without it as well.
const craftDocumentsStartWait = 8 * time.Second

// craftDocumentsStart adds to the first workbook edit_workbook can change what
// the first change needs, once in the whole list: the schemas are the same for
// all. The agent would otherwise look for a tool for each step.
func (m *craftNativeAgentManager) craftDocumentsStart(r *http.Request, a *artifactRunAuthority, documents []craftAgentDocumentLine) {
	if !gridCraftEditOffered {
		return
	}
	timed, cancel := context.WithTimeout(r.Context(), craftDocumentsStartWait)
	defer cancel()
	i := slices.IndexFunc(documents, func(d craftAgentDocumentLine) bool {
		return d.App == craftapps.Sheet && d.Write && d.Enabled && m.sheetMadeHere(timed, a.WorkspaceID, d.PageID)
	})
	if i < 0 {
		return
	}
	d := &documents[i]
	start := m.craftCreateStart(r.WithContext(timed), a, &craftCreated{PageID: d.PageID, App: d.App})
	if start == nil {
		return
	}
	if _, ok := start.Schemas[gridCraftEditTool]; ok {
		d.Start = start
	}
}

// gridCraftWorkbookEdit is one such call, and what came of it.
type gridCraftWorkbookEdit struct {
	engine sheetedit.Engine
	// inPlace: another program made the workbook, so its file is changed itself.
	inPlace bool
	request sheetedit.Request
	result  sheetedit.Result
	failed  error
}

func newGridCraftWorkbookEdit(engine sheetedit.Engine, inPlace bool, params json.RawMessage) (*gridCraftWorkbookEdit, error) {
	request, err := sheetedit.Parse(params, CraftAgentFormulaRefusal)
	return &gridCraftWorkbookEdit{engine: engine, inPlace: inPlace, request: request}, err
}

// apply is the write between the lease and the save.
func (w *gridCraftWorkbookEdit) apply(ctx context.Context, base []byte) ([]byte, error) {
	started := time.Now()
	if w.inPlace {
		w.result, w.failed = w.request.ApplyInPlace(ctx, w.engine, base)
	} else {
		w.result, w.failed = w.request.Apply(ctx, w.engine, base)
	}
	craftsession.RecordWritePhase(ctx, "workbook_edit", 1, time.Since(started))
	var problem *sheetedit.Problem
	var differs sheetproof.Differences
	switch {
	case w.failed == nil:
		return w.result.File, nil
	case errors.As(w.failed, &problem) && problem.Locked:
		return nil, craftNativeChatRefusal{reason: CraftSheetReasonProtected}
	case errors.As(w.failed, &problem), errors.Is(w.failed, sheetedit.ErrWorkbookTooLarge):
		return nil, craftNativeChatRefusal{reason: CraftSheetReasonInvalid}
	case errors.As(w.failed, &differs), errors.Is(w.failed, sheetedit.ErrResults):
		return nil, sheetApplyPhase(ctx, sheetApplyVerify, &craftsession.FidelityLossError{})
	default:
		return nil, sheetApplyPhase(ctx, sheetApplyWrite, w.failed)
	}
}

// gridCraftEditInstead: agents repeat a refused call unless told what to do.
const gridCraftEditInstead = "Nothing was saved. Do not send this request again, also not in parts. If write_range, set_cell and insert_chart can do what the person asked for, use them; otherwise tell the person what could not be done."

// gridCraftEditSmaller: this call was too large to check, not the workbook.
const gridCraftEditSmaller = "Nothing was saved. If this call wrote many cells, send fewer of them with a new request_id. If it was a small change, use write_range, set_cell, insert_chart and insert_sheet if they can do what the person asked for; otherwise tell the person what could not be done."

// gridCraftEditFailures remembers where edit_workbook could not do its work,
// so that the single tools it stands in for are offered there. Each of them
// checks what it saves by itself. A record is of one version of a workbook: of
// every run when the workbook is too large, else of the run that failed.
type gridCraftEditFailures struct {
	mu   sync.Mutex
	list map[gridCraftEditFailure]time.Time
}

type gridCraftEditFailure struct {
	workspaceID, pageID string
	version             int64
	runID               string // "" for every run
}

const (
	maxEditFailures = 256
	editFailureLife = time.Hour
)

func (f *gridCraftEditFailures) note(workspaceID, pageID string, version int64, runID string, failed error) {
	var differs sheetproof.Differences
	switch {
	case errors.Is(failed, sheetedit.ErrWorkbookTooLarge):
		runID = ""
	case runID == "":
		return
	case errors.As(failed, &differs), errors.Is(failed, sheetedit.ErrResults), errors.Is(failed, sheetproof.ErrTooLarge):
	default:
		return
	}
	now := time.Now()
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.list == nil {
		f.list = map[gridCraftEditFailure]time.Time{}
	}
	f.list[gridCraftEditFailure{workspaceID, pageID, version, runID}] = now
	for key, at := range f.list {
		if now.Sub(at) > editFailureLife {
			delete(f.list, key)
		}
	}
	for len(f.list) > maxEditFailures {
		var oldest gridCraftEditFailure
		first := now.Add(time.Second)
		for key, at := range f.list {
			if at.Before(first) {
				oldest, first = key, at
			}
		}
		delete(f.list, oldest)
	}
}

func (f *gridCraftEditFailures) has(workspaceID, pageID string, version int64, runID string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, run := range []string{"", runID} {
		if at, ok := f.list[gridCraftEditFailure{workspaceID, pageID, version, run}]; ok && time.Since(at) <= editFailureLife {
			return true
		}
	}
	return false
}

// editStandsIn: edit_workbook takes the place of the single structural tools.
func (g *gridCraftAgentAdapter) editStandsIn(ctx context.Context, doc craftagent.Document) bool {
	return gridCraftEditOffered && !g.m.editFailures.has(doc.WorkspaceID, doc.PageID, doc.Head, g.e.chat.authority.RunID) &&
		g.m.sheetMadeHere(ctx, doc.WorkspaceID, doc.PageID)
}

// detail tells the agent which parameter is wrong and why, or what the saved
// file would not have held. An engine's own failure stays in the log.
func (w *gridCraftWorkbookEdit) detail(err error) any {
	var problem *sheetedit.Problem
	var differs sheetproof.Differences
	switch {
	case errors.As(err, &problem):
		return problem
	case errors.As(err, &differs):
		return map[string]string{"why": "the workbook would not have held exactly what was asked for: " + differs.Error(), "next": gridCraftEditInstead}
	case errors.Is(err, sheetedit.ErrResults):
		return map[string]string{"why": "the results of its formulas could not be confirmed", "next": gridCraftEditInstead}
	case errors.Is(err, sheetedit.ErrWorkbookTooLarge):
		return map[string]string{"why": err.Error(), "next": gridCraftEditInstead}
	case errors.Is(err, sheetproof.ErrTooLarge):
		return map[string]string{"why": "this change is too large to check in one call", "next": gridCraftEditSmaller}
	default:
		return nil
	}
}

func (w *gridCraftWorkbookEdit) summary() *craftNativeChangeSummary {
	plan := w.result.Plan
	out := &craftNativeChangeSummary{CellsChanged: plan.Cells, Sheets: plan.Sheets, Ranges: plan.Areas}
	if len(out.Ranges) > craftNativeSummaryRanges {
		out.Ranges, out.Truncated = out.Ranges[:craftNativeSummaryRanges], true
	}
	return out
}

// maxHandoffChanges is how many changes an open editor reads of one version.
const maxHandoffChanges = 200

// changes tells an open editor what to do with cells a person has not saved:
// whether every address still names the cell it named, which cells were
// written, and which sheets came, went or have another name.
func (w *gridCraftWorkbookEdit) changes() []craftagent.Change {
	plan := w.result.Plan
	addresses := "kept"
	if plan.Moved {
		addresses = "moved"
	}
	out := []craftagent.Change{{Kind: "addresses", Target: addresses}}
	for _, name := range plan.Gone {
		out = append(out, craftagent.Change{Kind: "sheet_deleted", Target: name})
	}
	for _, s := range plan.Change.Sheets {
		switch {
		case s.From == "":
			out = append(out, craftagent.Change{Kind: "sheet_added", Target: s.Name})
		case s.From != s.Name:
			out = append(out, craftagent.Change{Kind: "sheet_renamed", Target: s.Name})
		}
	}
	areas := plan.Areas
	room := maxHandoffChanges - len(out)
	if len(areas) > room {
		areas = areas[:room-1]
	}
	for i, a := range areas {
		out = append(out, craftagent.Change{Kind: "range", Target: a, Count: plan.Sizes[i]})
	}
	if left := len(plan.Areas) - len(areas); left > 0 {
		out = append(out, craftagent.Change{Kind: "truncated", Count: left})
	}
	return out
}

func (w *gridCraftWorkbookEdit) stored() json.RawMessage {
	raw, err := json.Marshal(w.result.Saved)
	if err != nil {
		return nil
	}
	return raw
}

// sheetMadeHere: the workbook began as the empty one Crewship starts with, and
// no file was put in its place later. Only such a workbook is known to hold
// nothing the engine would write in other words.
func (m *craftNativeAgentManager) sheetMadeHere(ctx context.Context, workspaceID, pageID string) bool {
	_, blank, ok := craftapps.Blank(craftapps.Sheet)
	if !ok {
		return false
	}
	digest := sha256.Sum256(blank)
	var here bool
	err := m.human.pages.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM artifact_versions v, json_each(v.manifest_json,'$.files') f
  WHERE v.workspace_id=? AND v.page_id=? AND v.version=1 AND f.key=json_extract(v.manifest_json,'$.entry_point') AND json_extract(f.value,'$.hash')=?)
 AND NOT EXISTS(SELECT 1 FROM audit_logs a WHERE a.workspace_id=? AND a.entity_type='page' AND a.entity_id=? AND a.action=? AND json_extract(a.metadata,'$.source')=?)`,
		workspaceID, pageID, hex.EncodeToString(digest[:]), workspaceID, pageID, auditActionCraftSheetSaved, craftSheetSavedByImport).Scan(&here)
	return err == nil && here
}
