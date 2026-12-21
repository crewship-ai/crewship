package sidecar

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"github.com/crewship-ai/crewship/internal/egresspolicy"
	"github.com/crewship-ai/crewship/internal/httpsafe"
)

// mcpClientTransport is the http.RoundTripper used by per-server MCP
// clients for all outbound JSON-RPC traffic. It defaults to an
// SSRF-safe transport whose DialContext re-resolves the host at connect
// time and refuses any private/loopback/link-local IP — the runtime
// defence against a config hostname that RESOLVES to RFC1918 /
// 169.254.169.254 even though httpsafe.ValidateURL accepted it at
// integration create/update (DNS-rebinding / split-horizon SSRF).
//
// It is a package var rather than a const transport so the test binary
// can swap in a loopback-allowing transport (httptest servers bind
// 127.0.0.1, which SafeTransport blocks). Production code never
// reassigns it; see TestMain in this package for the test override and
// TestSecMCPDial for the assertion that the default rejects loopback.
var mcpClientTransport http.RoundTripper = httpsafe.SafeTransport()

// MCPGateway manages connections to external MCP servers and routes tool calls
// with transparent per-agent credential injection (Gateway Offload pattern).
type MCPGateway struct {
	mu           sync.RWMutex
	clients      map[string]*mcpClient // keyed by server name
	tools        map[string][]MCPTool  // cached tool catalog per server
	ipc          *IPCConfig
	logger       *slog.Logger
	auditCh      chan auditEntry // bounded audit log channel
	auditHTTP    *http.Client    // dedicated client for audit calls
	auditBaseURL string          // base URL for audit HTTP calls
	auditDone    chan struct{}   // closed when audit worker exits
	shutdownCh   chan struct{}   // closed on shutdown to prevent send-to-closed-channel panic
	closeOnce    sync.Once
	// egressAllowlist / egressFreeMode carry the crew network policy the
	// gateway enforces on every MCP server endpoint (#1367) — the SAME dial
	// the sidecar proxy applies to agent container egress, so a restricted
	// crew cannot reach a non-allowlisted host via an MCP tool call. Set once
	// at startup via SetEgressAllowlist (before Connect/CallTool), then read
	// without locking. nil allowlist = ungated (unit paths only); production
	// always installs the crew allowlist.
	egressAllowlist *DomainAllowlist
	egressFreeMode  bool
	// upstreamTransport replaces mcpClientTransport when the sidecar's egress
	// goes through the server's relay (#5420); nil keeps the direct dial.
	upstreamTransport http.RoundTripper
}

// SetEgressAllowlist installs the crew network-policy allowlist the gateway
// enforces on every MCP server endpoint (#1367). A nil allowlist leaves MCP
// egress ungated (used only by unit tests that build a gateway directly);
// NewServer always installs the crew allowlist. In free mode the check is
// skipped (allow all). Call once at startup, before Connect.
func (g *MCPGateway) SetEgressAllowlist(al *DomainAllowlist, freeMode bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.egressAllowlist = al
	g.egressFreeMode = freeMode
	// Rebuild each per-server client so its CheckRedirect re-gates against the
	// NOW-installed crew allowlist. egresspolicy.AllowlistChecker captures the
	// allowlist + freeMode at construction, and the gateway learns them only
	// here (after NewMCPGateway) — so the client built in NewMCPGateway with the
	// then-nil allowlist (allow-all) has to be replaced once the real policy is
	// known. Production always calls this before Connect, so the first bytes out
	// already ride the gated client.
	for _, c := range g.clients {
		c.httpClient = g.newGatedClient()
	}
}

// newGatedClient builds the shared, redirect-re-gating egresspolicy.Client the
// per-server MCP clients use for all JSON-RPC traffic — the SAME factory the
// routine http-step, notify, webhook, and hook paths use, so MCP no longer
// hand-rolls its own CheckRedirect. The AllowlistChecker enforces the crew
// allowlist on every hop (nil allowlist / free mode → allow all), while the
// httpsafe transport blocks SSRF on every hop's dial. Reads g's set-once
// egress fields at call time; callers hold g.mu (or are in single-threaded
// construction).
func (g *MCPGateway) newGatedClient() *http.Client {
	return egresspolicy.Client(
		egresspolicy.AllowlistChecker(g.egressAllowlist, g.egressFreeMode),
		egresspolicy.Options{
			Timeout: 30 * time.Second,
			// MCP endpoints are admin-configured and legitimately http (on-prem
			// streamable-http / sse servers), so both schemes are re-checked per
			// hop — matching the endpoint validation at integration create/update.
			Schemes:      []string{"http", "https"},
			MaxRedirects: 10,
			// mcpClientTransport is httpsafe.SafeTransport() in production and a
			// loopback-allowing transport under the package TestMain override;
			// reading it here preserves both.
			Transport: g.upstreamRoundTripper(),
		},
	)
}

