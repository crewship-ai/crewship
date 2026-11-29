package sidecar

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
)

const gridCraftMCPHostPath = "/api/v1/internal/craft-native/gridcraft-mcp"
const wordCraftMCPHostPath = "/api/v1/internal/craft-native/wordcraft-mcp"

// handleHostedCraftMCP forwards only the native MCP public surface. The host
// resolves attachment, session, tool authority and invocation identity.
func (s *Server) handleHostedCraftMCP(w http.ResponseWriter, r *http.Request, label, hostPath string, enabled bool) {
	w.Header().Set("Cache-Control", "no-store")
	token := bearerToken(r)
	_, slug, _, present, valid := s.identityForRunTokenCtx(r.Context(), token)
	if !enabled || r.Header.Get("Origin") != "" ||
		!strings.HasPrefix(token, "agtv2.") || !present || !valid {
		http.Error(w, label+" MCP unavailable", http.StatusForbidden)
		return
	}
	if r.Method == http.MethodGet {
		w.Header().Set("Allow", http.MethodPost)
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	var req memoryMCPRequest
	if err != nil || json.Unmarshal(raw, &req) != nil {
		writeGridCraftMCPError(w, mcpNullID, -32700, "invalid or oversized MCP request")
		return
	}
	if req.JSONRPC != "2.0" || req.Method == "" || !validGridCraftMCPID(req.ID) {
		writeGridCraftMCPError(w, mcpNullID, -32600, "invalid MCP request")
		return
	}
	if len(req.ID) == 0 {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	switch req.Method {
	case "initialize", "ping", "tools/list", "tools/call", "resources/list", "resources/read":
	default:
		writeGridCraftMCPError(w, req.ID, -32601, "method not found")
		return
	}
	// The session header is a handle issued and verified by the host. The
	// agent's other headers, including identity and invocation IDs, stay local.
	headers := make(map[string]string, 1)
	if session := r.Header.Get("Mcp-Session-Id"); session != "" {
		headers["Mcp-Session-Id"] = session
	}
	response, err := s.sendBoundedHostRequestWithHeaders(r, http.MethodPost, hostPath, mustJSON(req), 2<<20, slug, headers)
	var result memoryMCPResponse
	if err != nil || response == nil || response.status != http.StatusOK ||
		json.Unmarshal(response.body, &result) != nil || result.JSONRPC != "2.0" ||
		(len(result.Result) == 0) == (result.Error == nil) {
		writeGridCraftMCPError(w, req.ID, -32000, label+" result unavailable")
		return
	}
	result.ID = req.ID
	if session := response.mcpSession; session != "" {
		w.Header().Set("Mcp-Session-Id", session)
	}
	writeJSONResponse(w, http.StatusOK, result)
}

func writeGridCraftMCPError(w http.ResponseWriter, id json.RawMessage, code int, message string) {
	writeJSONResponse(w, http.StatusOK, memoryMCPResponse{
		JSONRPC: "2.0",
		ID:      id,
		Error:   &memoryMCPRPCError{Code: code, Message: message},
	})
}

// MCP requests use string or number IDs. Omitted IDs denote notifications.
func validGridCraftMCPID(id json.RawMessage) bool {
	if len(id) == 0 {
		return true
	}
	switch id[0] {
	case '"', '-', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
		return true
	default:
		return false
	}
}
