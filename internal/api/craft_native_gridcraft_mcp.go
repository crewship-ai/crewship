package api

import (
	"context"
	"crypto/hmac"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/craftsession"
	"github.com/crewship-ai/crewship/internal/database/accessreads"
	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/mooring"
)

type gridCraftMCPRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type gridCraftMCPReply struct {
	JSONRPC string             `json:"jsonrpc"`
	ID      json.RawMessage    `json:"id"`
	Result  any                `json:"result,omitempty"`
	Error   *gridCraftMCPError `json:"error,omitempty"`
}

type gridCraftMCPError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// hostedGridCraftWorkbook uses the same workbook and engine qualification for
// the receiver and for deciding whether the legacy prewarm would be redundant.
func (m *craftNativeAgentManager) hostedGridCraftWorkbook(e *craftNativeAgentEntry) (qualifiedNativeDocumentProfile, *craftsession.Manager) {
	qualified, ok := m.documents.resolveDocument(e.grant.Application, e.grant.Proof.pin)
	if !ok || qualified.application.Store.Format != mooring.NativeFormatWorkbook {
		return qualified, nil
	}
	return qualified, m.config.GridCraftMCPReader(qualified.profile)
}

// A pilot selector alone does not determine the adapter or MCP configuration
// of this run. Use the choice recorded when the host built its chat request.
func (m *craftNativeAgentManager) chatRunUsesHostedGridCraft(ctx context.Context, e *craftNativeAgentEntry) bool {
	a := e.chat.authority
	if m.config.GridCraftMCPPilot == nil || m.config.GridCraftMCPReader == nil ||
		e.grant.Application != craftapps.Sheet || e.chat.viaAgentFiles ||
		!m.config.GridCraftMCPPilot(ctx, a.AgentID, a.CrewID) ||
		!m.human.apps.agentsAllow(ctx, craftapps.Sheet, craftapps.OpAlways) {
		return false
	}
	var selected bool
	err := m.human.pages.db.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM journal_entries
		WHERE id=? AND trace_id=? AND workspace_id=? AND agent_id=? AND entry_type='run.started'
		AND json_type(payload, '$.host_admitted')='true'
		AND json_type(payload, '$.metadata.gridcraft_mcp_read')='true'
	)`, "run-start:"+a.RunID, a.RunID, a.WorkspaceID, a.AgentID).Scan(&selected)
	if err != nil || !selected {
		return false
	}
	_, manager := m.hostedGridCraftWorkbook(e)
	return manager != nil
}

func (m *craftNativeAgentManager) gridCraftMCP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if m == nil || !m.enabled || m.config.GridCraftMCPReader == nil || m.config.GridCraftMCPPilot == nil || m.human == nil || m.human.pages == nil {
		replyError(w, http.StatusServiceUnavailable, "GridCraft MCP unavailable")
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	var req gridCraftMCPRequest
	if err != nil || json.Unmarshal(raw, &req) != nil || req.JSONRPC != "2.0" || len(req.ID) == 0 || req.Method == "" {
		replyError(w, http.StatusBadRequest, "invalid GridCraft MCP request")
		return
	}
	reply := func(result any, rpcError *gridCraftMCPError) {
		writeJSON(w, http.StatusOK, gridCraftMCPReply{JSONRPC: "2.0", ID: req.ID, Result: result, Error: rpcError})
	}
	refuse := func(reason string) {
		if req.Method == "tools/call" {
			text := gridCraftStructuralUnavailableText(reason, req.Params)
			reply(map[string]any{"isError": true, "content": []map[string]string{{"type": "text", "text": string(text)}}}, nil)
			return
		}
		reply(nil, &gridCraftMCPError{Code: -32000, Message: reason})
	}
	gate := &craftNativeChatBuffer{header: http.Header{}}
	r, allowed := m.human.pages.artifactAgentRequestMode(gate, r, false)
	if !allowed {
		refuse(CraftSheetReasonNotAttached)
		return
	}
	a, _ := r.Context().Value(artifactRunKey{}).(*artifactRunAuthority)
	if a == nil || a.Unattended || a.HumanUserID == "" {
		refuse(CraftSheetReasonNotAttached)
		return
	}
	if !m.config.GridCraftMCPPilot(r.Context(), a.AgentID, a.CrewID) {
		refuse(CraftSheetReasonFeatureOff)
		return
	}
	bound, e, err := m.bindChatRun(r, a)
	if err != nil {
		refuse(m.gridCraftMCPCredentialRefusal(r.Context(), a))
		return
	}
	if e.chat == nil || e.chat.viaAgentFiles || e.grant.Application != craftapps.Sheet {
		refuse(CraftSheetReasonNotAttached)
		return
	}
	ctx := bound.Context()
	if m.toolAuthority(ctx, e) != nil {
		refuse(m.gridCraftMCPCredentialRefusal(ctx, a))
		return
	}
	if !m.human.apps.agentsAllow(ctx, craftapps.Sheet, craftapps.OpAlways) {
		refuse(CraftSheetReasonNotAttached)
		return
	}
	qualified, manager := m.hostedGridCraftWorkbook(e)
	if manager == nil {
		refuse(gridCraftMCPCapabilityUnavailable)
		return
	}

	if req.Method == "ping" {
		reply(struct{}{}, nil)
		return
	}
	cfg := qualified.application.Store
	cfg.Enabled, cfg.Leases, cfg.Authorize = m.human.enabled, m.human.leases, m.human.authorizeNative
	cfg.Published = m.human.versionPublished()
	store := mooring.NewNativeStore(m.human.pages.db, cfg)
	writePilot := m.gridCraftMCPWriteAllowed(ctx, nil, a)
	var proof gridCraftMCPReadProof
	var writeSession bool
	if writePilot {
		proof = newGridCraftMCPReadProof(m.human.pages.artifactMasterToken, a, e.grant.Scope.ArtifactID, store.EnginePin())
		writeSession = hmac.Equal([]byte(r.Header.Get("Mcp-Session-Id")), []byte(proof.session))
	}
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(craftNativeChatRunWriteWindow))
	var call gridCraftMCPToolCall
	var callReason string
	var resource struct {
		URI string `json:"uri"`
	}
	switch req.Method {
	case "initialize", "tools/list", "resources/list":
		// Answered below, without opening the workbook.
	case "tools/call":
		call, callReason = parseGridCraftMCPTool(req.Params, true)
		if callReason != "" {
			refuse(callReason)
			return
		}
		if gridCraftMCPAccess(call.Name) == gridCraftMCPWrite {
			if !writePilot {
				refuse(gridCraftMCPCapabilityUnavailable)
				return
			}
			base, confirmed := proof.verify(call.readReceipt)
			invocation := proof.invocation(req.ID)
			if !writeSession || invocation == "" || !confirmed {
				refuse("read_receipt_required")
				return
			}
			ctx = context.WithValue(ctx, gridCraftMCPReceiverWriteKey{}, true)
			result, reason := m.gridCraftMCPWrite(ctx, e, qualified, manager, call, base, invocation)
			if reason != "" {
				refuse(reason)
				return
			}
			reply(gridCraftMCPAddNotes(result, m.sheetWarnings(ctx, e)), nil)
			return
		}
	case "resources/read":
		if json.Unmarshal(req.Params, &resource) != nil || !gridCraftMCPResource(resource.URI) {
			refuse(gridCraftMCPCapabilityUnavailable)
			return
		}
	default:
		reply(nil, &gridCraftMCPError{Code: -32601, Message: "method not found"})
		return
	}

	var result any
	var version int64
	var reason string
	if gridCraftMCPLists(req.Method) {
		result, reason = m.gridCraftListed(ctx, e, store, qualified, manager, req.Method, writeSession || writePilot && req.Method == "initialize")
	} else {
		result, version, reason = m.gridCraftHostedRead(ctx, e, store, manager, req.Method, call, resource.URI)
	}
	if reason != "" {
		refuse(reason)
		return
	}
	if writePilot && m.gridCraftMCPWriteAllowed(ctx, nil, a) {
		if req.Method == "initialize" {
			w.Header().Set("Mcp-Session-Id", proof.session)
		}
		if writeSession && (call.Name == "read_range" || call.Name == "get_cell") {
			result = gridCraftMCPAddReadReceipt(result, proof.receipt(version))
		}
	}
	if req.Method == "tools/call" && (call.Name == "list_commands" || call.Name == "inspect_workbook") {
		result = gridCraftMCPAddWithheld(result, m.gridCraftStructuralReady(ctx, a.WorkspaceID, qualified))
	}
	if req.Method == "tools/call" {
		result = gridCraftMCPAddNotes(result, m.sheetWarnings(ctx, e))
	}
	reply(result, nil)
}

// Report expiry only to the run authenticated by artifactAgentRequestMode.
func (m *craftNativeAgentManager) gridCraftMCPCredentialRefusal(ctx context.Context, a *artifactRunAuthority) string {
	pages := m.human.pages
	original, err := pages.artifactPrincipalOriginalCredential(ctx, a)
	if err != nil || !original.Valid() {
		return CraftSheetReasonNotAttached
	}
	expiry, err := original.Expiry()
	if limit, ok := artifactRunSignInLimit(ctx, pages.pageAuthReader(ctx), original); ok {
		expiry = limit
	}
	if err != nil || expiry.IsZero() || time.Now().Before(expiry) {
		return CraftSheetReasonNotAttached
	}
	if pages.checkArtifactRunPrincipal(ctx, a) != nil {
		return CraftSheetReasonNotAttached
	}
	current, err := loadOriginalCredential(ctx, pages.pageAuthReader(ctx), original.UserID, original.Kind, original.ID)
	if err != nil || current.reference.Binding != original.Binding || current.reference.UserAuthorityRevision != original.UserAuthorityRevision {
		return CraftSheetReasonNotAttached
	}
	return CraftSheetReasonAuthExpired
}

func (m *craftNativeAgentManager) auditGridCraftMCPRead(ctx context.Context, e *craftNativeAgentEntry, version int64, call gridCraftMCPToolCall, result any) bool {
	a := e.chat.authority
	payload := map[string]any{"source": "gridcraft_mcp", "run_id": a.RunID, "page_id": e.grant.Scope.ArtifactID, "version": version, "tool": call.Name}
	if call.Name == "read_range" {
		proof, ok := gridCraftMCPRangeProof(call.Arguments, result)
		if !ok {
			return false
		}
		for field, value := range proof {
			payload[field] = value
		}
	}
	tx, err := m.writer(ctx)
	if err != nil {
		return false
	}
	defer tx.Rollback()
	defer accessreads.Bind(ctx, m.human.pages.db, tx)()
	if m.checkRun(ctx, tx, e) != nil {
		return false
	}
	notify, err := appendAuthorizationAudit(ctx, tx, m.human.pages.journal, journal.Entry{
		WorkspaceID: a.WorkspaceID, CrewID: a.CrewID, AgentID: a.AgentID, TraceID: a.RunID,
		ActorType: journal.ActorUser, ActorID: a.HumanUserID,
		Type: journal.EntryArtifactSheetRead, Summary: "Agent read the attached Sheet through GridCraft MCP", Payload: payload,
	})
	if err != nil || tx.Commit() != nil {
		return false
	}
	notify()
	return true
}

// Extract geometry and counts from the pinned engine's read result. Workbook
// values, formula text and RPC arguments do not enter the durable audit.
func gridCraftMCPRangeProof(arguments json.RawMessage, result any) (map[string]any, bool) {
	var requested struct {
		Formulas bool `json:"formulas"`
	}
	var envelope struct {
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
	}
	var returned struct {
		Sheet  string  `json:"sheet"`
		Range  string  `json:"range"`
		Values [][]any `json:"values"`
	}
	raw, ok := result.(json.RawMessage)
	if !ok || json.Unmarshal(arguments, &requested) != nil || json.Unmarshal(raw, &envelope) != nil || len(envelope.Content) != 1 ||
		json.Unmarshal([]byte(envelope.Content[0].Text), &returned) != nil || returned.Values == nil {
		return nil, false
	}
	cells, formulaTexts := 0, 0
	for _, row := range returned.Values {
		cells += len(row)
		if requested.Formulas {
			for _, value := range row {
				if text, ok := value.(string); ok && strings.HasPrefix(text, "=") {
					formulaTexts++
				}
			}
		}
	}
	return map[string]any{"formulas": requested.Formulas, "sheet": returned.Sheet, "range": returned.Range, "cells_returned": cells, "formula_texts_returned": formulaTexts}, true
}

func gridCraftMCPResource(uri string) bool {
	return uri == "gridcraft://workbook" || uri == "gridcraft://commands" || uri == "gridcraft://functions"
}

// gridCraftMCPListedTools is the run's tools/list: the engine's catalog cut to
// the host allowlist, with the write tools only when this run may write and
// each of them declaring the read_receipt it must carry. sorts: craft_tools
// offers this run edit_workbook, so write_range sends a sort there.
func gridCraftMCPListedTools(catalog []json.RawMessage, writeEnabled, sorts bool) []json.RawMessage {
	tools := make([]json.RawMessage, 0, len(catalog))
	for _, rawTool := range catalog {
		var tool struct {
			Name string `json:"name"`
		}
		if json.Unmarshal(rawTool, &tool) != nil || tool.Name == gridCraftMCPReplaceTool {
			continue
		}
		switch gridCraftMCPAccess(tool.Name) {
		case gridCraftMCPRead:
			tools = append(tools, rawTool)
		case gridCraftMCPWrite:
			if writeEnabled {
				if tool.Name == "write_range" && sorts {
					rawTool = gridCraftMCPDescribe(rawTool, gridCraftSortNote)
				}
				if described := gridCraftMCPDeclareReadReceipt(rawTool); described != nil {
					tools = append(tools, described)
				}
			}
		}
	}
	// The host defines replace_in_range itself; the engine only applies the
	// write_range it resolves to.
	if writeEnabled {
		if described := gridCraftMCPDeclareReadReceipt(gridCraftMCPReplaceDefinition); described != nil {
			tools = append(tools, described)
		}
	}
	return tools
}

// gridCraftMCPDescribe adds a note to the description of an engine tool.
func gridCraftMCPDescribe(rawTool json.RawMessage, note string) json.RawMessage {
	var tool map[string]json.RawMessage
	var description string
	if json.Unmarshal(rawTool, &tool) != nil || tool["description"] != nil && json.Unmarshal(tool["description"], &description) != nil {
		return rawTool
	}
	tool["description"], _ = json.Marshal(strings.TrimSpace(description + note))
	described, err := json.Marshal(tool)
	if err != nil {
		return rawTool
	}
	return described
}

// gridCraftEngineCatalogMethod asks gridCraftMCPReadResult for the engine's
// whole tool catalog (craftagent adapter only; never an MCP method).
const gridCraftEngineCatalogMethod = "craftagent/catalog"

// gridCraftMCPMaxResult bounds one answer of the engine.
const gridCraftMCPMaxResult = 1 << 20

func gridCraftMCPReadResult(ctx context.Context, reader *craftsession.HostedReader, method string, call gridCraftMCPToolCall, uri string) (any, string) {
	if method == gridCraftEngineCatalogMethod {
		catalog, err := gridCraftCatalogOf(ctx, reader)
		if err != nil {
			return nil, CraftSheetReasonEngineFailed
		}
		// The engine's own list, uncut: craftagent cuts it to the policy.
		return catalog.Tools, ""
	}

	operation, args := "crewship.read", any(call)
	if method == "resources/read" {
		operation, args = "crewship.resource", map[string]string{"uri": uri}
	}
	raw, err := reader.HostedCall(ctx, operation, args)
	var answer struct {
		OK     bool            `json:"ok"`
		Reason string          `json:"reason"`
		Result json.RawMessage `json:"result"`
	}
	if err != nil || len(raw) > gridCraftMCPMaxResult || json.Unmarshal(raw, &answer) != nil {
		return nil, CraftSheetReasonEngineFailed
	}
	if answer.OK && len(answer.Result) != 0 && answer.Result[0] == '{' {
		if method == "tools/call" && call.Name == "inspect_workbook" {
			return gridCraftMCPInspectSummary(answer.Result), ""
		}
		return answer.Result, ""
	}
	switch answer.Reason {
	case CraftSheetReasonInvalid, CraftSheetReasonFormula, gridCraftMCPCapabilityUnavailable:
		return nil, answer.Reason
	default:
		return nil, CraftSheetReasonEngineFailed
	}
}

// gridCraftHostedRead runs one read on the hosted GridCraft engine at the
// document's head and releases the answer only while the run may still read
// it: the MCP receiver and the craftagent GridCraft adapter share it. A
// tools/call read is audited; an unaudited read is refused.
func (m *craftNativeAgentManager) gridCraftHostedRead(ctx context.Context, e *craftNativeAgentEntry, store *mooring.NativeStore, manager *craftsession.Manager, method string, call gridCraftMCPToolCall, uri string) (any, int64, string) {
	a := &e.chat.authority
	state, err := store.Read(ctx, e.grant.Scope)
	if err != nil {
		return nil, 0, CraftSheetReasonEngineFailed
	}
	if reason, _ := m.sheetGate(ctx, e, false); reason != "" {
		return nil, 0, reason
	}
	key := craftsession.HostedWorkbookKey{
		WorkspaceID: a.WorkspaceID, PageID: e.grant.Scope.ArtifactID,
		Version: state.LatestVersion, EnginePin: store.EnginePin(),
	}
	ctx, cancel := context.WithTimeout(ctx, craftNativeChatRunEngineWindow)
	defer cancel()
	if !m.gridCraftLists.settle(ctx) {
		return nil, 0, CraftSheetReasonBusy
	}
	// The run may have been stopped, or lost the Sheet, while it waited in line.
	waiting := craftsession.WaitForSlot(ctx, CraftNativeSheetSlotWait, func(ctx context.Context) error { return m.toolAuthority(ctx, e) })
	reader, release, err := manager.AcquireHostedReader(waiting, key, func() ([]byte, error) {
		return nativeAgentDocumentBytes(state)
	})
	if errors.Is(err, errCraftNativeAgentDenied) {
		return nil, 0, m.gridCraftMCPCredentialRefusal(ctx, a)
	}
	if errors.Is(err, craftsession.ErrBusy) {
		return nil, 0, CraftSheetReasonBusy
	}
	if err != nil {
		return nil, 0, CraftSheetReasonEngineFailed
	}
	defer release()
	info, err := reader.HostedCall(ctx, "crewship.info", struct{}{})
	var profile struct {
		Profile string `json:"profile"`
	}
	if err != nil || json.Unmarshal(info, &profile) != nil || profile.Profile != craftsession.HostedGridcraftProfile {
		return nil, 0, gridCraftMCPCapabilityUnavailable
	}
	result, reason := gridCraftMCPReadResult(ctx, reader, method, call, uri)
	// Workbook content might have taken a long time to read. Release it only
	// while the original principal can still read this attachment.
	if m.toolAuthority(ctx, e) != nil {
		return nil, 0, m.gridCraftMCPCredentialRefusal(ctx, a)
	}
	if !m.config.GridCraftMCPPilot(ctx, a.AgentID, a.CrewID) {
		return nil, 0, CraftSheetReasonFeatureOff
	}
	if reason != "" {
		return nil, 0, reason
	}
	if method == "tools/call" && !m.auditGridCraftMCPRead(ctx, e, key.Version, call, result) {
		return nil, 0, CraftSheetReasonEngineFailed
	}
	return result, key.Version, ""
}
