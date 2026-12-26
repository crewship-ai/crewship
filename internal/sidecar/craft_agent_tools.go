package sidecar

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"github.com/crewship-ai/crewship/internal/craftagent"
)

// Native tools of every Craft application through one compact surface
// (docs/specs/craft-native.md): craft_documents, craft_create, craft_tools, craft_call and craft_undo as
// MCP tools, and POST /craft/agent-tools for "crewship agent craft". The
// sidecar only proves which run asks and forwards a bounded request; the host
// binds the document, the person's consent and the application's catalog.

const craftAgentToolsHostPath = "/api/v1/internal/craft-native/agent-tools"

// craftAgentToolsBodyLimit bounds one request: 256 KiB of params plus the rest.
const craftAgentToolsBodyLimit = 272 << 10

var craftAgentMCPTools = []memoryMCPToolDescriptor{
	{
		Name:        "craft_documents",
		Description: "List the Craft documents (Sheet .xlsx, Word .docx, CAD .dxf, FigCraft, PDF, presentation .pptx) of this chat that you may use: the one the person attached or has open beside the chat, those you created here, and those the person shared with you. Each line says the app, version, whether you may write, and whether the app's agent tools are on. When a line has start (content, tool names, schemas), make your change from it without looking things up, all of it in one call. If the document the person means is not listed, tell them to open it in Artifacts, choose Share and give you Edit. Never work on a copy of such a file with another tool.",
		InputSchema: json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`),
	},
	{
		Name:        "craft_create",
		Description: "New document for the person in this chat: sheet (.xlsx), word (.docx), cad (.dxf), figcraft, pdf or presentation (.pptx). It is private to them and a card in the chat opens it; change it with craft_call. Pass its page_id as doc and the version as base_version. name is the title. Make your first craft_call from start in the result. Leave source out for an empty document, or give the path of a file you made in /output/<your agent>/ or /crew/shared/. For a designed PDF (invoice, offer, certificate) write a word document first, then create the pdf with from_doc. Use a new request_id for each document and repeat it only to retry the same one. On a refusal tell the person what it said.",
		InputSchema: json.RawMessage(`{"type":"object","required":["app","name","request_id"],"properties":{"app":{"type":"string","maxLength":32},"name":{"type":"string","minLength":1,"maxLength":120},"source":{"type":"string","maxLength":1024},"from_doc":{"type":"string","minLength":1,"maxLength":128,"description":"with app pdf: page_id of a Word document of this chat; its last saved version becomes the PDF"},"request_id":{"type":"string","minLength":1,"maxLength":128}},"additionalProperties":false}`),
	},
	{
		Name:        "craft_tools",
		Description: "Find the native tools of a Craft document's own application. Pass a short query (\"bold\", \"insert table\", \"chart\") for a compact list, or tool for one tool's full input schema. Pass next_offset as offset with the same query to continue. withheld=true counts unavailable tools by reason. Use the returned name for craft_call. A tool with confirm=true requires human confirmation. doc is the page_id from craft_documents; omit it when there is one document.",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"doc":{"type":"string","maxLength":128},"query":{"type":"string","maxLength":200},"tool":{"type":"string","maxLength":64},"limit":{"type":"integer","minimum":1,"maximum":50},"offset":{"type":"integer","minimum":0},"withheld":{"type":"boolean"}},"additionalProperties":false}`),
	},
	{
		Name:        "craft_call",
		Description: "Call one tool craft_tools lists for a document. Reads need only tool and params. A change needs base_version (the version you last read) and a new request_id; the result names the new version and what changed, and the person's open editor shows it. On a refusal follow refusal.hint: version_moved means read again; outcome_uncertain means repeat the exact call with the same request_id; holder_human or refused_by_consent means tell the person and stop. Do not ask or wait for approval yourself. When a call answers needs_confirmation, the chat asks the person and Crewship makes the change itself once they confirm: do not wait or repeat the call; craft_documents lists the answers in confirmations.",
		InputSchema: json.RawMessage(`{"type":"object","required":["tool"],"properties":{"doc":{"type":"string","maxLength":128},"tool":{"type":"string","maxLength":64},"params":{"type":"object"},"base_version":{"type":"integer","minimum":1},"request_id":{"type":"string","maxLength":128},"confirmation_id":{"type":"string","maxLength":64},"copy_as":{"type":"string","minLength":1,"maxLength":120,"description":"After lost_fidelity in a presentation: a name for a new document that takes the result, made from the last saved version. The original stays; losses says what the copy lacks. After a refusal and edits allowed again use a new request_id; the old one repeats the refusal."}},"additionalProperties":false}`),
	},
	{
		Name:        "craft_undo",
		Description: "When asked to undo your last Craft edit, restore the version immediately before your edit as a new version. Use the page_id and saved version from craft_documents and a fresh request_id. Only undo your own change in this chat. No original text is needed. Stop on refusal. For outcome_uncertain retry the identical request with the same request_id. Sheet cell edits use the Sheet undo tool.",
		InputSchema: json.RawMessage(`{"type":"object","required":["version","request_id"],"properties":{"doc":{"type":"string","minLength":1,"maxLength":128},"version":{"type":"integer","minimum":2},"request_id":{"type":"string","minLength":1,"maxLength":128}},"additionalProperties":false}`),
	},
}

