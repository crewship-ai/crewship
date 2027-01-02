package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/craftsession"
	"github.com/crewship-ai/crewship/internal/mooring"
	"github.com/crewship-ai/crewship/internal/storageheadroom"
)

const gridCraftMCPStaleVersion = "stale_version"
const gridCraftMCPPending = "audit_pending"

type gridCraftMCPWriteKey struct{}

type gridCraftMCPWriteEngine struct {
	apply        CraftNativeAgentApply
	inspect      CraftNativeAgentInspect
	clearAddress string
	// unchanged is a replace_in_range that matched no cell: nothing is
	// written, and the save records a no-op without a new version.
	unchanged bool
	// structural is a C2 structural write: no cell inverse, no replay by a co-writer; the
	// editor adopts or reloads the version, and undo restores the version before.
	structural *gridCraftStructuralRun
}

type gridCraftMCPPreparedWrite struct {
	commands json.RawMessage
	worker   json.RawMessage
	address  string
}

// gridCraftMCPWrite receives the observed revision and invocation identity from
// the authenticated receiver. Neither value comes from the workbook tool args.
func (m *craftNativeAgentManager) gridCraftMCPWrite(ctx context.Context, e *craftNativeAgentEntry, qualified qualifiedNativeDocumentProfile, manager *craftsession.Manager, call gridCraftMCPToolCall, base int64, invocationID string) (any, string) {
	_, structural := ctx.Value(gridCraftStructuralKey{}).(*gridCraftStructuralRun)
	if manager == nil || e == nil || e.chat == nil || e.chat.viaAgentFiles ||
		qualified.application.Store.Format != mooring.NativeFormatWorkbook || !structural && gridCraftMCPAccess(call.Name) != gridCraftMCPWrite || invocationID == "" || len(invocationID) > 1024 {
		return nil, gridCraftMCPCapabilityUnavailable
	}
	e.callMu.Lock()
	defer e.callMu.Unlock()
	if m.toolAuthority(ctx, e) != nil {
		return nil, m.gridCraftMCPCredentialRefusal(ctx, &e.chat.authority)
	}
	if !m.human.apps.agentsAllow(ctx, e.grant.Application, craftAgentToolOperation("apply")) {
		return nil, CraftSheetReasonAgentPolicy
	}
	cfg := qualified.application.Store
	cfg.Enabled, cfg.Leases, cfg.Authorize = m.human.enabled, m.human.leases, m.human.authorizeNative
	cfg.Published = m.human.versionPublished()
	store := mooring.NewNativeStore(m.human.pages.db, cfg)
	callJSON, err := json.Marshal(call)
	if err != nil {
		return nil, CraftSheetReasonInvalid
	}
	// The receipt is replayable even after the caller reads a later revision.
	// A refused invocation is terminal, so its key cannot rebind to a new base.
	canonical, err := mooring.CanonicalJSON(callJSON)
	if err != nil {
		return nil, CraftSheetReasonInvalid
	}
	requestID := gridCraftMCPRequestID(e.grant.Scope, store.EnginePin(), invocationID)
	db := m.human.pages.db
	audit, fresh, err := m.beginGridCraftMCPClaim(ctx, &e.chat.authority, craftNativeAgentToolRequest{
		Operation: "gridcraft-mcp", RequestID: requestID, BaseVersion: strconv.FormatInt(base, 10), Commands: canonical,
	})
	switch {
	case errors.Is(err, errSheetApplyAuditRequestConflict):
		return nil, "invocation_conflict"
	case errors.Is(err, errSheetApplyAuditLimit):
		return nil, gridCraftMCPAuditLimit
	case errors.Is(err, errSheetApplyAuditClaimBusy):
		return nil, gridCraftMCPPending
	case err != nil:
		return nil, "audit_unavailable"
	case audit.ID == "":
		// Strict privacy provides no durable invocation ledger.
		return nil, gridCraftMCPCapabilityUnavailable
	case !fresh && audit.State == "saved":
		return gridCraftMCPReplay(e, store, requestID, audit)
	case !fresh && audit.State == "refused":
		return gridCraftMCPWriteReply(true, map[string]any{"reason": audit.Reason, "parts": audit.Parts, "audit_id": audit.ID}), ""
	case !fresh:
		return nil, gridCraftMCPPending
	}

	m.clearTerminalGridCraftMCPAttempt(ctx, e, store)
	result, err := m.runGridCraftMCPWrite(ctx, e, store, qualified.profile, manager, call, base, requestID, audit)
	if err == nil {
		return gridCraftMCPWriteReply(false, result), ""
	}
	if e.tool != nil && e.tool.uncertain {
		return nil, gridCraftMCPPending
	}
	reason, parts := gridCraftMCPWriteReason(err)
	var entry gridCraftEntryRefusal
	errors.As(err, &entry)
	var failure *sheetApplyFailureReceipt
	if reason == CraftSheetReasonEngineFailed || reason == CraftSheetReasonFidelityLoss {
		failure = sheetApplyFailure(ctx, e, base, err)
	}
	encoded, _ := json.Marshal(parts)
	var storedParts []byte
	if len(parts) != 0 {
		storedParts = encoded
	}
	auditCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	err = db.QueryRowContext(auditCtx, `UPDATE chat_sheet_apply_audits SET state='refused',
		reason=CASE WHEN claim_until <= unixepoch() THEN ? ELSE ? END,
		parts=CASE WHEN claim_until <= unixepoch() THEN NULL ELSE ? END,
		failure_receipt=CASE WHEN claim_until <= unixepoch() THEN NULL ELSE ? END
		WHERE id=? AND state='pending' RETURNING reason`, gridCraftMCPClaimExpired, reason, storedParts, failure.encode(), audit.ID).Scan(&reason)
	if err != nil {
		return nil, gridCraftMCPPending
	}
	if reason == gridCraftMCPClaimExpired {
		parts = nil
	}
	reply := map[string]any{"reason": reason, "parts": parts, "audit_id": audit.ID}
	if entry.why != "" && reason == CraftSheetReasonInvalid {
		reply["why"] = entry.why
	}
	return gridCraftMCPWriteReply(true, reply), ""
}

