package api

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/craftsession"
	"github.com/crewship-ai/crewship/internal/sheetproof"
)

// For structural edits, the hosted GridCraft
// worker runs the official tool or command, its preserving package writer saves the change in
// place (or refuses it), and the host proves the saved package with a narrow verifier of the
// change's class before it stores a new version. Undo is a new version (the bytes before).
//
// What is offered is decided in one place each: the policy (policy/gridcraft.json) declares the
// tool; the structural engine lists it only when its writer can save that class
// (x-crewship-class / x-crewship-commands); the host offers it only when it has a verifier for it
// (gridCraftStructuralOps). The catalog is the intersection (craftagent.BuildCatalog).

// gridCraftStructuralOp is one structural operation the host can verify.
type gridCraftStructuralOp struct {
	// upstream is the engine's tool name or command id.
	upstream string
	// engineClass is the class the engine's catalog must report for it.
	engineClass string
	// kind is the footprint kind of the worker's plan.
	kind string
	// verify proves a candidate of this class against its base.
	verify func(ctx context.Context, base, candidate []byte) []craftsession.FidelityPart
	// schema is the input of a command (an engine tool brings its own).
	schema string
	// description is said to the agent for a command.
	description string
}

var gridCraftStructuralOps = map[string]gridCraftStructuralOp{
	"home.insertSheet": {upstream: "home.insertSheet", engineClass: "sheets", kind: "sheet", verify: craftWorkbookSheetAddLost,
		description: "Insert one empty worksheet immediately after the active worksheet. Supply a new unique name.",
		schema:      `{"type":"object","additionalProperties":false,"required":["name"],"properties":{"name":{"type":"string","minLength":1,"maxLength":31}}}`},
	"insert_chart": {upstream: "insert_chart", engineClass: "add_charts", kind: "format", verify: craftWorkbookChartAddLost},
	"home.columnWidth": {upstream: "home.columnWidth", engineClass: "lines", kind: "columns", verify: craftWorkbookLinesLost,
		description: "Set the width of whole columns (Excel's Column Width). cols is a column range like \"B:B\" or \"Sales!B:D\"; width is in pixels, chars in characters.",
		schema:      `{"type":"object","additionalProperties":false,"required":["cols"],"properties":{"cols":{"type":"string","maxLength":64},"width":{"type":"number","minimum":0,"maximum":4000},"chars":{"type":"number","minimum":0,"maximum":255},"sheet":{"type":"string","maxLength":31}}}`},
	"home.rowHeight": {upstream: "home.rowHeight", engineClass: "lines", kind: "rows", verify: craftWorkbookLinesLost,
		description: "Set the height of whole rows (Excel's Row Height). rows is a row range like \"1:1\" or \"Sales!2:5\"; height is in pixels, points in points.",
		schema:      `{"type":"object","additionalProperties":false,"required":["rows"],"properties":{"rows":{"type":"string","maxLength":64},"height":{"type":"number","minimum":0,"maximum":2000},"points":{"type":"number","minimum":0,"maximum":409},"sheet":{"type":"string","maxLength":31}}}`},
}

// gridCraftStructuralKey carries the structural operation of a craft_call into
// gridCraftMCPWrite. Only the contract's Commit sets it: the older gridcraft-mcp
// route stays content only.
type gridCraftStructuralKey struct{}

// gridCraftStructuralRun is one structural write: the operation, and what the worker said with
// its snapshot (filled by the apply step).
type gridCraftStructuralRun struct {
	op        gridCraftStructuralOp
	footprint gridCraftStructuralFootprint
	// edit is a change to the whole workbook, which has no single footprint.
	edit *gridCraftWorkbookEdit
	// saved finishes the craft_call ledger row (craft_agent_requests) in the transaction that
	// saves version with the bytes' hash, so the version is announced to open editors and
	// undoable across a restart, and a committed version is never left "pending".
	saved func(ctx context.Context, tx *sql.Tx, version int64, hash string) error
	// lock names the lock that forbids the change (craftWorkbookLockWhy).
	lock string
}