func craftAgentMCPCatalog() []memoryMCPToolDescriptor {
	return append([]memoryMCPToolDescriptor(nil), craftAgentMCPTools...)
}

// craftAgentPacket turns an MCP tool's arguments into the host request. Only
// the documented keys pass; op comes from the tool name, never the model.
func craftAgentPacket(op string, args json.RawMessage) ([]byte, bool) {
	if len(args) == 0 {
		args = json.RawMessage(`{}`)
	}
	var in map[string]json.RawMessage
	if json.Unmarshal(args, &in) != nil {
		return nil, false
	}
	allowed, known := map[string][]string{
		"documents": {},
		"create":    {"app", "name", "source", "from_doc", "request_id"},
		"tools":     {"doc", "query", "tool", "limit", "offset", "withheld"},
		"call":      {"doc", "tool", "params", "base_version", "request_id", "confirmation_id", "copy_as"},
		"undo":      {"doc", "version", "request_id"},
	}[op]
	if !known {
		return nil, false
	}
	out := map[string]json.RawMessage{"op": json.RawMessage(`"` + op + `"`)}
	for k, v := range in {
		ok := false
		for _, a := range allowed {
			ok = ok || a == k
		}
		if !ok {
			return nil, false
		}
		out[k] = v
	}
	packet, err := json.Marshal(out)
	return packet, err == nil && len(packet) <= craftAgentToolsBodyLimit
}

// craftAgentTaskOps are the tools of a handed-over document: a task has one
// document and makes no other.
var craftAgentTaskOps = map[string]string{"craft_documents": "documents", "craft_tools": "tools", "craft_call": "call", "craft_undo": "undo"}

const craftAgentTaskCallDescription = "Call one native tool of the task's document. Reads need only tool and params. A change needs base_version (the version you last read) and a new request_id. status saved names the new version; status proposed means the document is unchanged and a person decides, and your next reads and changes continue from that proposal over the same base_version. On a refusal follow refusal.hint: version_moved means read again; outcome_uncertain means repeat the exact call with the same request_id."

func craftAgentTaskCatalog() []memoryMCPToolDescriptor {
	out := []memoryMCPToolDescriptor{}
	for _, t := range craftAgentMCPTools {
		if craftAgentTaskOps[t.Name] == "" {
			continue
		}
		if t.Name == "craft_call" {
			t.Description = craftAgentTaskCallDescription
		}
		out = append(out, t)
	}
	return out
}

// callCraftAgentTaskTool forwards one tool call of a task whose run token the
// caller has checked.
func (s *Server) callCraftAgentTaskTool(w http.ResponseWriter, r *http.Request, req memoryMCPRequest, slug, name string, args json.RawMessage) {
	op := craftAgentTaskOps[name]
	packet, ok := craftAgentPacket(op, args)
	if !ok {
		s.writeRoutinesMCPToolResult(w, req, http.StatusBadRequest, mustJSON(map[string]any{"status": "refused", "refusal": map[string]string{"reason": "invalid_params", "message": "Unknown tool, or unknown or oversized arguments.", "retry": "fix_request"}}))
		return
	}
	response, err := s.sendBoundedHostRequest(r, http.MethodPost, craftAgentToolsHostPath, packet, 2<<20, slug)
	if err != nil || response == nil || !json.Valid(response.body) {
		// An uncertain result is never reported as saved.
		s.writeRoutinesMCPToolResult(w, req, http.StatusServiceUnavailable, mustJSON(craftAgentTransportRefusal(op)))
		return
	}
	s.writeRoutinesMCPToolResult(w, req, response.status, response.body)
}

func (s *Server) craftAgentRun(r *http.Request) (string, bool) {
	token := bearerToken(r)
	_, slug, _, present, valid := s.identityForRunTokenCtx(r.Context(), token)
	return slug, strings.HasPrefix(token, "agtv2.") && present && valid
}