// The durable ledger resolves uncertainty even when the run never rebinds.
// Only this native path can resolve its own audit-backed attempts.
func (m *craftNativeAgentManager) clearTerminalGridCraftMCPAttempt(ctx context.Context, e *craftNativeAgentEntry, store *mooring.NativeStore) {
	if e.tool == nil || !e.tool.uncertain || e.tool.uncertainAttempt == nil {
		return
	}
	prior := e.tool.uncertainAttempt
	requestID, ok := strings.CutPrefix(prior.revision, "native-agent:")
	if !ok || !strings.HasPrefix(requestID, "gridcraft-mcp:") {
		return
	}
	a := e.chat.authority
	var audit sheetApplyAudit
	if err := m.human.pages.db.QueryRowContext(ctx, `SELECT state, receipt FROM chat_sheet_apply_audits
		WHERE chat_id=? AND run_id=? AND request_id=? AND claim_until IS NOT NULL`,
		a.ChatID, a.RunID, requestID).Scan(&audit.State, &audit.receipt); err != nil {
		return
	}
	switch audit.State {
	case "refused":
		forgetNativeAgentAttempt(e, requestID, prior)
	case "saved":
		if _, reason := gridCraftMCPReplay(e, store, requestID, audit); reason != "" {
			return
		}
	default:
		return
	}
	e.tool.uncertain, e.tool.uncertainAttempt = false, nil
}

func gridCraftMCPRequestID(scope mooring.EditLeaseScope, enginePin, invocationID string) string {
	id := sha256.Sum256([]byte(scope.WorkspaceID + "\x00" + scope.ArtifactID + "\x00" + enginePin + "\x00" + invocationID))
	return "gridcraft-mcp:" + hex.EncodeToString(id[:])
}