type gridCraftStructuralFootprint struct {
	Sheet string `json:"sheet"`
	Range string `json:"range"`
	Kind  string `json:"kind"`
}

// gridCraftStructuralEngineCall is the hosted worker's call for a structural operation: the
// engine tool itself, or execute_command with the command id.
func gridCraftStructuralEngineCall(op gridCraftStructuralOp, params json.RawMessage) (gridCraftMCPToolCall, error) {
	if len(params) == 0 {
		params = json.RawMessage(`{}`)
	}
	var object map[string]json.RawMessage
	if json.Unmarshal(params, &object) != nil || object == nil {
		return gridCraftMCPToolCall{}, ErrCraftNativeAgentEngine
	}
	if !strings.Contains(op.upstream, ".") {
		return gridCraftMCPToolCall{Name: op.upstream, Arguments: params}, nil
	}
	args, err := json.Marshal(map[string]any{"command": op.upstream, "params": json.RawMessage(params)})
	if err != nil {
		return gridCraftMCPToolCall{}, err
	}
	return gridCraftMCPToolCall{Name: "execute_command", Arguments: args}, nil
}

// gridCraftStructuralPlan asks the worker to plan the call and checks the plan names the same
// tool and command, a sheet, and the footprint kind of the operation. The worker re-plans at
// apply and refuses a different plan; what is saved is proven by the class verifier.
func gridCraftStructuralPlan(ctx context.Context, session *craftsession.HostedWriter, call gridCraftMCPToolCall, run *gridCraftStructuralRun) (gridCraftMCPPreparedWrite, error) {
	raw, err := session.HostedCall(ctx, "crewship.prepare", call)
	reply, err := gridCraftMCPWorkerResult(raw, err)
	if err != nil {
		return gridCraftMCPPreparedWrite{}, err
	}
	var plan struct {
		Tool      string                       `json:"tool"`
		Command   string                       `json:"command"`
		Footprint gridCraftStructuralFootprint `json:"footprint"`
	}
	want := run.op.upstream
	if want == "insert_chart" {
		want = "insert.chart"
	}
	if json.Unmarshal(reply.Plan, &plan) != nil || plan.Tool != call.Name || plan.Command != want ||
		plan.Footprint.Kind != run.op.kind || plan.Footprint.Sheet == "" || len(plan.Footprint.Sheet) > 128 || plan.Footprint.Range == "" || len(plan.Footprint.Range) > 64 {
		return gridCraftMCPPreparedWrite{}, errors.Join(ErrCraftNativeAgentEngine, craftsession.ErrInvalidOutput)
	}
	if want == "home.insertSheet" {
		var request struct{ Params struct{ Name string } }
		if json.Unmarshal(call.Arguments, &request) != nil || request.Params.Name != plan.Footprint.Sheet || plan.Footprint.Range != "A1" {
			return gridCraftMCPPreparedWrite{}, craftsession.ErrInvalidOutput
		}
	}
	run.footprint = plan.Footprint
	// The applied commands as the ledger and the card know them: where, never the arguments.
	commands, err := json.Marshal([]any{map[string]any{"command": "structure." + run.op.engineClass,
		"params": map[string]string{"sheet": plan.Footprint.Sheet, "range": plan.Footprint.Range, "kind": plan.Footprint.Kind}}})
	if err != nil {
		return gridCraftMCPPreparedWrite{}, err
	}
	return gridCraftMCPPreparedWrite{commands: commands, worker: reply.Plan}, nil
}

