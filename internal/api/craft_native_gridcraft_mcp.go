package api

import (
	"context"
	"crypto/hmac"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/craftsession"
	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/mooring"
)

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
	if !m.hostedMCPSelected(ctx, &a, "gridcraft_mcp_read") {
		return false
	}
	_, manager := m.hostedGridCraftWorkbook(e)
	return manager != nil
}

func (m *craftNativeAgentManager) gridCraftMCP(w http.ResponseWriter, r *http.Request) {
	if m == nil {
		w.Header().Set("Cache-Control", "no-store")
		replyError(w, http.StatusServiceUnavailable, "GridCraft MCP unavailable")
		return
	}
	admitted := m.admitHostedMCP(w, r, craftapps.Sheet, "GridCraft", "", m.config.GridCraftMCPPilot, m.config.GridCraftMCPReader != nil)
	if admitted == nil {
		return
	}
	req, reply, refuse, e := admitted.request, admitted.reply, admitted.refuse, admitted.entry
	ctx := admitted.bound.Context()
	a := &e.chat.authority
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
	store := mooring.NewNativeStore(m.human.pages.db, cfg)
	writePilot := m.gridCraftMCPWriteAllowed(ctx, nil, a)
	var proof mooring.HostedMCPReadProof
	var writeSession bool
	if writePilot {
		proof = newGridCraftMCPReadProof(m.human.pages.artifactMasterToken, a, e.grant.Scope.ArtifactID, store.EnginePin())
		writeSession = hmac.Equal([]byte(admitted.bound.Header.Get("Mcp-Session-Id")), []byte(proof.Session()))
	}
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(craftNativeChatRunWriteWindow))
	var call gridCraftMCPToolCall
	var callReason string
	var resource struct {
		URI string `json:"uri"`
	}
	switch req.Method {
	case "initialize", "tools/list", "resources/list":
	case "tools/call":
		call, callReason = parseGridCraftMCPTool(req.Params, true)
		if callReason != "" {
			refuse(callReason)
			return
		}
		if gridCraftMCPAccess(call.Name) == gridCraftMCPWrite {
			if !writePilot || call.Name == "format_range" && !qualified.profile.GridCraftMCPFormat {
				refuse(gridCraftMCPCapabilityUnavailable)
				return
			}
			base, confirmed := proof.Verify(call.readReceipt)
			invocation := proof.Invocation(req.ID)
			if !writeSession || invocation == "" || !confirmed {
				refuse("read_receipt_required")
				return
			}
			ctx = context.WithValue(ctx, hostedMCPReceiverWriteKey{}, true)
			result, reason := m.gridCraftMCPWrite(ctx, e, qualified, manager, call, base, invocation)
			if reason != "" {
				refuse(reason)
				return
			}
			reply(result, nil)
			return
		}
	case "resources/read":
		if json.Unmarshal(req.Params, &resource) != nil || !gridCraftMCPResource(resource.URI) {
			refuse(gridCraftMCPCapabilityUnavailable)
			return
		}
	default:
		reply(nil, &hostedMCPError{Code: -32601, Message: "method not found"})
		return
	}

	state, err := store.Read(ctx, e.grant.Scope)
	if err != nil {
		refuse(CraftSheetReasonEngineFailed)
		return
	}
	key := craftsession.HostedWorkbookKey{
		WorkspaceID: a.WorkspaceID, PageID: e.grant.Scope.ArtifactID,
		Version: state.LatestVersion, EnginePin: store.EnginePin(),
	}
	ctx, cancel := context.WithTimeout(ctx, craftNativeChatRunEngineWindow)
	defer cancel()
	reader, release, err := manager.AcquireHostedReader(ctx, key, func() ([]byte, error) {
		return nativeAgentDocumentBytes(state)
	})
	if errors.Is(err, craftsession.ErrBusy) {
		refuse(CraftSheetReasonBusy)
		return
	}
	if err != nil {
		refuse(CraftSheetReasonEngineFailed)
		return
	}
	defer release()
	info, err := reader.HostedCall(ctx, "crewship.info", struct{}{})
	var profile struct {
		Profile string `json:"profile"`
	}
	if err != nil || json.Unmarshal(info, &profile) != nil || profile.Profile != craftsession.HostedGridcraftProfile {
		refuse(gridCraftMCPCapabilityUnavailable)
		return
	}
	result, reason := gridCraftMCPReadResult(ctx, reader, req.Method, call, resource.URI, writeSession || writePilot && req.Method == "initialize", qualified.profile.GridCraftMCPFormat)
	// Workbook content might have taken a long time to read. Release it only
	// while the original principal can still read this attachment.
	if m.toolAuthority(ctx, e) != nil {
		refuse(m.hostedMCPCredentialRefusal(ctx, a))
		return
	}
	if !m.config.GridCraftMCPPilot(ctx, a.AgentID, a.CrewID) {
		refuse(CraftSheetReasonFeatureOff)
		return
	}
	if reason != "" {
		refuse(reason)
		return
	}
	if req.Method == "tools/call" && !m.auditGridCraftMCPRead(ctx, e, key.Version, call, result) {
		refuse(CraftSheetReasonEngineFailed)
		return
	}
	if writePilot && m.gridCraftMCPWriteAllowed(ctx, nil, a) {
		if req.Method == "initialize" {
			w.Header().Set("Mcp-Session-Id", proof.Session())
		}
		if writeSession && (call.Name == "read_range" || call.Name == "get_cell") {
			result = gridCraftMCPAddReadReceipt(result, proof.Receipt(key.Version))
		}
	}
	reply(result, nil)
}