func gridCraftMCPReplay(e *craftNativeAgentEntry, store *mooring.NativeStore, requestID string, audit sheetApplyAudit) (any, string) {
	var saved craftNativeChatApplyResult
	var receipt mooring.NativeSaveReceipt
	if json.Unmarshal(audit.receipt, &saved) != nil || json.Unmarshal(saved.Receipt, &receipt) != nil ||
		receipt.WorkspaceID != e.grant.Scope.WorkspaceID || receipt.PageID != e.grant.Scope.ArtifactID || receipt.EnginePin != store.EnginePin() ||
		saved.PageID != receipt.PageID || saved.OperationID != nativeAgentOperationID(e, requestID) {
		return nil, gridCraftMCPPending
	}
	e.chat.rememberApply(craftNativeAgentToolRequest{RequestID: requestID, BaseVersion: receipt.BaseVersion}, receipt)
	return gridCraftMCPWriteReply(false, saved), ""
}

func gridCraftMCPWriteReply(isError bool, payload any) any {
	text, _ := json.Marshal(payload)
	return map[string]any{"isError": isError, "content": []map[string]string{{"type": "text", "text": string(text)}}}
}

func (m *craftNativeAgentManager) runGridCraftMCPWrite(ctx context.Context, e *craftNativeAgentEntry, store *mooring.NativeStore, profile CraftNativeDocumentProfile, manager *craftsession.Manager, call gridCraftMCPToolCall, base int64, requestID string, audit sheetApplyAudit) (craftNativeChatApplyResult, error) {
	ctx = craftsession.WithWriteTiming(ctx)
	started := time.Now()
	var zero craftNativeChatApplyResult
	if base < 1 {
		return zero, artifacts.ErrVersionConflict
	}
	if _, err := m.sheetGate(ctx, e, true); err != nil {
		return zero, err
	}
	if err := m.directMandate(ctx, e); err != nil {
		return zero, err
	}
	// Read the live head only to prove it still equals the receiver's pin.
	state, err := store.Read(ctx, e.grant.Scope)
	if err != nil {
		return zero, err
	}
	if state.LatestVersion != base {
		return zero, artifacts.ErrVersionConflict
	}
	var slug string
	if err := m.human.pages.db.QueryRowContext(ctx, `SELECT slug FROM pages WHERE id=? AND workspace_id=?`,
		e.grant.Scope.ArtifactID, e.grant.Scope.WorkspaceID).Scan(&slug); err != nil {
		return zero, err
	}
	native, err := nativeAgentDocumentBytes(state)
	if err != nil {
		return zero, err
	}
	if signed := craftWorkbookEditSignatures(native); len(signed) != 0 {
		return zero, sheetApplyPhase(ctx, sheetApplyPlan, &craftsession.FidelityLossError{Parts: signed})
	}
	if known, err := craftWorkbookLocksKnown(native); err != nil {
		return zero, sheetApplyPhase(ctx, sheetApplyPlan, err)
	} else if !known {
		return zero, sheetApplyPhase(ctx, sheetApplyPlan, craftNativeChatRefusal{reason: CraftSheetReasonProtected})
	}
	active, cancel := context.WithTimeout(ctx, craftNativeChatRunEngineWindow)
	defer cancel()
	key := craftsession.HostedWorkbookKey{WorkspaceID: e.grant.Scope.WorkspaceID, PageID: e.grant.Scope.ArtifactID, Version: base, EnginePin: store.EnginePin()}
	craftsession.RecordWritePhase(active, "hosted_prep", 1, time.Since(started))
	if !m.gridCraftLists.settle(active) {
		return zero, sheetApplyPhase(active, sheetApplyOpen, craftsession.ErrBusy)
	}
	if run, _ := ctx.Value(gridCraftStructuralKey{}).(*gridCraftStructuralRun); run != nil && run.edit != nil {
		// Its engine opens the workbook itself, in a process of its own.
		plan := gridCraftMCPPreparedWrite{commands: json.RawMessage(`[{"command":"structure.workbook","params":{}}]`)}
		return m.saveGridCraftMCPWrite(ctx, active, e, store, profile, nil, func() {}, call, plan, base, requestID, slug, audit, run, false)
	}
	started = time.Now()
	// The run may have been stopped, or lost the Sheet, while it waited in line.
	waiting := craftsession.WaitForSlot(active, CraftNativeSheetSlotWait, func(ctx context.Context) error {
		if err := m.toolAuthority(ctx, e); err != nil {
			return err
		}
		return m.directMandate(ctx, e)
	})
	session, closeSession, err := manager.OpenHostedWriteFromRead(waiting, key, func() ([]byte, error) { return native, nil })
	craftsession.RecordWritePhase(active, "wasi_open", 1, time.Since(started))
	if err != nil {
		return zero, sheetApplyPhase(active, sheetApplyOpen, err)
	}
	defer closeSession()
	started = time.Now()
	var unchanged bool
	structural, _ := ctx.Value(gridCraftStructuralKey{}).(*gridCraftStructuralRun)
	if structural != nil {
		plan, err := gridCraftStructuralPlan(active, session, call, structural)
		craftsession.RecordWritePhase(active, "hosted_plan", 1, time.Since(started))
		if err != nil {
			return zero, sheetApplyPhase(active, sheetApplyPlan, err)
		}
		if lock, err := craftWorkbookLocked(native, structural.op.engineClass, structural.footprint.Kind, structural.footprint.Sheet); err != nil {
			return zero, sheetApplyPhase(active, sheetApplyPlan, err)
		} else if lock != "" {
			structural.lock = lock
			return zero, sheetApplyPhase(active, sheetApplyPlan, craftNativeChatRefusal{reason: CraftSheetReasonProtected})
		}
		return m.saveGridCraftMCPWrite(ctx, active, e, store, profile, session, closeSession, call, plan, base, requestID, slug, audit, structural, false)
	}
	if call.Name == gridCraftMCPReplaceTool {
		// The replacement becomes one ordinary write_range over the cells it
		// changes, resolved on this session's base, before the worker plans it.
		write, err := gridCraftMCPReplaceWrite(active, session, profile, call)
		if err != nil {
			return zero, sheetApplyPhase(active, sheetApplyPlan, err)
		}
		if write == nil {
			unchanged = true
		} else {
			call = *write
		}
	}
	plan := gridCraftMCPPreparedWrite{commands: json.RawMessage("[]")}
	if !unchanged {
		plan, err = gridCraftMCPPlan(active, session, call)
	}
	craftsession.RecordWritePhase(active, "hosted_plan", 1, time.Since(started))
	if err != nil {
		return zero, sheetApplyPhase(active, sheetApplyPlan, err)
	}
	return m.saveGridCraftMCPWrite(ctx, active, e, store, profile, session, closeSession, call, plan, base, requestID, slug, audit, nil, unchanged)
}

