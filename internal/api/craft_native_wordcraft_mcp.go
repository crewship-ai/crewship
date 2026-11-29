package api

import (
	"context"
	"crypto/hmac"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/craftsession"
	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/mooring"
)

const wordCraftMCPReadSelection = "wordcraft_mcp_read"

func (m *craftNativeAgentManager) wordCraftMCP(w http.ResponseWriter, r *http.Request) {
	admitted := m.admitHostedMCP(w, r, craftapps.Word, "WordCraft", wordCraftMCPReadSelection, m.config.WordCraftMCPPilot, m.config.WordCraftMCPReader != nil)
	if admitted == nil {
		return
	}
	req, reply, refuse, e := admitted.request, admitted.reply, admitted.refuse, admitted.entry
	ctx := admitted.bound.Context()
	a := &e.chat.authority
	qualified, ok := m.documents.resolveDocument(craftapps.Word, e.grant.Proof.pin)
	if !ok || qualified.application.Store.Format != "" {
		refuse(gridCraftMCPCapabilityUnavailable)
		return
	}
	manager := m.config.WordCraftMCPReader(qualified.profile)
	if manager == nil || m.human.pages.artifactMasterToken == "" {
		refuse(gridCraftMCPCapabilityUnavailable)
		return
	}

	proof := hostedMCPReadProof(m.human.pages.artifactMasterToken, craftapps.Word, a, e.grant.Scope.ArtifactID,
		mooring.NewNativeStore(m.human.pages.db, qualified.application.Store).EnginePin())
	writeSession := hmac.Equal([]byte(admitted.bound.Header.Get("Mcp-Session-Id")), []byte(proof.Session()))
	switch req.Method {
	case "ping":
		reply(struct{}{}, nil)
	case "initialize":
		w.Header().Set("Mcp-Session-Id", proof.Session())
		reply(map[string]any{
			"protocolVersion": "2024-11-05", "serverInfo": map[string]string{"name": "wordcraft", "version": "1"},
			"capabilities": map[string]any{"tools": struct{}{}},
			"instructions": "Read the Word document attached to this chat message.",
		}, nil)
	case "tools/list":
		tools := wordCraftMCPReadTools
		if writeSession && m.hostedMCPWriteAllowed(ctx, nil, e) {
			tools = append(append([]json.RawMessage(nil), tools...), wordCraftMCPAppendTool)
		}
		reply(map[string]any{"tools": tools}, nil)
	case "tools/call":
		if input, ok := wordCraftMCPAppendArgs(req.Params); ok {
			if !writeSession || !m.hostedMCPWriteAllowed(ctx, nil, e) {
				refuse(gridCraftMCPCapabilityUnavailable)
				return
			}
			base, confirmed := proof.Verify(input.ReadReceipt)
			invocation := proof.Invocation(req.ID)
			if invocation == "" || !confirmed {
				refuse("read_receipt_required")
				return
			}
			_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(craftNativeChatRunWriteWindow))
			result, reason := m.wordCraftMCPAppend(ctx, e, qualified, manager, base, invocation, input.Text)
			if reason != "" {
				refuse(reason)
				return
			}
			reply(result, nil)
			return
		}
		name, ok := wordCraftMCPReadName(req.Params)
		if !ok {
			refuse(gridCraftMCPCapabilityUnavailable)
			return
		}
		_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(craftNativeChatRunWriteWindow))
		result, reason := m.wordCraftMCPRead(ctx, e, qualified, manager, name)
		if reason != "" {
			refuse(reason)
			return
		}
		if !m.config.WordCraftMCPPilot(ctx, a.AgentID, a.CrewID) {
			refuse(CraftSheetReasonFeatureOff)
			return
		}
		reply(result, nil)
	default:
		reply(nil, &hostedMCPError{Code: -32601, Message: "method not found"})
	}
}