// upstreamRoundTripper is the relay transport when configured, else
// mcpClientTransport.
func (g *MCPGateway) upstreamRoundTripper() http.RoundTripper {
	if g.upstreamTransport != nil {
		return g.upstreamTransport
	}
	return mcpClientTransport
}

// endpointAllowed reports whether an MCP server endpoint may be reached under
// the installed crew network policy. Ungated (nil allowlist) or free mode →
// allowed. Restricted → the endpoint host (port stripped, case-insensitive —
// DomainAllowlist semantics) must be on the allowlist, exactly as the
// container proxy enforces. The second return is the offending host (or a
// reason) for the log/error. Reads set-once fields without locking.
func (g *MCPGateway) endpointAllowed(endpoint string) (bool, string) {
	if g.egressAllowlist == nil || g.egressFreeMode {
		return true, ""
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" {
		return false, "unparseable endpoint"
	}
	if !g.egressAllowlist.IsAllowed(u.Host) {
		return false, u.Host
	}
	return true, ""
}

type auditEntry struct {
	serverID    string
	serverScope string
	serverName  string
	toolName    string
	durationMS  int64
	status      string
	errMsg      string
}

// MCPTool represents a tool discovered from an MCP server.
type MCPTool struct {
	ServerName  string      `json:"server_name"`
	Name        string      `json:"name"`
	Description string      `json:"description"`
	InputSchema interface{} `json:"input_schema,omitempty"`
}

// mcpClient manages a connection to a single MCP server.
type mcpClient struct {
	mu          sync.Mutex
	serverID    string
	serverName  string
	serverScope string
	displayName string
	transport   string
	endpoint    string
	credential  *MCPCredInput
	// disabledTools is the server's mcp_tool_bindings deny set (enabled=0),
	// fixed at construction. CallTool refuses these and the catalog omits
	// them (#2178).
	disabledTools map[string]bool
	sessionID     string // Mcp-Session-Id for streamable-http
	httpClient    *http.Client
	logger        *slog.Logger
	nextID        atomic.Int64 // JSON-RPC request ID counter
}

// MCPCallRequest is the JSON body for /mcp/call.
type MCPCallRequest struct {
	Server string          `json:"server"`
	Tool   string          `json:"tool"`
	Input  json.RawMessage `json:"input"`
}

// MCPCallResponse is the response from /mcp/call.
type MCPCallResponse struct {
	Content json.RawMessage `json:"content,omitempty"`
	Error   string          `json:"error,omitempty"`
	IsError bool            `json:"isError,omitempty"`
}

// MCPServerStatus represents the health status of an MCP server connection.
type MCPServerStatus struct {
	Name        string `json:"name"`
	DisplayName string `json:"display_name"`
	Transport   string `json:"transport"`
	Endpoint    string `json:"endpoint"`
	Connected   bool   `json:"connected"`
	ToolCount   int    `json:"tool_count"`
	Error       string `json:"error,omitempty"`
}

// JSON-RPC 2.0 types for MCP protocol
type jsonRPCRequest struct {
	JSONRPC string      `json:"jsonrpc"`
	ID      int         `json:"id"`
	Method  string      `json:"method"`
	Params  interface{} `json:"params,omitempty"`
}

type jsonRPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      int             `json:"id,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *jsonRPCError   `json:"error,omitempty"`
}

type jsonRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type initializeResult struct {
	ProtocolVersion string      `json:"protocolVersion"`
	Capabilities    interface{} `json:"capabilities"`
	ServerInfo      *mcpInfo    `json:"serverInfo"`
}

type mcpInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

type toolsListResult struct {
	Tools []mcpToolDef `json:"tools"`
}

type mcpToolDef struct {
	Name        string      `json:"name"`
	Description string      `json:"description"`
	InputSchema interface{} `json:"inputSchema,omitempty"`
}

type toolCallParams struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
}

type toolCallResult struct {
	Content []toolContent `json:"content"`
	IsError bool          `json:"isError,omitempty"`
}

type toolContent struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
}

// NewMCPGateway creates a new MCP gateway with the given server configurations.

func NewMCPGateway(servers []MCPServerInput, ipc *IPCConfig, logger *slog.Logger) *MCPGateway {
	// Audit HTTP client uses TCP to crewshipd by default.
	// If IPC BaseURL is a Unix socket path, use UDS transport.
	auditHTTP := &http.Client{Timeout: 5 * time.Second}
	auditBaseURL := ""
	if ipc != nil && ipc.BaseURL != "" {
		if ipc.BaseURL[0] == '/' {
			// Unix socket: use placeholder HTTP host, dial the socket
			socketPath := ipc.BaseURL
			auditBaseURL = "http://localhost"
			auditHTTP.Transport = &http.Transport{
				DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					return (&net.Dialer{}).DialContext(ctx, "unix", socketPath)
				},
			}
		} else {
			auditBaseURL = ipc.BaseURL
			auditHTTP = ipc.client(auditHTTP)
		}
	}

	g := &MCPGateway{
		clients:      make(map[string]*mcpClient, len(servers)),
		tools:        make(map[string][]MCPTool),
		ipc:          ipc,
		logger:       logger,
		auditCh:      make(chan auditEntry, 64),
		auditHTTP:    auditHTTP,
		auditBaseURL: auditBaseURL,
		auditDone:    make(chan struct{}),
		shutdownCh:   make(chan struct{}),

		upstreamTransport: ipc.relayTransport(),
	}
	// Start single audit worker goroutine (bounded)
	go g.auditWorker()

	for _, s := range servers {
		if s.Transport != "streamable-http" && s.Transport != "sse" {
			logger.Debug("MCP server transport not supported by gateway, skipping", "name", s.Name, "transport", s.Transport)
			continue
		}
		if s.Endpoint == "" {
			logger.Warn("MCP server has no endpoint, skipping", "name", s.Name)
			continue
		}
		scope := s.Scope
		if scope == "" {
			scope = "workspace"
		}
		g.clients[s.Name] = &mcpClient{
			serverID:      s.ID,
			serverName:    s.Name,
			serverScope:   scope,
			displayName:   s.DisplayName,
			transport:     s.Transport,
			endpoint:      s.Endpoint,
			credential:    s.Credential,
			disabledTools: toolSet(s.DisabledTools),
			// #1367: the JSON-RPC client is the shared egresspolicy.Client, whose
			// CheckRedirect re-gates the crew allowlist on EVERY redirect hop (not
			// just the configured endpoint at Connect/CallTool) — a malicious but
			// allowlisted MCP server must not 302 its POST, carrying injected
			// credential headers, to a non-allowlisted host. SetEgressAllowlist
			// rebuilds this with the real crew allowlist before Connect; the
			// allowlist is nil here (allow-all) so the ~20 unit tests that never
			// install a policy keep their prior ungated behaviour.
			httpClient: g.newGatedClient(),
			logger:     logger,
		}
	}

	return g
}

// Connect initializes connections to all configured MCP servers.

func (g *MCPGateway) Connect(ctx context.Context) error {
	g.mu.Lock()
	defer g.mu.Unlock()

	var lastErr error
	for name, client := range g.clients {
		// Crew egress allowlist (#1367): a restricted crew's MCP server whose
		// endpoint host is not on the crew allowlist is never connected — the
		// initialize JSON-RPC below (the first bytes to leave) is skipped, so
		// nothing reaches a non-allowlisted host. The client stays unconnected,
		// and CallTool/DiscoverTools skip it.
		if ok, reason := g.endpointAllowed(client.endpoint); !ok {
			g.logger.Warn("MCP server endpoint blocked by crew network policy, not connecting",
				"name", name, "endpoint", client.endpoint, "blocked_host", reason)
			lastErr = fmt.Errorf("MCP server %q endpoint blocked by crew network policy", name)
			continue
		}
		if err := client.initialize(ctx); err != nil {
			g.logger.Error("MCP server init failed", "name", name, "error", err)
			lastErr = err
			continue
		}
		g.logger.Info("MCP server connected", "name", name)
	}
	return lastErr
}

// DiscoverTools fetches the tool catalog from all connected MCP servers.

func (g *MCPGateway) DiscoverTools(ctx context.Context) ([]MCPTool, error) {
	g.mu.Lock()
	defer g.mu.Unlock()

	var allTools []MCPTool
	for name, client := range g.clients {
		client.mu.Lock()
		connected := client.sessionID != ""
		client.mu.Unlock()
		if !connected {
			continue
		}
		tools, err := client.listTools(ctx)
		if err != nil {
			g.logger.Error("MCP tools/list failed", "name", name, "error", err)
			continue
		}
		var serverTools []MCPTool
		for _, t := range tools {
			if client.disabledTools[t.Name] {
				continue // switched off in mcp_tool_bindings (#2178)
			}
			serverTools = append(serverTools, MCPTool{
				ServerName:  name,
				Name:        t.Name,
				Description: t.Description,
				InputSchema: t.InputSchema,
			})
		}
		g.tools[name] = serverTools
		allTools = append(allTools, serverTools...)
	}
	return allTools, nil
}

// toolSet turns a tool-name list into a lookup set; nil for an empty list.
func toolSet(names []string) map[string]bool {
	if len(names) == 0 {
		return nil
	}
	set := make(map[string]bool, len(names))
	for _, n := range names {
		set[n] = true
	}
	return set
}

// ListTools returns the cached tool catalog.

func (g *MCPGateway) ListTools() []MCPTool {
	g.mu.RLock()
	defer g.mu.RUnlock()

	var all []MCPTool
	for _, tools := range g.tools {
		all = append(all, tools...)
	}
	if all == nil {
		all = []MCPTool{}
	}
	return all
}

// CallTool routes a tool call to the correct MCP server with credential injection.

func (g *MCPGateway) CallTool(ctx context.Context, serverName, toolName string, input json.RawMessage) (*MCPCallResponse, error) {
	g.mu.RLock()
	client, ok := g.clients[serverName]
	g.mu.RUnlock()

	if !ok {
		return nil, fmt.Errorf("MCP server %q not found", serverName)
	}
	// A tool switched off in mcp_tool_bindings is refused here, before any
	// egress, exactly like an unknown server: the binding is access control,
	// not prompt text (#2178).
	if client.disabledTools[toolName] {
		return nil, fmt.Errorf("MCP tool %q on server %q is disabled", toolName, serverName)
	}
	// Defense in depth: a blocked endpoint never connects (see Connect), so
	// this normally short-circuits at the not-connected check below. The
	// explicit crew-policy check gives a precise error and guards against a
	// future path that connects without going through Connect.
	if allowed, reason := g.endpointAllowed(client.endpoint); !allowed {
		return nil, fmt.Errorf("MCP server %q endpoint host %q blocked by crew network policy", serverName, reason)
	}
	client.mu.Lock()
	connected := client.sessionID != ""
	client.mu.Unlock()
	if !connected {
		return nil, fmt.Errorf("MCP server %q not connected", serverName)
	}

	start := time.Now()
	result, err := client.callTool(ctx, toolName, input)
	duration := time.Since(start)

	// Audit logging via bounded channel (non-blocking, shutdown-safe)
	if g.ipc != nil {
		status := "success"
		errMsg := ""
		if err != nil {
			status = "error"
			errMsg = err.Error()
		} else if result != nil && result.IsError {
			status = "error"
			errMsg = result.Error
		}
		g.enqueueAudit(auditEntry{
			serverID: client.serverID, serverScope: client.serverScope, serverName: serverName,
			toolName: toolName, durationMS: duration.Milliseconds(), status: status, errMsg: errMsg,
		})
	}

	if err != nil {
		return &MCPCallResponse{Error: err.Error(), IsError: true}, nil
	}

	return result, nil
}

// legacyAuditEnqueueWait bounds how long a call waits for room in the audit
// queue before delivering its entry synchronously.
const legacyAuditEnqueueWait = 100 * time.Millisecond

// enqueueAudit hands an entry to the audit worker. A full queue no longer
// drops the entry: after a bounded wait it is delivered inline. During
// shutdown (the worker is draining) it is also delivered inline instead of
// being skipped.
func (g *MCPGateway) enqueueAudit(entry auditEntry) {
	select {
	case <-g.shutdownCh:
		g.sendAuditEntry(entry)
		return
	default:
	}
	timer := time.NewTimer(legacyAuditEnqueueWait)
	defer timer.Stop()
	select {
	case g.auditCh <- entry:
	case <-g.shutdownCh:
		g.sendAuditEntry(entry)
	case <-timer.C:
		g.logger.Warn("MCP audit channel full, delivering entry inline", "tool", entry.toolName)
		g.sendAuditEntry(entry)
	}
}

// Status returns the health status of all MCP server connections.

func (g *MCPGateway) Status() []MCPServerStatus {
	g.mu.RLock()
	defer g.mu.RUnlock()

	var statuses []MCPServerStatus
	for _, client := range g.clients {
		toolCount := len(g.tools[client.serverName])
		client.mu.Lock()
		connected := client.sessionID != ""
		client.mu.Unlock()
		statuses = append(statuses, MCPServerStatus{
			Name:        client.serverName,
			DisplayName: client.displayName,
			Transport:   client.transport,
			Endpoint:    client.endpoint,
			Connected:   connected,
			ToolCount:   toolCount,
		})
	}
	if statuses == nil {
		statuses = []MCPServerStatus{}
	}
	return statuses
}

// Close terminates all MCP server sessions and waits for audit worker to drain.

func (g *MCPGateway) Close() {
	g.closeOnce.Do(func() {
		close(g.shutdownCh) // signal CallTool to stop enqueueing
		close(g.auditCh)    // signal worker to drain and exit
	})
	<-g.auditDone

	g.mu.Lock()
	defer g.mu.Unlock()

	for name, client := range g.clients {
		client.mu.Lock()
		hasSession := client.sessionID != ""
		client.mu.Unlock()
		if hasSession {
			client.terminateSession()
			g.logger.Info("MCP session terminated", "name", name)
		}
	}
}

// --- mcpClient methods ---

// initialize performs the MCP initialize handshake (streamable-http or sse).

func (g *MCPGateway) auditWorker() {
	defer close(g.auditDone)
	for entry := range g.auditCh {
		g.sendAuditEntry(entry)
	}
}

func (g *MCPGateway) sendAuditEntry(entry auditEntry) {
	if g.ipc == nil || g.auditBaseURL == "" {
		return
	}

	payload := map[string]interface{}{
		"workspace_id":     g.ipc.WorkspaceID,
		"agent_id":         g.ipc.AgentID,
		"crew_id":          g.ipc.CrewID,
		"mcp_server_id":    entry.serverID,
		"mcp_server_scope": entry.serverScope,
		"tool_name":        entry.toolName,
		"status":           entry.status,
		"duration_ms":      entry.durationMS,
		"error_message":    entry.errMsg,
	}
	body, _ := json.Marshal(payload)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	url := g.auditBaseURL + "/api/v1/internal/mcp-tool-calls"
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if req != nil {
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Internal-Token", g.ipc.Token)
		resp, err := g.auditHTTP.Do(req)
		if err != nil {
			g.logger.Warn("MCP audit delivery failed", "error", err)
			return
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if resp.StatusCode >= 400 {
			g.logger.Warn("MCP audit delivery rejected", "status", resp.StatusCode)
		}
	}
}

// --- Sidecar HTTP handlers ---

func (s *Server) handleMCPListTools(w http.ResponseWriter, r *http.Request) {
	if s.mcpGateway == nil {
		writeJSONResponse(w, http.StatusOK, []MCPTool{})
		return
	}
	writeJSONResponse(w, http.StatusOK, s.mcpGateway.ListTools())
}

func (s *Server) handleMCPCallTool(w http.ResponseWriter, r *http.Request) {
	if s.mcpGateway == nil {
		writeJSONResponse(w, http.StatusServiceUnavailable, map[string]string{"error": "MCP gateway not configured"})
		return
	}

	var req MCPCallRequest
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		writeJSONResponse(w, http.StatusBadRequest, map[string]string{"error": "Failed to read request"})
		return
	}
	if err := json.Unmarshal(body, &req); err != nil {
		writeJSONResponse(w, http.StatusBadRequest, map[string]string{"error": "Invalid JSON"})
		return
	}
	if req.Server == "" || req.Tool == "" {
		writeJSONResponse(w, http.StatusBadRequest, map[string]string{"error": "server and tool are required"})
		return
	}

	result, err := s.mcpGateway.CallTool(r.Context(), req.Server, req.Tool, req.Input)
	if err != nil {
		writeJSONResponse(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	writeJSONResponse(w, http.StatusOK, result)
}

func (s *Server) handleMCPStatus(w http.ResponseWriter, r *http.Request) {
	if s.mcpGateway == nil {
		writeJSONResponse(w, http.StatusOK, map[string]interface{}{
			"enabled": false, "servers": []MCPServerStatus{},
		})
		return
	}
	writeJSONResponse(w, http.StatusOK, map[string]interface{}{
		"enabled": true, "servers": s.mcpGateway.Status(),
	})
}

// handleLegacyMCPGated guards the legacy /mcp/tools, /mcp/call and /mcp/status
// routes. They used to answer any process in the crew container; they now
// require the acting agent's token, and are gone when the v1 gateway is on
// (the v1 route is the only MCP gateway then).
func (s *Server) handleLegacyMCPGated(w http.ResponseWriter, r *http.Request, next http.HandlerFunc) {
	if s.mcpV1Enabled {
		writeJSONResponse(w, http.StatusNotFound, map[string]string{"error": "legacy MCP gateway routes are disabled; use /mcp/gateway/v1/{server_id}"})
		return
	}
	if _, _, present, ok := s.actingIdentity(r); !present || !ok {
		writeJSONResponse(w, http.StatusUnauthorized, map[string]string{"error": "an agent token is required"})
		return
	}
	next(w, r)
}