// gridCraftStructuralApply runs the planned call, snapshots through the preserving writer and
// proves the candidate with the operation's verifier.
func gridCraftStructuralApply(ctx context.Context, session *craftsession.HostedWriter, closeSession func(), base []byte, call gridCraftMCPToolCall, plan gridCraftMCPPreparedWrite, run *gridCraftStructuralRun, notes *craftsession.SnapshotNotes) ([]byte, error) {
	candidate, err := gridCraftMCPRunAndSnapshot(ctx, session, closeSession, call, plan, notes)
	if err != nil {
		return nil, err
	}
	started := time.Now()
	lost := run.op.verify(ctx, base, candidate)
	if run.op.upstream == "home.insertSheet" && len(lost) == 0 {
		old, ok := craftWorkbookSheetNames(base)
		next, valid := craftWorkbookSheetNames(candidate)
		if !ok || !valid || old[run.footprint.Sheet] || !next[run.footprint.Sheet] {
			return nil, craftsession.ErrInvalidOutput
		}
	}
	craftsession.RecordWritePhase(ctx, "package_fidelity", 1, time.Since(started))
	if len(lost) != 0 {
		return nil, sheetApplyPhase(ctx, sheetApplyVerify, &craftsession.FidelityLossError{Parts: lost})
	}
	return candidate, nil
}

// gridCraftMCPRunAndSnapshot applies one planned call in the hosted worker and returns its
// workbook snapshot, recording what the worker reported with it.
func gridCraftMCPRunAndSnapshot(ctx context.Context, session *craftsession.HostedWriter, closeSession func(), call gridCraftMCPToolCall, plan gridCraftMCPPreparedWrite, notes *craftsession.SnapshotNotes) ([]byte, error) {
	started := time.Now()
	raw, err := session.HostedCall(ctx, "crewship.apply", map[string]any{"name": call.Name, "arguments": call.Arguments, "plan": plan.worker})
	craftsession.RecordWritePhase(ctx, "wasi_apply_and_recalc", 1, time.Since(started))
	reply, err := gridCraftMCPWorkerResult(raw, err)
	var result struct {
		IsError *bool `json:"isError"`
	}
	if err != nil {
		return nil, sheetApplyPhase(ctx, sheetApplyWrite, err)
	}
	if json.Unmarshal(reply.Result, &result) != nil || result.IsError == nil {
		return nil, sheetApplyPhase(ctx, sheetApplyWrite, craftsession.ErrInvalidOutput)
	}
	if *result.IsError {
		return nil, sheetApplyPhase(ctx, sheetApplyWrite, craftsession.ErrRefused)
	}
	started = time.Now()
	candidate, err := session.Snapshot(ctx)
	craftsession.RecordWritePhase(ctx, "export", 1, time.Since(started))
	if notes != nil && err == nil {
		*notes = session.LastSnapshotNotes()
	}
	closeSession()
	if err != nil {
		return nil, sheetApplyPhase(ctx, sheetApplySnapshot, err)
	}
	return candidate, nil
}

// craftUnrefreshedChartWarnings says which chart references kept cached points the save could
// not prove current: the person and the agent see it, the data is never silently stale.
func craftUnrefreshedChartWarnings(notes craftsession.SnapshotNotes) []string {
	if len(notes.Unrefreshed) == 0 {
		return nil
	}
	refs := make([]string, 0, min(len(notes.Unrefreshed), 5))
	for i, u := range notes.Unrefreshed {
		if i == 5 {
			break
		}
		refs = append(refs, u.Ref)
	}
	more := ""
	if n := len(notes.Unrefreshed) - len(refs); n > 0 {
		more = fmt.Sprintf(" and %d more", n)
	}
	return []string{fmt.Sprintf("chart_cache_unrefreshed: a chart in this workbook shows cached points for %s%s that this save could not update; Excel redraws it from the cells, a preview may show the old values", strings.Join(refs, ", "), more)}
}