// respondCraftAgentMCPToolCall serves the craftAgentMCPTools, returning false for any other tool.
func (s *Server) respondCraftAgentMCPToolCall(w http.ResponseWriter, r *http.Request, req memoryMCPRequest, name string, args json.RawMessage) bool {
	op := map[string]string{"craft_documents": "documents", "craft_create": "create", "craft_tools": "tools", "craft_call": "call", "craft_undo": "undo"}[name]
	if op == "" {
		return false
	}
	if s.ipc == nil || !s.ipc.CraftSheetEnabled {
		s.writeRoutinesMCPToolResult(w, req, http.StatusForbidden, mustJSON(map[string]any{"status": "refused", "refusal": map[string]string{"reason": "feature_off", "message": "Native Craft agents are not available.", "retry": "never"}}))
		return true
	}
	slug, ok := s.craftAgentRun(r)
	if !ok && op == "documents" {
		// A run with no document lists none (KONTRAKT 5).
		s.writeRoutinesMCPToolResult(w, req, http.StatusOK, []byte(`{"documents":[]}`))
		return true
	}
	if !ok {
		s.writeRoutinesMCPToolResult(w, req, http.StatusNotFound, mustJSON(map[string]any{"status": "refused", "refusal": map[string]string{"reason": "not_bound", "message": "No such document is available to this run.", "hint": craftagent.NotBoundHint, "retry": "never"}}))
		return true
	}
	packet, ok := craftAgentPacket(op, args)
	if !ok {
		s.writeRoutinesMCPToolResult(w, req, http.StatusBadRequest, mustJSON(map[string]any{"status": "refused", "refusal": map[string]string{"reason": "invalid_params", "message": "Unknown or oversized arguments.", "retry": "fix_request"}}))
		return true
	}
	response, err := s.sendBoundedHostRequest(r, http.MethodPost, craftAgentToolsHostPath, packet, 2<<20, slug)
	if err != nil || response == nil || !json.Valid(response.body) {
		// An uncertain result is never reported as saved.
		s.writeRoutinesMCPToolResult(w, req, http.StatusServiceUnavailable, mustJSON(craftAgentTransportRefusal(op)))
		return true
	}
	s.writeRoutinesMCPToolResult(w, req, response.status, response.body)
	return true
}

// handleCraftAgentTools serves POST /craft/agent-tools for the CLI. The body
// is the host request shape; op must be one of craftAgentPacket's operations.
func (s *Server) handleCraftAgentTools(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.ipc == nil || !s.ipc.CraftSheetEnabled || r.Header.Get("Origin") != "" {
		writeJSONResponse(w, http.StatusForbidden, map[string]any{"status": "refused", "refusal": map[string]string{"reason": "feature_off", "message": "Native Craft agents are not available.", "retry": "never"}})
		return
	}
	slug, ok := s.craftAgentRun(r)
	if !ok {
		writeJSONResponse(w, http.StatusNotFound, map[string]any{"status": "refused", "refusal": map[string]string{"reason": "not_bound", "message": "No such document is available to this run.", "hint": craftagent.NotBoundHint, "retry": "never"}})
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, craftAgentToolsBodyLimit))
	var body map[string]json.RawMessage
	var op string
	if err == nil {
		err = json.Unmarshal(raw, &body)
	}
	if err == nil {
		err = json.Unmarshal(body["op"], &op)
	}
	delete(body, "op")
	args, _ := json.Marshal(body)
	packet, ok := craftAgentPacket(op, args)
	if err != nil || !ok {
		writeJSONResponse(w, http.StatusBadRequest, map[string]any{"status": "refused", "refusal": map[string]string{"reason": "invalid_params", "message": "Unknown or oversized arguments.", "retry": "fix_request"}})
		return
	}
	response, err := s.sendBoundedHostRequest(r, http.MethodPost, craftAgentToolsHostPath, packet, 2<<20, slug)
	if err != nil || response == nil || !json.Valid(response.body) {
		writeJSONResponse(w, http.StatusServiceUnavailable, craftAgentTransportRefusal(op))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(response.status)
	_, _ = w.Write(response.body)
}

// craftAgentTransportRefusal answers a host request that brought no answer.
// Listing documents or tools changes nothing, so it is never uncertain: it
// is an engine error the agent may ask again once. Only create, call and
// undo, which may have saved, are outcome_uncertain.
func craftAgentTransportRefusal(op string) map[string]any {
	if op == "documents" || op == "tools" {
		return map[string]any{"status": "refused", "refusal": map[string]string{"reason": "engine_error", "message": "The Craft engine did not answer; nothing was changed.", "hint": "Ask once more; if it fails again, tell the person.", "retry": "same_request"}}
	}
	return map[string]any{"status": "refused", "refusal": map[string]string{"reason": "outcome_uncertain", "message": "The outcome is uncertain.", "hint": "Send the exact same call again with the same request_id.", "retry": "same_request"}}
}