// saveGridCraftMCPWrite takes the lease and saves the planned write through applyTool (CAS,
// ledger, audit), applying it in the hosted worker and proving the candidate on the way.
func (m *craftNativeAgentManager) saveGridCraftMCPWrite(ctx, active context.Context, e *craftNativeAgentEntry, store *mooring.NativeStore, profile CraftNativeDocumentProfile, session *craftsession.HostedWriter, closeSession func(), call gridCraftMCPToolCall, plan gridCraftMCPPreparedWrite, base int64, requestID, slug string, audit sheetApplyAudit, structural *gridCraftStructuralRun, unchanged bool) (craftNativeChatApplyResult, error) {
	var zero craftNativeChatApplyResult
	if e.tool == nil {
		e.tool = &craftNativeAgentToolState{requests: make(map[string]*craftNativeAgentToolAttempt)}
	}
	principal := craftNativeAgentPrincipal(e)
	prior := e.tool.lease
	lease, err := m.gridCraftMCPLease(active, e, principal, prior)
	if err != nil {
		return zero, err
	}
	e.tool.lease = lease
	if prior.Generation == 0 || prior.Generation != lease.Generation || prior.Holder != lease.Holder || prior.CoWrite != lease.CoWrite {
		defer func() {
			releaseCtx, releaseCancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
			defer releaseCancel()
			_ = m.human.leases.Release(releaseCtx, lease)
			e.tool.lease = prior
		}()
	}
	input := craftNativeAgentToolRequest{
		Operation: "apply", BaseVersion: strconv.FormatInt(base, 10), Generation: strconv.FormatInt(lease.Generation, 10),
		RequestID: requestID, Commands: plan.commands,
	}
	active = context.WithValue(active, sheetApplyAuditKey{}, audit)
	var clearAddress string
	if call.Name == "clear_range" {
		clearAddress = plan.address
	}
	var notes craftsession.SnapshotNotes
	var told []string
	apply := func(ctx context.Context, _ CraftNativeDocumentProfile, base []byte, _ json.RawMessage) ([]byte, error) {
		return gridCraftMCPApplyPlan(ctx, session, closeSession, base, call, plan, &notes, &told)
	}
	if structural != nil {
		apply = func(ctx context.Context, _ CraftNativeDocumentProfile, base []byte, _ json.RawMessage) ([]byte, error) {
			if structural.edit != nil {
				file, err := structural.edit.apply(ctx, base)
				var refusal craftNativeChatRefusal
				if errors.As(err, &refusal) && refusal.reason == CraftSheetReasonProtected {
					structural.lock = "edit"
				}
				return file, err
			}
			return gridCraftStructuralApply(ctx, session, closeSession, base, call, plan, structural, &notes)
		}
	}
	active = context.WithValue(active, gridCraftMCPWriteKey{}, gridCraftMCPWriteEngine{
		apply:        apply,
		inspect:      gridCraftMCPUndoReader{session}.inspect,
		clearAddress: clearAddress,
		unchanged:    unchanged,
		structural:   structural,
	})
	receipt, err := m.applyTool(active, e, store, profile, input)
	if err != nil {
		return zero, err
	}
	result := buildChatApplyResult(e, input, receipt, e.tool.requests[requestID], slug, false)
	result.Warnings = append(craftUnrefreshedChartWarnings(notes), told...)
	return result, nil
}