// craftAgentCallSHA identifies a call as craftagent.Service does (tool, params, base), so a
// request id reused with other arguments is refused by the same ledger.
func craftAgentCallSHA(call craftagent.Call) string {
	raw, _ := json.Marshal(struct {
		Tool   string          `json:"tool"`
		Params json.RawMessage `json:"params"`
		Base   int64           `json:"base"`
	}{call.Tool, call.Params, call.BaseVersion})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// finishRefused settles a refused request as core's Service does: a refusal whose hint is
// "send the same request_id again" (busy, in flight) gives the claim back so that retry runs,
// an uncertain one leaves it to expire, and any other refusal is the request's final answer.
func (g *gridCraftAgentAdapter) finishRefused(ctx context.Context, ledger *craftAgentDBLedger, b craftagent.Binding, out craftagent.Outcome) craftagent.Outcome {
	ctx = context.WithoutCancel(ctx)
	switch {
	case out.Refusal == nil, out.Refusal.Reason == craftagent.ReasonUncertain:
	case out.Refusal.Retry == craftagent.RetrySameRequest:
		_ = ledger.Abandon(ctx, b, out.RequestID)
	default:
		_ = ledger.Finish(ctx, b, out.RequestID, out)
	}
	return out
}

// gridCraftAgentAttempts bounds how often one craft_call request is retried after a refusal
// that asked for the same request_id again.
const gridCraftAgentAttempts = 16

// gridCraftAgentInvocation is the Sheet write invocation of a craft_call request. The Sheet
// ledger keeps a refusal as the final answer of its invocation, so a request refused with
// "send the same request_id again" (engine busy, an expired claim) moves to its next attempt:
// the retry runs the engine. A saved, pending or finally refused attempt keeps its invocation,
// so the retry replays it and nothing is saved twice.
func (m *craftNativeAgentManager) gridCraftAgentInvocation(ctx context.Context, e *craftNativeAgentEntry, enginePin, requestID string) string {
	a := e.chat.authority
	invocation := "craftagent:" + requestID
	for attempt := 1; attempt < gridCraftAgentAttempts; attempt++ {
		var state, reason string
		err := m.human.pages.db.QueryRowContext(ctx, `SELECT state, coalesce(reason,'') FROM chat_sheet_apply_audits
			WHERE chat_id=? AND run_id=? AND request_id=?`, a.ChatID, a.RunID, gridCraftMCPRequestID(e.grant.Scope, enginePin, invocation)).Scan(&state, &reason)
		if err != nil || state != "refused" || gridCraftAgentRefusal(reason).Retry != craftagent.RetrySameRequest {
			return invocation
		}
		invocation = "craftagent:" + requestID + "#" + strconv.Itoa(attempt)
	}
	return invocation
}

// commitStructural saves one structural tool call through the hardened hosted write path (the
// Sheet ledger, lease, CAS and audit of gridCraftMCPWrite) on the structural worker, claimed in
// the craft_call ledger (craft_agent_requests) whose row is finished in the saving transaction.
// The open editor learns of the version from its stream (agent_version) and adopts the saved
// bytes (adopt_bytes), keeping the person's unsaved cells on top.
func (g *gridCraftAgentAdapter) commitStructural(ctx context.Context, b craftagent.Binding, t craftagent.Tool, call craftagent.Call) (craftagent.Outcome, error) {
	op, ok := gridCraftStructuralOps[t.Upstream]
	if t.Upstream == "" {
		op, ok = gridCraftStructuralOps[t.Name]
	}
	manager, mode := g.structural, craftagent.HandoffAdopt
	run := &gridCraftStructuralRun{op: op}
	var engineCall gridCraftMCPToolCall
	var err error
	if t.Name == gridCraftEditTool && g.edit != nil {
		// A request that can't be read never claims its request_id.
		run.edit, err = newGridCraftWorkbookEdit(g.edit, !g.m.sheetMadeHere(ctx, b.WorkspaceID, b.Document.PageID), call.Params)
		if err != nil {
			return craftagent.Outcome{}, craftagent.Refuse(craftagent.ReasonInvalid, run.edit.detail(err))
		}
		// Sheets may be renamed or gone: the open editor loads the version anew.
		manager, mode = g.manager, craftagent.HandoffReload
		engineCall = gridCraftMCPToolCall{Name: gridCraftEditTool, Arguments: call.Params}
	} else {
		if !ok || g.structural == nil {
			return craftagent.Outcome{}, craftagent.Refuse(craftagent.ReasonNotSavable, nil)
		}
		if engineCall, err = gridCraftStructuralEngineCall(op, call.Params); err != nil {
			return craftagent.Outcome{}, craftagent.Refuse(craftagent.ReasonInvalid, nil)
		}
	}
	ledger := &craftAgentDBLedger{m: g.m}
	hash := craftAgentCallSHA(call)
	prior, err := ledger.Claim(ctx, b, call.RequestID, hash)
	if err != nil {
		return craftagent.Outcome{}, err
	}
	if prior != nil {
		replay := *prior
		replay.Replayed = true
		return replay, nil
	}
	refused := func(r *craftagent.Refusal, auditID string) (craftagent.Outcome, error) {
		return g.finishRefused(ctx, ledger, b, craftagent.Outcome{Status: craftagent.StatusRefused, App: b.Document.App, PageID: b.Document.PageID, Tool: t.Name,
			BaseVersion: call.BaseVersion, RequestID: call.RequestID, AuditID: auditID, Refusal: r}), nil
	}
	saved := func(version int64, contentHash string) craftagent.Outcome {
		changes := []craftagent.Change{{Kind: op.engineClass, Target: craftSheetRef(run.footprint.Sheet, run.footprint.Range), Count: 1}}
		var stored json.RawMessage
		if run.edit != nil {
			changes, stored = run.edit.changes(), run.edit.stored()
		}
		return craftagent.Outcome{Status: craftagent.StatusSaved, App: b.Document.App, PageID: b.Document.PageID, Tool: t.Name,
			Version: version, BaseVersion: call.BaseVersion, RequestID: call.RequestID, Changes: changes, Stored: stored,
			Editor: &craftagent.HandoffEvent{Type: craftagent.HandoffEventType, App: b.Document.App, PageID: b.Document.PageID,
				Version: strconv.FormatInt(version, 10), BaseVersion: strconv.FormatInt(call.BaseVersion, 10), ContentHash: contentHash,
				Mode: mode, Tool: t.Name, RequestID: call.RequestID, Changes: changes, AgentID: b.AgentID, RunID: b.RunID}}
	}
	run.saved = func(ctx context.Context, tx *sql.Tx, version int64, contentHash string) error {
		out := saved(version, contentHash)
		rec := craftagent.AuditRecord{Binding: b, Tool: t.Name, Class: t.Class, Access: t.Access, RequestID: call.RequestID,
			BaseVersion: call.BaseVersion, Version: version, Status: craftagent.StatusSaved, Changes: out.Changes, ParamsSHA256: hash, Handoff: mode}
		return craftAgentLedgerSavedTx(ctx, tx, rec, out)
	}
	ctx = context.WithValue(ctx, gridCraftMCPReceiverWriteKey{}, true)
	ctx = context.WithValue(ctx, gridCraftStructuralKey{}, run)
	reply, reason := g.m.gridCraftMCPWrite(ctx, g.e, g.qualified, manager, engineCall, call.BaseVersion, g.m.gridCraftAgentInvocation(ctx, g.e, g.store.EnginePin(), call.RequestID))
	if reason != "" {
		return refused(gridCraftStructuralWhy(gridCraftAgentRefusal(reason), t.Name, call.Params, run.lock), "")
	}
	isError, text := gridCraftAgentReplyText(reply)
	if isError {
		var r struct {
			Reason  string `json:"reason"`
			AuditID string `json:"audit_id"`
		}
		_ = json.Unmarshal([]byte(text), &r)
		refusal := gridCraftStructuralWhy(gridCraftAgentRefusal(r.Reason), t.Name, call.Params, run.lock)
		if run.edit != nil && run.edit.failed != nil {
			g.m.editFailures.note(b.Document.WorkspaceID, b.Document.PageID, call.BaseVersion, b.RunID, run.edit.failed)
			refusal.Detail = run.edit.detail(run.edit.failed)
			if differs := (sheetproof.Differences)(nil); errors.As(run.edit.failed, &differs) && len(differs) > 0 {
				refusal.Message += " What would differ: " + differs[0].Where + ": " + differs[0].What + "."
			}
		}
		return refused(refusal, r.AuditID)
	}
	var result craftNativeChatApplyResult
	if json.Unmarshal([]byte(text), &result) != nil {
		return craftagent.Outcome{}, craftagent.Refuse(craftagent.ReasonUncertain, nil)
	}
	if result.Version == result.BaseVersion {
		out := craftagent.Outcome{Status: craftagent.StatusUnchanged, App: b.Document.App, PageID: b.Document.PageID, Tool: t.Name,
			Version: result.Version, BaseVersion: result.BaseVersion, RequestID: call.RequestID, AuditID: result.OperationID}
		_ = ledger.Finish(context.WithoutCancel(ctx), b, call.RequestID, out)
		return out, nil
	}
	out := saved(result.Version, result.ContentHash)
	out.BaseVersion, out.Warnings, out.AuditID = result.BaseVersion, result.Warnings, result.OperationID
	// The row is already done (saved in the transaction); this adds what the save did not know.
	_ = ledger.Finish(context.WithoutCancel(ctx), b, call.RequestID, out)
	g.m.human.agentVersions.signal(g.e.grant.Scope)
	return out, nil
}

func craftSheetRef(sheet, area string) string {
	if sheet == "" {
		return area
	}
	return "'" + strings.ReplaceAll(sheet, "'", "''") + "'!" + area
}

// undoStructural undoes a version an agent saved on this document with a structural tool (the
// durable ledger knows it, across a restart): the version before it becomes a new version,
// history is never rewritten. Only while that version is still the head; after anyone saved,
// the person compares first.
func (g *gridCraftAgentAdapter) undoStructural(ctx context.Context, b craftagent.Binding, version int64, requestID string) craftagent.Outcome {
	e, m := g.e, g.m
	call := craftagent.Call{Tool: "undo", BaseVersion: version, RequestID: requestID}
	none := craftagent.Outcome{App: b.Document.App, PageID: b.Document.PageID, Tool: "undo", BaseVersion: version, RequestID: requestID}
	refused := func(reason string, detail any) craftagent.Outcome {
		out := none
		out.Status, out.Refusal = craftagent.StatusRefused, craftagent.Refuse(reason, detail)
		return out
	}
	if !b.Write {
		return refused(craftagent.ReasonConsent, nil)
	}
	if version < 2 || requestID == "" || len(requestID) > 128 {
		return refused(craftagent.ReasonInvalid, nil)
	}
	ledger := &craftAgentDBLedger{m: m}
	before, ok, err := ledger.AgentVersion(ctx, b, version)
	if err != nil || !ok {
		return refused(craftagent.ReasonNotUndoable, nil)
	}
	prior, err := ledger.Claim(ctx, b, requestID, craftAgentCallSHA(call))
	if err != nil {
		if r := craftagent.AsRefusal(err); r != nil {
			out := none
			out.Status, out.Refusal = craftagent.StatusRefused, r
			return out
		}
		return refused(craftagent.ReasonUncertain, nil)
	}
	if prior != nil {
		replay := *prior
		replay.Replayed = true
		return replay
	}
	finish := func(out craftagent.Outcome) craftagent.Outcome { return g.finishRefused(ctx, ledger, b, out) }
	e.callMu.Lock()
	defer e.callMu.Unlock()
	if m.toolAuthority(ctx, e) != nil || m.directMandate(ctx, e) != nil {
		return finish(refused(craftagent.ReasonConsent, nil))
	}
	state, err := g.store.Read(ctx, e.grant.Scope)
	if err != nil {
		return finish(refused(craftagent.ReasonEngine, nil))
	}
	if state.LatestVersion != version {
		return finish(refused(craftagent.ReasonCompare, map[string]int64{"head": state.LatestVersion}))
	}
	if e.tool == nil {
		e.tool = &craftNativeAgentToolState{requests: make(map[string]*craftNativeAgentToolAttempt)}
	}
	prior2 := e.tool.lease
	lease, err := m.gridCraftMCPLease(ctx, e, craftNativeAgentPrincipal(e), prior2)
	if err != nil {
		reason, _ := gridCraftMCPWriteReason(err)
		return finish(refused(gridCraftAgentRefusal(reason).Reason, nil))
	}
	if prior2.Generation == 0 || prior2.Generation != lease.Generation || prior2.Holder != lease.Holder || prior2.CoWrite != lease.CoWrite {
		defer func() {
			releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
			defer cancel()
			_ = m.human.leases.Release(releaseCtx, lease)
		}()
	}
	undo := &craftagent.UndoInfo{UndoesVersion: version, RestoresVersion: before}
	changes := []craftagent.Change{{Kind: "undo", Target: "v" + strconv.FormatInt(version, 10)}}
	outcome := func(v int64) craftagent.Outcome {
		out := none
		out.Status, out.Version, out.Changes, out.Undo = craftagent.StatusSaved, v, changes, undo
		// Removing a structure is not adopted over the person's work: the editor reloads.
		out.Editor = &craftagent.HandoffEvent{Type: craftagent.HandoffEventType, App: b.Document.App, PageID: b.Document.PageID,
			Version: strconv.FormatInt(v, 10), BaseVersion: strconv.FormatInt(version, 10), Mode: craftagent.HandoffReload,
			Tool: "undo", RequestID: requestID, Changes: changes, AgentID: b.AgentID, RunID: b.RunID, Undo: undo}
		return out
	}
	record := func(ctx context.Context, tx *sql.Tx, committed artifacts.VersionReceipt, _ []byte) error {
		rec := craftagent.AuditRecord{Binding: b, Tool: "undo", Class: craftagent.ClassContent, Access: craftagent.AccessWrite, RequestID: requestID,
			BaseVersion: version, Version: committed.Version, Status: craftagent.StatusSaved, Changes: changes, Undo: undo, Handoff: craftagent.HandoffReload}
		return craftAgentLedgerSavedTx(ctx, tx, rec, outcome(committed.Version))
	}
	receipt, err := g.store.RestoreRecorded(ctx, lease, version, before, record)
	if err != nil {
		reason, _ := gridCraftMCPWriteReason(err)
		return finish(refused(gridCraftAgentRefusal(reason).Reason, nil))
	}
	m.human.agentVersions.signal(e.grant.Scope)
	return outcome(receipt.Version)
}

// gridCraftStructuralUnavailableText is the tools/call refusal of the gridcraft MCP route
// for a structural operation. That route saves cell
// changes only; structural ones need craft_call and an engine whose writer saves them. The
// agent gets words it can pass on, so it tells the person instead of rebuilding the change
// some other way. Any other refusal keeps its bare reason.
func gridCraftStructuralUnavailableText(reason string, params json.RawMessage) []byte {
	body := map[string]string{"reason": reason}
	if why := gridCraftFormulaWhy(reason, params); why != "" {
		body["why"] = why
	}
	if reason == gridCraftMCPCapabilityUnavailable {
		if what := gridCraftStructuralRequested(params); what != "" {
			body["tool"] = what
			body["message"] = "Direct GridCraft tools cannot save " + gridCraftStructuralWords[what] + ", so nothing was changed."
			body["hint"] = gridCraftStructuralDiscovery(what) + " If unavailable, tell the person and stop. A newer GridCraft engine may be needed. Do not rebuild it from cells or with another tool."
		}
	}
	text, _ := json.Marshal(body)
	return text
}

var gridCraftStructuralWords = map[string]string{
	"insert_chart": "a chart", "home.insertSheet": "a new worksheet",
	"home.columnWidth": "a column width", "home.rowHeight": "a row height",
}

// A command ID is not necessarily the public name. An exact lookup also
// reaches tools beyond the first page of the workbook's catalog.
func gridCraftStructuralDiscovery(op string) string {
	for _, t := range craftagent.MustPolicy(craftapps.Sheet).Tools {
		if t.Class == craftagent.ClassStructure && t.EngineName() == op {
			return fmt.Sprintf("Check craft_tools with tool=%q for this workbook. Use craft_call only if the catalog offers that operation.", t.Name)
		}
	}
	return "Check craft_tools for this workbook before offering this change."
}

// gridCraftStructuralRequested names the structural operation a tools/call asks for, by the
// tool or by execute_command's command, or "".
func gridCraftStructuralRequested(params json.RawMessage) string {
	var call struct {
		Name      string `json:"name"`
		Arguments struct {
			Command string `json:"command"`
		} `json:"arguments"`
	}
	if json.Unmarshal(params, &call) != nil {
		return ""
	}
	name := call.Name
	if name == "execute_command" {
		name = call.Arguments.Command
	}
	if _, ok := gridCraftStructuralOps[name]; ok {
		return name
	}
	if t, ok := craftagent.MustPolicy(craftapps.Sheet).Tool(name); ok && t.Class == craftagent.ClassStructure {
		if _, ok := gridCraftStructuralOps[t.EngineName()]; ok {
			return t.EngineName()
		}
	}
	return ""
}

// gridCraftMCPWithheldOrder lists the structural operations in a fixed order for the note.
var gridCraftMCPWithheldOrder = []string{"insert_chart", "home.columnWidth", "home.rowHeight", "home.insertSheet"}

// gridCraftMCPAddWithheld adds to a list_commands or inspect_workbook answer of the gridcraft
// MCP route the structural operations this route does not run, with a code the run records:
// needs_newer_engine when this server's engine has no structural writer, craft_call_only when
// it has one (craft_tools determines availability). An error answer is left as it is.
func gridCraftMCPAddWithheld(result any, structuralEngine bool) any {
	raw, ok := result.(json.RawMessage)
	var envelope map[string]json.RawMessage
	if !ok || json.Unmarshal(raw, &envelope) != nil {
		return result
	}
	var content []json.RawMessage
	if json.Unmarshal(envelope["content"], &content) != nil || string(envelope["isError"]) == "true" {
		return result
	}
	withheld := make([]map[string]string, 0, len(gridCraftMCPWithheldOrder))
	for _, op := range gridCraftMCPWithheldOrder {
		code, reason := "needs_newer_engine", "Structural edits are unavailable here. A newer GridCraft engine may be needed."
		if structuralEngine {
			code, reason = "craft_call_only", gridCraftStructuralDiscovery(op)
		}
		withheld = append(withheld, map[string]string{"operation": op, "what": gridCraftStructuralWords[op], "code": code, "reason": reason})
	}
	list, _ := json.Marshal(map[string]any{"withheld": withheld})
	note, _ := json.Marshal(map[string]string{"type": "text", "text": string(list)})
	envelope["content"], _ = json.Marshal(append(content, note))
	envelope["withheld"] = list
	return envelope
}

// gridCraftStructuralReady reports whether this run's Sheet has a structural GridCraft worker:
// the workspace flag is on and the server's engine is one with the structural writer.
func (m *craftNativeAgentManager) gridCraftStructuralReady(ctx context.Context, workspaceID string, qualified qualifiedNativeDocumentProfile) bool {
	return m.config.GridCraftMCPStructural != nil &&
		craftagent.DBFlags{DB: m.human.pages.db}.Enabled(ctx, workspaceID, gridCraftStructuralFlagApp) &&
		m.config.GridCraftMCPStructural(qualified.profile) != nil
}