var wordCraftMCPReadTools = []json.RawMessage{
	json.RawMessage(`{"name":"get_text","description":"Read body text from the attached Word document.","inputSchema":{"type":"object","properties":{},"additionalProperties":false},"annotations":{"readOnlyHint":true}}`),
	json.RawMessage(`{"name":"inspect_document","description":"Read the attached Word document's structure and styles.","inputSchema":{"type":"object","properties":{},"additionalProperties":false},"annotations":{"readOnlyHint":true}}`),
}

func wordCraftMCPReadName(params json.RawMessage) (string, bool) {
	// MCP clients (Claude Code among them) add request metadata in _meta; it
	// carries nothing the tool reads, so it is allowed as GridCraft allows it.
	fields, ok := nativeAgentEngineParams(params, []string{"name"}, "arguments", "_meta")
	var name string
	if !ok || json.Unmarshal(fields["name"], &name) != nil || name != "get_text" && name != "inspect_document" {
		return "", false
	}
	if fields["arguments"] == nil {
		return name, true
	}
	var args map[string]json.RawMessage
	return name, json.Unmarshal(fields["arguments"], &args) == nil && args != nil && len(args) == 0
}

func (m *craftNativeAgentManager) wordCraftMCPRead(ctx context.Context, e *craftNativeAgentEntry, doc qualifiedNativeDocumentProfile, manager *craftsession.Manager, name string) (any, string) {
	cfg := doc.application.Store
	cfg.Enabled, cfg.Leases, cfg.Authorize = m.human.enabled, m.human.leases, m.human.authorizeNative
	store := mooring.NewNativeStore(m.human.pages.db, cfg)
	state, err := store.Read(ctx, e.grant.Scope)
	if err != nil {
		return nil, CraftSheetReasonEngineFailed
	}
	a := &e.chat.authority
	key := craftsession.HostedDocumentKey{
		WorkspaceID: a.WorkspaceID, PageID: e.grant.Scope.ArtifactID,
		Version: state.LatestVersion, EnginePin: store.EnginePin(),
	}
	ctx, cancel := context.WithTimeout(ctx, craftNativeChatRunEngineWindow)
	defer cancel()
	presence := m.sheetPresence(ctx, e, craftSheetPresenceRead, nil)
	defer presence.end()
	reader, release, err := manager.AcquireHostedWordCraftReader(ctx, key, func() ([]byte, error) {
		return nativeAgentDocumentBytes(state)
	})
	if errors.Is(err, craftsession.ErrBusy) {
		return nil, CraftSheetReasonBusy
	}
	if err != nil {
		return nil, CraftSheetReasonEngineFailed
	}
	defer release()
	raw, err := reader.HostedWordCraftRead(ctx, name)
	var response struct {
		IsError *bool             `json:"isError"`
		Content []json.RawMessage `json:"content"`
	}
	if err != nil || len(raw) > 1<<20 || json.Unmarshal(raw, &response) != nil || response.IsError == nil || *response.IsError || len(response.Content) == 0 {
		return nil, CraftSheetReasonEngineFailed
	}
	if m.toolAuthority(ctx, e) != nil {
		return nil, m.hostedMCPCredentialRefusal(ctx, a)
	}
	if !m.human.apps.agentsAllow(ctx, craftapps.Word, craftapps.OpAlways) {
		return nil, CraftSheetReasonNotAttached
	}
	audit := hostedMCPAuditPayload(e, "wordcraft_mcp", key.Version, name)
	if !m.auditHostedMCPRead(ctx, e, journal.EntryArtifactWordRead, "Agent read the attached Word document through WordCraft MCP", audit) {
		return nil, CraftSheetReasonEngineFailed
	}
	proof := hostedMCPReadProof(m.human.pages.artifactMasterToken, craftapps.Word, a, key.PageID, key.EnginePin)
	return hostedMCPAddReadReceipt(raw, "WordCraft read_receipt for this document revision: "+proof.Receipt(key.Version)), ""
}