func (m *craftNativeAgentManager) gridCraftMCPLease(ctx context.Context, e *craftNativeAgentEntry, principal mooring.EditLeasePrincipal, prior mooring.EditLease) (mooring.EditLease, error) {
	if prior.Generation != 0 {
		lease, err := m.human.leases.Renew(ctx, prior)
		if err == nil || !errors.Is(err, mooring.ErrEditLeaseStale) && !errors.Is(err, mooring.ErrEditLeaseExpired) {
			return lease, err
		}
	}
	lease, err := m.human.leases.Acquire(ctx, e.grant.Scope, principal)
	if errors.Is(err, mooring.ErrEditLeaseBusy) {
		lease, coErr := m.human.leases.CoWrite(ctx, e.grant.Scope, principal, "user:"+e.chat.authority.HumanUserID)
		if coErr == nil || !errors.Is(coErr, mooring.ErrEditLeaseBusy) && !errors.Is(coErr, mooring.ErrEditLeaseStale) {
			return lease, coErr
		}
		m.human.logLeaseRefusal(ctx, m.human.craftLeaseHolder(ctx, e.grant.Scope), nil, 0)
	}
	return lease, err
}

func gridCraftMCPWriteReason(err error) (string, []craftsession.FidelityPart) {
	var loss *craftsession.FidelityLossError
	var refusal craftNativeChatRefusal
	var notCalculated *sheetNotCalculated
	switch {
	case errors.Is(err, errSheetApplyAuditClaimExpired):
		return gridCraftMCPClaimExpired, nil
	case errors.As(err, &refusal):
		return refusal.reason, nil
	case errors.As(err, &notCalculated):
		return notCalculated.agentReason(), nil
	case errors.As(err, &loss):
		return CraftSheetReasonFidelityLoss, approvedSheetApplyRefusal(loss.Parts)
	case errors.Is(err, artifacts.ErrVersionConflict):
		return gridCraftMCPStaleVersion, nil
	case errors.Is(err, errCraftNativeConsentStale):
		return CraftSheetReasonConsentStale, nil
	case errors.Is(err, errCraftNativeAgentProposalRequired):
		return CraftSheetReasonProposal, nil
	case errors.Is(err, errCraftNativeAgentUndoUnavailable):
		return CraftSheetReasonNotUndoable, nil
	case errors.Is(err, craftsession.ErrBusy), errors.Is(err, ErrCraftNativeSheetBusy):
		return CraftSheetReasonBusy, nil
	case errors.Is(err, mooring.ErrEditLeaseBusy):
		return CraftSheetReasonHolderHuman, nil
	case errors.Is(err, mooring.ErrEditLeaseExpired), errors.Is(err, mooring.ErrEditLeaseStale):
		return CraftSheetReasonLeaseExpired, nil
	case errors.Is(err, errCraftNativeAgentFormula):
		return CraftSheetReasonFormula, nil
	// Publication rechecks access after the workbook has been calculated.
	// Keep the binding opaque and never attribute an access denial to the engine.
	case errors.Is(err, errCraftNativeAgentDenied), errors.Is(err, mooring.ErrEditLeaseDenied):
		return CraftSheetReasonNotAttached, nil
	case errors.Is(err, artifacts.ErrVersionQuota):
		return CraftSheetReasonTooLarge, nil
	case errors.Is(err, storageheadroom.ErrInsufficient):
		return artifactStorageHeadroomCode, nil
	default:
		return CraftSheetReasonEngineFailed, nil
	}
}

