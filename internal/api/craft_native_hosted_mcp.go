package api

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/journal"
)

type hostedMCPRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type hostedMCPReply struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *hostedMCPError `json:"error,omitempty"`
}

type hostedMCPError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type hostedMCPCall struct {
	request hostedMCPRequest
	reply   func(any, *hostedMCPError)
	refuse  func(string)
	bound   *http.Request
	entry   *craftNativeAgentEntry
}

func (m *craftNativeAgentManager) admitHostedMCP(w http.ResponseWriter, r *http.Request, application, label, selection string, pilot func(context.Context, string, string) bool, readerAvailable bool) *hostedMCPCall {
	w.Header().Set("Cache-Control", "no-store")
	if m == nil || !m.enabled || !readerAvailable || pilot == nil || m.human == nil || m.human.pages == nil {
		replyError(w, http.StatusServiceUnavailable, label+" MCP unavailable")
		return nil
	}
	var req hostedMCPRequest
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil || json.Unmarshal(raw, &req) != nil || req.JSONRPC != "2.0" || len(req.ID) == 0 || req.Method == "" {
		replyError(w, http.StatusBadRequest, "invalid "+label+" MCP request")
		return nil
	}
	reply := func(result any, rpcError *hostedMCPError) {
		writeJSON(w, http.StatusOK, hostedMCPReply{JSONRPC: "2.0", ID: req.ID, Result: result, Error: rpcError})
	}
	// Every refusal keeps its public shape (only the reason) and is logged
	// with the stage that refused it, never with request or document content.
	refuseAt := func(ctx context.Context, stage, reason string, err error) {
		logHostedMCPRefusal(ctx, label, req.Method, stage, reason, err)
		if req.Method == "tools/call" {
			text, _ := json.Marshal(map[string]string{"reason": reason})
			reply(map[string]any{"isError": true, "content": []map[string]string{{"type": "text", "text": string(text)}}}, nil)
			return
		}
		reply(nil, &hostedMCPError{Code: -32000, Message: reason})
	}
	refuse := func(stage, reason string) { refuseAt(r.Context(), stage, reason, nil) }
	gate := &craftNativeChatBuffer{header: http.Header{}}
	r, allowed := m.human.pages.artifactAgentRequestMode(gate, r, false)
	if !allowed {
		refuse("request_mode", CraftSheetReasonNotAttached)
		return nil
	}
	a, _ := r.Context().Value(artifactRunKey{}).(*artifactRunAuthority)
	if a == nil || a.Unattended || a.HumanUserID == "" {
		refuse("authority", CraftSheetReasonNotAttached)
		return nil
	}
	if !pilot(r.Context(), a.AgentID, a.CrewID) {
		refuse("pilot", CraftSheetReasonFeatureOff)
		return nil
	}
	if selection != "" && !m.hostedMCPSelected(r.Context(), a, selection) {
		refuse("selection", CraftSheetReasonNotAttached)
		return nil
	}
	bound, e, err := m.bindChatRunForApplication(r, a, application)
	if err != nil {
		refuseAt(r.Context(), "binding", m.hostedMCPCredentialRefusal(r.Context(), a), err)
		return nil
	}
	if e.chat == nil || e.chat.viaAgentFiles || e.grant.Application != application {
		refuse("entry", CraftSheetReasonNotAttached)
		return nil
	}
	ctx := bound.Context()
	if err := m.toolAuthority(ctx, e); err != nil {
		refuseAt(ctx, "tool_authority", m.hostedMCPCredentialRefusal(ctx, a), err)
		return nil
	}
	if !m.human.apps.agentsAllow(ctx, application, craftapps.OpAlways) {
		refuseAt(ctx, "agents_app", CraftSheetReasonNotAttached, nil)
		return nil
	}
	call := func(reason string) { refuseAt(ctx, "call", reason, nil) }
	return &hostedMCPCall{request: req, reply: reply, refuse: call, bound: bound, entry: e}
}

// logHostedMCPRefusal records which admission stage refused a hosted MCP
// call. The cause is kept only when it is a short refusal code (as for the
// Sheet chat run), so no request, instruction or document text is logged.
func logHostedMCPRefusal(ctx context.Context, label, method, stage, reason string, err error) {
	cause := ""
	if err != nil && craftNativeChatRefusalCode.MatchString(err.Error()) {
		cause = err.Error()
	}
	if !craftNativeChatRefusalCode.MatchString(method) {
		method = ""
	}
	slog.WarnContext(ctx, "craft hosted MCP call refused", "application", label, "method", method, "stage", stage, "reason", reason, "cause", cause)
}

func (m *craftNativeAgentManager) hostedMCPSelected(ctx context.Context, a *artifactRunAuthority, selection string) bool {
	var selected bool
	err := m.human.pages.db.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM journal_entries
		WHERE id=? AND trace_id=? AND workspace_id=? AND agent_id=? AND entry_type='run.started'
		AND json_type(payload, '$.host_admitted')='true'
		AND json_type(payload, ?)='true'
	)`, "run-start:"+a.RunID, a.RunID, a.WorkspaceID, a.AgentID, "$.metadata."+selection).Scan(&selected)
	return err == nil && selected
}

// Report expiry only to the run authenticated by artifactAgentRequestMode.
func (m *craftNativeAgentManager) hostedMCPCredentialRefusal(ctx context.Context, a *artifactRunAuthority) string {
	pages := m.human.pages
	original, err := pages.artifactPrincipalOriginalCredential(ctx, a)
	if err != nil || !original.Valid() {
		return CraftSheetReasonNotAttached
	}
	expiry, err := original.Expiry()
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

func hostedMCPAuditPayload(e *craftNativeAgentEntry, source string, version int64, tool string) map[string]any {
	return map[string]any{
		"source": source, "run_id": e.chat.authority.RunID, "page_id": e.grant.Scope.ArtifactID,
		"version": version, "tool": tool,
	}
}

func (m *craftNativeAgentManager) auditHostedMCPRead(ctx context.Context, e *craftNativeAgentEntry, typ journal.EntryType, summary string, payload map[string]any) bool {
	a := e.chat.authority
	tx, err := m.writer(ctx)
	if err != nil {
		return false
	}
	defer tx.Rollback()
	if m.checkRun(ctx, tx, e) != nil {
		return false
	}
	notify, err := appendAuthorizationAudit(ctx, tx, m.human.pages.journal, journal.Entry{
		WorkspaceID: a.WorkspaceID, CrewID: a.CrewID, AgentID: a.AgentID, TraceID: a.RunID,
		ActorType: journal.ActorUser, ActorID: a.HumanUserID,
		Type: typ, Summary: summary, Payload: payload,
	})
	if err != nil || tx.Commit() != nil {
		return false
	}
	notify()
	return true
}