func (m *craftNativeAgentManager) auditGridCraftMCPRead(ctx context.Context, e *craftNativeAgentEntry, version int64, call gridCraftMCPToolCall, result any) bool {
	payload := hostedMCPAuditPayload(e, "gridcraft_mcp", version, call.Name)
	if call.Name == "read_range" {
		proof, ok := gridCraftMCPRangeProof(call.Arguments, result)
		if !ok {
			return false
		}
		for field, value := range proof {
			payload[field] = value
		}
	}
	return m.auditHostedMCPRead(ctx, e, journal.EntryArtifactSheetRead, "Agent read the attached Sheet through GridCraft MCP", payload)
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

func gridCraftMCPReadResult(ctx context.Context, reader *craftsession.HostedReader, method string, call gridCraftMCPToolCall, uri string, writeEnabled bool) (any, string) {
	const maxResult = 1 << 20
	switch method {
	case "initialize", "tools/list", "resources/list":
		raw, err := reader.HostedCall(ctx, "crewship.catalog", struct{}{})
		var catalog struct {
			Tools        []json.RawMessage `json:"tools"`
			Resources    []json.RawMessage `json:"resources"`
			Instructions string            `json:"instructions"`
		}
		if err != nil || len(raw) > maxResult || json.Unmarshal(raw, &catalog) != nil {
			return nil, CraftSheetReasonEngineFailed
		}
		switch method {
		case "tools/list":
			tools := make([]json.RawMessage, 0, len(catalog.Tools))
			for _, rawTool := range catalog.Tools {
				var tool struct {
					Name string `json:"name"`
				}
				if json.Unmarshal(rawTool, &tool) != nil {
					continue
				}
				switch gridCraftMCPAccess(tool.Name) {
				case gridCraftMCPRead:
					tools = append(tools, rawTool)
				case gridCraftMCPWrite:
					if writeEnabled {
						if described := gridCraftMCPDeclareReadReceipt(rawTool); described != nil {
							tools = append(tools, described)
						}
					}
				}
			}
			if writeEnabled && formatEnabled {
				tools = append(tools, gridCraftMCPDeclareReadReceipt(gridCraftFormatTool))
			}
			return map[string]any{"tools": tools}, ""
		case "resources/list":
			resources := make([]json.RawMessage, 0, len(catalog.Resources))
			for _, rawResource := range catalog.Resources {
				var resource struct {
					URI string `json:"uri"`
				}
				if json.Unmarshal(rawResource, &resource) == nil && gridCraftMCPResource(resource.URI) {
					resources = append(resources, rawResource)
				}
			}
			return map[string]any{"resources": resources}, ""
		default:
			if writeEnabled {
				catalog.Instructions += gridCraftMCPWriteInstructions
			}
			return map[string]any{
				"protocolVersion": "2025-03-26",
				"serverInfo":      map[string]string{"name": "gridcraft", "version": "1.0.0"},
				"capabilities":    map[string]any{"tools": struct{}{}, "resources": struct{}{}},
				"instructions":    catalog.Instructions,
			}, ""
		}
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
	if err != nil || len(raw) > maxResult || json.Unmarshal(raw, &answer) != nil {
		return nil, CraftSheetReasonEngineFailed
	}
	if answer.OK && len(answer.Result) != 0 && answer.Result[0] == '{' {
		return answer.Result, ""
	}
	switch answer.Reason {
	case CraftSheetReasonInvalid, CraftSheetReasonFormula, gridCraftMCPCapabilityUnavailable:
		return nil, answer.Reason
	default:
		return nil, CraftSheetReasonEngineFailed
	}
}