type gridCraftMCPWorkerReply struct {
	OK     bool            `json:"ok"`
	Reason string          `json:"reason"`
	Plan   json.RawMessage `json:"plan"`
	Result json.RawMessage `json:"result"`
}

func gridCraftMCPWorkerResult(raw []byte, err error) (gridCraftMCPWorkerReply, error) {
	var reply gridCraftMCPWorkerReply
	if err != nil {
		return reply, err
	}
	if json.Unmarshal(raw, &reply) != nil {
		return reply, craftsession.ErrInvalidOutput
	}
	switch {
	case reply.OK:
		return reply, nil
	case reply.Reason == CraftSheetReasonInvalid || reply.Reason == CraftSheetReasonFormula || reply.Reason == gridCraftMCPCapabilityUnavailable:
		return reply, craftNativeChatRefusal{reason: reply.Reason}
	default:
		return reply, ErrCraftNativeAgentEngine
	}
}

func gridCraftMCPPlan(ctx context.Context, reader *craftsession.HostedWriter, call gridCraftMCPToolCall) (gridCraftMCPPreparedWrite, error) {
	info, err := reader.HostedCall(ctx, "crewship.info", struct{}{})
	var worker struct {
		DefaultSheet string `json:"defaultSheet"`
	}
	if err != nil {
		return gridCraftMCPPreparedWrite{}, err
	}
	if json.Unmarshal(info, &worker) != nil || worker.DefaultSheet == "" {
		return gridCraftMCPPreparedWrite{}, craftsession.ErrInvalidOutput
	}
	raw, err := reader.HostedCall(ctx, "crewship.prepare", call)
	reply, err := gridCraftMCPWorkerResult(raw, err)
	if err != nil {
		return gridCraftMCPPreparedWrite{}, err
	}
	plan, err := verifyGridCraftMCPPlan(call, worker.DefaultSheet, reply.Plan)
	if errors.Is(err, ErrCraftNativeAgentEngine) {
		err = errors.Join(err, craftsession.ErrInvalidOutput)
	}
	return plan, err
}

func verifyGridCraftMCPPlan(call gridCraftMCPToolCall, defaultSheet string, raw json.RawMessage) (gridCraftMCPPreparedWrite, error) {
	var zero gridCraftMCPPreparedWrite
	var plan struct {
		Command   string                     `json:"command"`
		Params    map[string]json.RawMessage `json:"params"`
		Footprint struct {
			Sheet string `json:"sheet"`
			Range string `json:"range"`
		} `json:"footprint"`
	}
	var args map[string]json.RawMessage
	if json.Unmarshal(raw, &plan) != nil || json.Unmarshal(call.Arguments, &args) != nil {
		return zero, ErrCraftNativeAgentEngine
	}
	command, key, payload := "range.setValues", "range", "values"
	switch call.Name {
	case "set_cell":
		command, key, payload = "cell.set", "cell", "input"
	case "clear_range":
		command, payload = "range.clear", ""
	}
	workerCommand := command
	if command == "range.clear" {
		workerCommand = "edit.clearContents"
		if len(plan.Params) != 2 || len(args) != 1 {
			return zero, ErrCraftNativeAgentEngine
		}
	}
	if plan.Command != workerCommand || !gridCraftMCPMatchingJSON(args[payload], plan.Params[payload]) ||
		!gridCraftMCPMatchingJSON(args["parse"], plan.Params["parse"]) {
		return zero, ErrCraftNativeAgentEngine
	}
	var requested, plannedSheet, plannedAddress string
	_ = json.Unmarshal(args[key], &requested)
	_ = json.Unmarshal(plan.Params["sheet"], &plannedSheet)
	_ = json.Unmarshal(plan.Params[key], &plannedAddress)
	if i := strings.LastIndexByte(requested, '!'); i >= 0 {
		defaultSheet = strings.ReplaceAll(strings.Trim(requested[:i], "'"), "''", "'")
	}
	if plannedSheet == "" || !strings.EqualFold(plannedSheet, defaultSheet) || plan.Footprint.Sheet != plannedSheet {
		return zero, ErrCraftNativeAgentEngine
	}
	area, ok := gridCraftMCPArea(args[key])
	if !ok {
		return zero, ErrCraftNativeAgentEngine
	}
	anchor := craftUndoA1(area.col1, area.row1)
	expected := anchor
	if command == "range.clear" && area.cells() > 1 {
		expected += ":" + craftUndoA1(area.col2, area.row2)
	}
	if command == "range.setValues" {
		var err error
		expected, err = craftResolvedWriteRange(anchor, json.RawMessage(strconv.Quote(anchor)), args[payload])
		if err != nil {
			return zero, err
		}
	}
	if plannedAddress != expected || plan.Footprint.Range != expected {
		return zero, ErrCraftNativeAgentEngine
	}
	params := map[string]json.RawMessage{"sheet": plan.Params["sheet"], key: plan.Params[key]}
	if payload != "" {
		params[payload] = plan.Params[payload]
	}
	if bytes.Equal(args["parse"], []byte("false")) {
		var rows [][]json.RawMessage
		if json.Unmarshal(params[payload], &rows) != nil {
			return zero, ErrCraftNativeAgentEngine
		}
		for _, row := range rows {
			for i, value := range row {
				var text string
				if len(value) > 0 && value[0] == '"' && json.Unmarshal(value, &text) == nil && text != "" {
					row[i] = json.RawMessage(strconv.Quote("'" + text))
				}
			}
		}
		params[payload], _ = json.Marshal(rows)
	}
	commands, err := json.Marshal([]any{map[string]any{"command": command, "params": params}})
	if err != nil {
		return zero, err
	}
	address, err := nativeAgentSheetAddress("", params, key)
	if err != nil {
		return zero, err
	}
	return gridCraftMCPPreparedWrite{commands: commands, worker: raw, address: address}, nil
}

func gridCraftMCPMatchingJSON(left, right []byte) bool {
	if len(left) == 0 || len(right) == 0 {
		return len(left) == len(right)
	}
	a, errA := mooring.CanonicalJSON(left)
	b, errB := mooring.CanonicalJSON(right)
	return errA == nil && errB == nil && bytes.Equal(a, b)
}

func gridCraftMCPApplyPlan(ctx context.Context, session *craftsession.HostedWriter, closeSession func(), base []byte, call gridCraftMCPToolCall, plan gridCraftMCPPreparedWrite, notes *craftsession.SnapshotNotes, told *[]string) ([]byte, error) {
	candidate, err := gridCraftMCPRunAndSnapshot(ctx, session, closeSession, call, plan, notes)
	if err != nil {
		if why := gridCraftDateRefusal(call, plan.address, err); told != nil && why != "" {
			return nil, gridCraftEntryRefusal{why}
		}
		return nil, err
	}
	// Before the package check: a date read the wrong way can also fail that
	// one, for the format it brings, and this reason says what to send.
	// An undo puts back what was there and passes no told.
	if told != nil {
		if *told, err = gridCraftEntries(ctx, candidate, call, plan.address); err != nil {
			return nil, err
		}
	}
	var edits craftWorkbookEdits
	if !edits.add(plan.address) {
		return nil, sheetApplyPhase(ctx, sheetApplyVerify, craftsession.ErrInvalidOutput)
	}
	started := time.Now()
	lost := craftWorkbookPartsLost(ctx, base, candidate, edits)
	craftsession.RecordWritePhase(ctx, "package_fidelity", 1, time.Since(started))
	if len(lost) != 0 {
		return nil, sheetApplyPhase(ctx, sheetApplyVerify, &craftsession.FidelityLossError{Parts: lost})
	}
	return candidate, nil
}

type gridCraftMCPUndoReader struct {
	session interface {
		GetCell(context.Context, string) (*craftsession.Cell, error)
		ReadRangeWith(context.Context, string, craftsession.ReadOptions) (*craftsession.Values, error)
	}
}

func (r gridCraftMCPUndoReader) GetCell(ctx context.Context, address string) (CraftNativeSheetCell, error) {
	cell, err := r.session.GetCell(ctx, address)
	if err != nil {
		return CraftNativeSheetCell{}, err
	}
	return CraftNativeSheetCell{Cell: cell.Cell, Formula: cell.Formula, Input: cell.Input, Value: cell.Value}, nil
}

func (r gridCraftMCPUndoReader) inspect(ctx context.Context, profile CraftNativeDocumentProfile, _ []byte, query json.RawMessage) (json.RawMessage, error) {
	parsed, err := nativeAgentEngineCommandsFor(profile.Application, query, true, nativeAgentEngineRules{})
	if err != nil || len(parsed) != 1 || parsed[0].Command != "sheet.read" {
		return nil, ErrCraftNativeAgentEngine
	}
	var params map[string]json.RawMessage
	if json.Unmarshal(parsed[0].Params, &params) != nil {
		return nil, ErrCraftNativeAgentEngine
	}
	address, err := nativeAgentSheetAddress("", params, "range")
	if err != nil {
		return nil, err
	}
	read, err := r.session.ReadRangeWith(ctx, address, craftsession.ReadOptions{Formulas: true})
	if err != nil {
		return nil, err
	}
	area, _ := nativeAgentEngineRange(params["range"])
	values := CraftNativeSheetValues(*read)
	if err := craftUndoEncodeText(ctx, r, area, values); err != nil {
		return nil, err
	}
	return json.Marshal(struct {
		Result CraftNativeSheetValues `json:"result"`
	}{Result: values})
}
