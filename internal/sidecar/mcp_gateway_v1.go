package sidecar

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/crewship-ai/crewship/internal/httpsafe"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// MCP gateway v1 (credentials 1.0, PRD §5.2, G-01..G-05, D8).
//
// Contract (versioned by the "v1" in the path, not by the MCP revision):
//
//	POST /mcp/gateway/v1/{server_id}       streamable HTTP MCP, stateless
//	Authorization: Bearer <CREWSHIP_AGENT_TOKEN>  per-run agtv2 token
//
//   - 401 only for a missing, invalid, non-run (v1) or ended-run token.
//   - Everything else is an MCP answer: an ungranted server lists no tools, a
//     denied server/tool/lease/audit is a tool error (isError) whose text the
//     model can read and act on.
//   - The server list and the upstream credential come from crewshipd per
//     ACTING agent (POST /api/v1/internal/mcp-gateway/servers, proved with the
//     run token). Every tools/call fetches a fresh answer first, so a revoked
//     grant, removed binding, disabled server or expired lease refuses the very
//     next call; if crewshipd cannot answer, the call is refused (fail-closed).
//     Only tools/list uses the cached snapshot (60 s, fail-closed past 2 min).
//   - Toward the agent the gateway is a go-sdk server in Stateless mode, which
//     serves both 2026-07-28 (discover/_meta) clients and legacy initialize
//     clients without session state. Toward the upstream it is a go-sdk client
//     that negotiates its own version; any upstream session is keyed by
//     run × server × revision and never shared.
//   - Authorization is evaluated per tools/call on the JSON-RPC body
//     (params.name), never on Mcp-Name.
//   - The run token never leaves the sidecar; the credential is injected only
//     toward the configured origin over https and scrubbed from results.
//   - Every call writes an audit intent (durable, spooled) before egress and a
//     result after; if the intent cannot be recorded the call is refused.

const (
	mcpGatewayV1Prefix    = "/mcp/gateway/v1/"
	mcpGatewayServersPath = "/api/v1/internal/mcp-gateway/servers"
	mcpGatewayAuditPath   = "/api/v1/internal/mcp-gateway/audit"

	// mcpSnapshotRefreshAfter is how long tools/list reuses a per-agent
	// snapshot before refreshing it. tools/call never uses the cache.
	mcpSnapshotRefreshAfter = 60 * time.Second
	// mcpSnapshotMaxAge is the fail-closed bound for tools/list, the same
	// policy as credentialGrantMaxAge for the LLM path.
	mcpSnapshotMaxAge = credentialGrantMaxAge
	// mcpToolCatalogTTL bounds how long an upstream tools/list is reused.
	mcpToolCatalogTTL = 60 * time.Second
)

// mcpV1Snapshot is crewshipd's answer for one agent.
type mcpV1Snapshot struct {
	Version int               `json:"version"`
	AgentID string            `json:"agent_id"`
	TTLMS   int64             `json:"ttl_ms,omitempty"`
	Servers []mcpV1ServerSpec `json:"servers"`
}

// mcpV1ServerSpec is one HTTP MCP server bound to the agent.
type mcpV1ServerSpec struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	DisplayName string `json:"display_name,omitempty"`
	Scope       string `json:"scope,omitempty"` // workspace | crew
	Transport   string `json:"transport"`       // streamable-http
	Endpoint    string `json:"endpoint"`
	// Revision changes whenever the credential, the binding or the deny set
	// changes; it is part of the upstream session key.
	Revision      string           `json:"revision"`
	Credential    *mcpV1Credential `json:"credential,omitempty"`
	DisabledTools []string         `json:"disabled_tools,omitempty"`
	// LeaseExpiresAt (RFC 3339) bounds the grant independently of the
	// snapshot age; empty = no lease.
	LeaseExpiresAt string `json:"lease_expires_at,omitempty"`
}

// mcpV1Credential is the decrypted upstream credential. It never leaves the
// sidecar toward the agent.
type mcpV1Credential struct {
	ID     string `json:"id"`
	Type   string `json:"type"`             // bearer | api_key | basic
	Header string `json:"header,omitempty"` // api_key header (default X-API-Key)
	Token  string `json:"token"`
}

func (c *mcpV1Credential) hasSecret() bool { return c != nil && c.Token != "" }

// mcpGatewayCaller is the authenticated identity of one HTTP request.
type mcpGatewayCaller struct {
	agentID  string
	runID    string
	proof    string // the caller's run token, used only toward crewshipd
	serverID string
}

type mcpGatewayV1 struct {
	ipc    *IPCConfig
	logger *slog.Logger

	allowlist    *DomainAllowlist
	freeMode     bool
	allowPrivate bool

	// Hooks (tests swap them; production keeps the defaults).
	baseTransport http.RoundTripper
	now           func() time.Time
	refreshAfter  time.Duration
	maxAge        time.Duration

	// Upstream limits (mcpUpstreamMax*, mcpUpstreamCallTimeout).
	upstreamMaxResponseBytes int64
	upstreamMaxCallBytes     int64
	upstreamCallTimeout      time.Duration

	handler *mcp.StreamableHTTPHandler

	snapMu sync.Mutex
	snaps  map[string]*mcpAgentSnapshot

	pool  *mcpUpstreamPool
	audit *mcpAuditor
}

type mcpAgentSnapshot struct {
	mu        sync.Mutex
	fetchedAt time.Time
	servers   map[string]mcpV1ServerSpec
	failing   bool
}

func newMCPGatewayV1(ipc *IPCConfig, allowlist *DomainAllowlist, freeMode, allowPrivate bool, logger *slog.Logger) *mcpGatewayV1 {
	g := &mcpGatewayV1{
		ipc:          ipc,
		logger:       logger,
		allowlist:    allowlist,
		freeMode:     freeMode,
		allowPrivate: allowPrivate,
		now:          time.Now,
		refreshAfter: mcpSnapshotRefreshAfter,
		maxAge:       mcpSnapshotMaxAge,
		snaps:        map[string]*mcpAgentSnapshot{},

		upstreamMaxResponseBytes: mcpUpstreamMaxResponseBytes,
		upstreamMaxCallBytes:     mcpUpstreamMaxCallBytes,
		upstreamCallTimeout:      mcpUpstreamCallTimeout,
	}
	// The dial-time SSRF guard follows the crew's private-endpoint opt-in, so
	// an on-prem MCP server in RFC1918 works when the crew allows it.
	// Link-local / metadata stay blocked either way.
	if allowPrivate {
		g.baseTransport = httpsafe.SafeTransportForEndpoint(true)
	} else {
		g.baseTransport = mcpClientTransport
	}
	// Behind an internal crew bridge every upstream goes through the server's
	// egress relay (#5420), which resolves, checks and pins the address.
	if rt := ipc.relayTransport(); rt != nil {
		g.baseTransport = rt
	}
	g.pool = newMCPUpstreamPool(g)
	g.audit = newMCPAuditor(ipc, logger)
	g.handler = mcp.NewStreamableHTTPHandler(g.serverFor, &mcp.StreamableHTTPOptions{
		Stateless:                    true,
		PropagateRequestCancellation: true,
		MaxRequestBodyBytes:          4 << 20,
		Logger:                       logger,
	})
	return g
}

// Close releases upstream sessions and flushes the audit worker.
func (g *mcpGatewayV1) Close() {
	if g == nil {
		return
	}
	g.pool.closeAll()
	if g.audit != nil {
		g.audit.Close()
	}
}

// closeRun ends every upstream session of a finished run.
func (g *mcpGatewayV1) closeRun(runID string) {
	if g == nil || runID == "" {
		return
	}
	g.pool.closeRun(runID)
}

type mcpGatewayCallerKey struct{}

// handleMCPGatewayV1 is the /mcp/gateway/v1/{server_id} route.
func (s *Server) handleMCPGatewayV1(w http.ResponseWriter, r *http.Request) {
	if !s.mcpV1Enabled {
		writeJSONResponse(w, http.StatusNotFound, map[string]string{"error": "MCP gateway v1 is not enabled"})
		return
	}
	agentID, _, runID, present, ok := s.actingRunIdentity(r)
	if !present || !ok || runID == "" {
		// No resource_metadata: the agent must not start OAuth discovery
		// against the sidecar.
		w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
		writeJSONResponse(w, http.StatusUnauthorized, map[string]string{"error": "a live agent run token is required"})
		return
	}
	if s.mcpV1 == nil {
		writeJSONResponse(w, http.StatusServiceUnavailable, map[string]string{"error": "MCP gateway v1 is unavailable on this sidecar"})
		return
	}
	// The orchestrator writes url.PathEscape(server_id); read the escaped
	// path so an id can never smuggle a path separator.
	escaped := strings.TrimPrefix(r.URL.EscapedPath(), mcpGatewayV1Prefix)
	serverID, err := url.PathUnescape(escaped)
	// The server id is agent-controlled and lands in every audit record of
	// the request; an oversized one would make the record undeliverable.
	if err != nil || serverID == "" || len(serverID) > mcpMaxServerIDLen || strings.Contains(escaped, "/") || strings.Contains(serverID, "/") {
		writeJSONResponse(w, http.StatusNotFound, map[string]string{"error": "unknown MCP gateway path"})
		return
	}
	caller := mcpGatewayCaller{agentID: agentID, runID: runID, proof: bearerToken(r), serverID: serverID}
	ctx := context.WithValue(r.Context(), mcpGatewayCallerKey{}, caller)
	s.mcpV1.handler.ServeHTTP(w, r.WithContext(ctx))
}

// handleWellKnownNotFound answers OAuth discovery probes with a definite 404.
func (s *Server) handleWellKnownNotFound(w http.ResponseWriter, _ *http.Request) {
	writeJSONResponse(w, http.StatusNotFound, map[string]string{"error": "not found"})
}

// serverFor builds a throwaway MCP server for one authenticated request. It
// carries no state of its own; the middleware answers tools/list and
// tools/call for the caller bound into the request context.
func (g *mcpGatewayV1) serverFor(r *http.Request) *mcp.Server {
	caller, ok := r.Context().Value(mcpGatewayCallerKey{}).(mcpGatewayCaller)
	if !ok {
		return nil
	}
	srv := mcp.NewServer(&mcp.Implementation{Name: "crewship-mcp-gateway", Version: "1"}, &mcp.ServerOptions{
		// Tools only: the gateway forwards tools/list and tools/call and
		// advertises no (deprecated) logging capability.
		Capabilities: &mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{ListChanged: true}},
		Logger:       g.logger,
	})
	srv.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			switch method {
			case "tools/list":
				return g.listTools(ctx, caller)
			case "tools/call":
				call, ok := req.(*mcp.CallToolRequest)
				if !ok || call.Params == nil {
					return nil, errors.New("invalid tools/call request")
				}
				return g.callTool(ctx, caller, call)
			}
			return next(ctx, method, req)
		}
	})
	return srv
}

// --- snapshot -----------------------------------------------------------------

// authorize returns the caller's grant for its server from the cached
// snapshot, or a denial reason the model may read. tools/list uses it to
// decide what to show: a listing only reveals tool names, so a snapshot up to
// maxAge old is enough for a listing already cached. fresh reports whether
// the snapshot was fetched from crewshipd by this very request, which is as
// good as authorizeCall's fetch.
func (g *mcpGatewayV1) authorize(ctx context.Context, caller mcpGatewayCaller) (spec mcpV1ServerSpec, deny string, fresh bool) {
	servers, age, fetched, ok := g.snapshot(ctx, caller)
	if !ok || age > g.maxAge {
		return mcpV1ServerSpec{}, mcpAuthorityUnavailable, false
	}
	spec, deny = g.grantFor(servers, caller)
	return spec, deny, fetched
}

// authorizeCall authorizes one tools/call against a fresh answer from
// crewshipd (G-03): the cache is never trusted for egress, so a revocation
// takes effect on the next call. Any fetch failure refuses the call even when
// a fresh cached snapshot exists. A successful fetch also refreshes the cache
// that tools/list reads. It fetches exactly once per call.
func (g *mcpGatewayV1) authorizeCall(ctx context.Context, caller mcpGatewayCaller) (mcpV1ServerSpec, string) {
	started := g.now()
	servers, err := g.fetchSnapshot(ctx, caller)
	snap := g.agentSnapshot(caller.agentID)
	snap.mu.Lock()
	if err != nil {
		if !snap.failing {
			snap.failing = true
			g.logger.Warn("MCP gateway authorization fetch failed; refusing the call", "agent_id", caller.agentID, "reason", err.Error())
		}
		snap.mu.Unlock()
		return mcpV1ServerSpec{}, mcpAuthorityUnavailable
	}
	if snap.failing {
		g.logger.Info("MCP gateway snapshot refresh recovered", "agent_id", caller.agentID)
	}
	snap.failing = false
	// A concurrent fetch that started later wins; never roll the cache back.
	if !started.Before(snap.fetchedAt) {
		snap.servers = servers
		snap.fetchedAt = started
	}
	snap.mu.Unlock()
	return g.grantFor(servers, caller)
}

const mcpAuthorityUnavailable = "MCP gateway refused the call: the authorization snapshot from Crewship is unavailable or stale; try again shortly"

// grantFor picks the caller's server out of a snapshot and applies the lease.
func (g *mcpGatewayV1) grantFor(servers map[string]mcpV1ServerSpec, caller mcpGatewayCaller) (mcpV1ServerSpec, string) {
	spec, found := servers[caller.serverID]
	if !found {
		return mcpV1ServerSpec{}, fmt.Sprintf("MCP server %q is not granted to this agent", caller.serverID)
	}
	if spec.LeaseExpiresAt != "" {
		deadline, err := time.Parse(time.RFC3339, spec.LeaseExpiresAt)
		if err != nil || !g.now().Before(deadline) {
			return mcpV1ServerSpec{}, fmt.Sprintf("the credential lease for MCP server %q has expired", spec.Name)
		}
	}
	return spec, ""
}

func (g *mcpGatewayV1) agentSnapshot(agentID string) *mcpAgentSnapshot {
	g.snapMu.Lock()
	defer g.snapMu.Unlock()
	snap := g.snaps[agentID]
	if snap == nil {
		snap = &mcpAgentSnapshot{}
		g.snaps[agentID] = snap
	}
	return snap
}

// snapshot returns the acting agent's cached servers and the snapshot's age,
// refreshing it when older than refreshAfter (fetched reports that this call
// did). A failed refresh keeps the old snapshot; authorize applies the
// max-age bound.
func (g *mcpGatewayV1) snapshot(ctx context.Context, caller mcpGatewayCaller) (servers map[string]mcpV1ServerSpec, age time.Duration, fetched, ok bool) {
	snap := g.agentSnapshot(caller.agentID)

	snap.mu.Lock()
	defer snap.mu.Unlock()
	now := g.now()
	if snap.fetchedAt.IsZero() || now.Sub(snap.fetchedAt) >= g.refreshAfter {
		fresh, err := g.fetchSnapshot(ctx, caller)
		if err != nil {
			if !snap.failing {
				snap.failing = true
				g.logger.Warn("MCP gateway snapshot refresh failed", "agent_id", caller.agentID, "reason", err.Error())
			}
		} else {
			if snap.failing {
				g.logger.Info("MCP gateway snapshot refresh recovered", "agent_id", caller.agentID)
			}
			snap.failing = false
			snap.servers = fresh
			snap.fetchedAt = now
			fetched = true
		}
	}
	if snap.fetchedAt.IsZero() {
		return nil, 0, false, false
	}
	return snap.servers, now.Sub(snap.fetchedAt), fetched, true
}

// fetchSnapshot asks crewshipd for the agent's HTTP MCP servers. Errors are
// reason codes only: no body, no URL, no token.
func (g *mcpGatewayV1) fetchSnapshot(ctx context.Context, caller mcpGatewayCaller) (map[string]mcpV1ServerSpec, error) {
	if g.ipc == nil || g.ipc.BaseURL == "" {
		return nil, errors.New("ipc_not_configured")
	}
	body, _ := json.Marshal(map[string]string{
		"workspace_id": g.ipc.WorkspaceID,
		"agent_id":     caller.agentID,
		"run_id":       caller.runID,
	})
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, g.ipc.BaseURL+mcpGatewayServersPath, strings.NewReader(string(body)))
	if err != nil {
		return nil, errors.New("request_build_failed")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Internal-Token", g.ipc.Token)
	req.Header.Set("X-Crewship-Run-Token", caller.proof)
	resp, err := g.ipc.client(ipcClient).Do(req)
	if err != nil {
		return nil, errors.New("authority_unreachable")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("authority_http_%d", resp.StatusCode)
	}
	var snap mcpV1Snapshot
	if err := json.NewDecoder(http.MaxBytesReader(nil, resp.Body, 1<<20)).Decode(&snap); err != nil || snap.Version != 1 || snap.AgentID != caller.agentID {
		return nil, errors.New("invalid_snapshot")
	}
	out := make(map[string]mcpV1ServerSpec, len(snap.Servers))
	for _, s := range snap.Servers {
		if s.ID == "" || s.Endpoint == "" {
			continue
		}
		out[s.ID] = s
	}
	return out, nil
}

// --- tools/list and tools/call -------------------------------------------------

// listTools answers tools/list. The cached snapshot decides what is shown,
// and a listing the run's upstream session already holds is served from it.
// Anything that would reach the upstream with the credential (opening a
// session, or refreshing an expired listing) first needs a fresh answer from
// crewshipd, exactly as tools/call does (G-03): only the result is cached,
// never the authority to send the credential. A revoked grant or rotated
// credential therefore never goes upstream on a snapshot up to 2 minutes old.
func (g *mcpGatewayV1) listTools(ctx context.Context, caller mcpGatewayCaller) (*mcp.ListToolsResult, error) {
	spec, deny, fresh := g.authorize(ctx, caller)
	if deny != "" {
		return gatewayToolList([]*mcp.Tool{}), nil
	}
	if reason := g.egressRefusal(spec); reason != "" {
		return nil, errors.New(reason)
	}
	tools, cached := g.pool.cachedTools(caller.runID, spec)
	if !cached && spec.Credential.hasSecret() && !fresh {
		if spec, deny = g.authorizeCall(ctx, caller); deny != "" {
			return gatewayToolList([]*mcp.Tool{}), nil
		}
		if reason := g.egressRefusal(spec); reason != "" {
			return nil, errors.New(reason)
		}
		tools, cached = g.pool.cachedTools(caller.runID, spec)
	}
	if cached {
		return gatewayToolList(g.visibleTools(tools, spec)), nil
	}
	conn, err := g.pool.get(ctx, caller.runID, spec)
	if err != nil {
		return nil, fmt.Errorf("MCP server %q is unreachable", spec.Name)
	}
	upCtx, cancelUp := g.upstreamOpContext(ctx)
	tools, err = conn.listTools(upCtx)
	cancelUp()
	if err != nil {
		g.pool.evict(conn)
		return nil, fmt.Errorf("MCP server %q did not return its tools", spec.Name)
	}
	return gatewayToolList(g.visibleTools(tools, spec)), nil
}

// visibleTools drops the agent's disabled tools and scrubs the credential.
func (g *mcpGatewayV1) visibleTools(tools []*mcp.Tool, spec mcpV1ServerSpec) []*mcp.Tool {
	disabled := toolSet(spec.DisabledTools)
	out := make([]*mcp.Tool, 0, len(tools))
	for _, t := range tools {
		if disabled[t.Name] {
			continue
		}
		if t = scrubTool(t, spec.Credential); t != nil {
			out = append(out, t)
		}
	}
	return out
}

// gatewayToolList builds a tools/list result. The gateway answers tools/list
// itself instead of the SDK's handler, so it must fill the 2026-07-28
// cacheability fields the SDK would normalize: a client validates cacheScope
// as "public" or "private" and drops the whole list otherwise. The list is
// per caller (grants, disabled tools), so it is private and never cached.
func gatewayToolList(tools []*mcp.Tool) *mcp.ListToolsResult {
	return &mcp.ListToolsResult{Tools: tools, Cacheable: mcp.Cacheable{TTLMs: 0, CacheScope: "private"}}
}

func toolError(text string) *mcp.CallToolResult {
	return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: text}}}
}

// mcpMaxToolNameLen is the MCP tool name limit; mcpMaxServerIDLen bounds the
// server id from the request path. Both are agent-controlled and go into every
// audit record, which must stay deliverable (mcpauditspool.MaxRecordBytes).
const (
	mcpMaxToolNameLen = 128
	mcpMaxServerIDLen = 128
)

// toolNameProblem reports why an agent-supplied tool name is refused before
// anything is audited or sent upstream, or "" when it is acceptable.
func toolNameProblem(name string) string {
	switch {
	case name == "":
		return "the tool name is empty"
	case len(name) > mcpMaxToolNameLen:
		return fmt.Sprintf("the tool name is %d bytes long; the limit is %d", len(name), mcpMaxToolNameLen)
	case !utf8.ValidString(name):
		return "the tool name is not valid UTF-8"
	case strings.IndexFunc(name, unicode.IsControl) >= 0:
		return "the tool name contains control characters"
	}
	return ""
}

func (g *mcpGatewayV1) callTool(ctx context.Context, caller mcpGatewayCaller, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	name := req.Params.Name // the body, never the Mcp-Name header
	base := mcpAuditRecord{
		WorkspaceID: g.ipcWorkspace(), CrewID: g.ipcCrew(),
		AgentID: caller.agentID, RunID: caller.runID,
		ServerID: caller.serverID, ToolName: name,
	}
	deny := func(reason, code string) (*mcp.CallToolResult, error) {
		rec := base
		rec.Phase, rec.Status, rec.ErrorCode = "result", "denied", code
		g.audit.Deny(rec)
		return toolError(reason), nil
	}
	// Validate the agent-controlled name before anything is audited: an
	// oversized name would make crewshipd reject the intent and the result
	// for good, so the call would leave no trace.
	if problem := toolNameProblem(name); problem != "" {
		base.ToolName = auditToolName(name)
		return deny("MCP gateway refused the call: "+problem, "invalid_tool_name")
	}

	spec, reason := g.authorizeCall(ctx, caller)
	switch {
	case reason == mcpAuthorityUnavailable:
		return deny(reason, "authority_unavailable")
	case reason != "":
		return deny(reason, "not_authorized")
	}
	base.ServerName, base.ServerScope, base.Revision = spec.Name, spec.Scope, spec.Revision
	if spec.Credential != nil {
		base.CredentialID = spec.Credential.ID
	}
	if toolSet(spec.DisabledTools)[name] {
		return deny(fmt.Sprintf("MCP tool %q on server %q is disabled for this agent", name, spec.Name), "tool_disabled")
	}
	if reason := g.egressRefusal(spec); reason != "" {
		return deny(reason, "egress_refused")
	}

	// The intent is durable before anything reaches the upstream, the
	// session's initialize (which carries the credential) included (G-04).
	intent := base
	intent.Phase = "intent"
	intent.EventID = newEventID()
	if err := g.audit.Intent(intent); err != nil {
		g.logger.Warn("MCP gateway refused a call: audit intent not recorded", "agent_id", caller.agentID, "server_id", caller.serverID, "reason", err.Error())
		return deny("MCP gateway refused the call: the audit log is unavailable; try again shortly", "audit_unavailable")
	}
	result := intent
	result.Phase = "result"

	start := time.Now()
	conn, err := g.pool.get(ctx, caller.runID, spec)
	if err != nil {
		result.DurationMS = time.Since(start).Milliseconds()
		result.Status, result.ErrorCode = "error", "upstream_unreachable"
		g.audit.Record(result)
		return toolError(fmt.Sprintf("MCP server %q is unreachable", spec.Name)), nil
	}
	result.Protocol = conn.protocol

	upCtx, cancelUp := g.upstreamOpContext(ctx)
	res, err := conn.cs.CallTool(upCtx, &mcp.CallToolParams{Name: name, Arguments: rawArguments(req.Params.Arguments)})
	upTimedOut := errors.Is(upCtx.Err(), context.DeadlineExceeded)
	cancelUp()
	result.DurationMS = time.Since(start).Milliseconds()
	switch {
	case err != nil && ctx.Err() != nil:
		result.Status, result.ErrorCode = "timeout", "cancelled"
		g.audit.Record(result)
		return nil, ctx.Err()
	case err != nil && upTimedOut:
		g.pool.evict(conn)
		result.Status, result.ErrorCode = "timeout", "upstream_timeout"
		g.audit.Record(result)
		return toolError(fmt.Sprintf("MCP server %q did not finish tool %q within %v", spec.Name, name, g.upstreamCallTimeout)), nil
	case err != nil:
		// The session may be gone (expired legacy session, dropped
		// connection); the next call reconnects.
		g.pool.evict(conn)
		result.Status, result.ErrorCode = "error", "upstream_error"
		g.audit.Record(result)
		return toolError(fmt.Sprintf("MCP server %q failed to run tool %q", spec.Name, name)), nil
	}
	if res.IsError {
		result.Status, result.ErrorCode = "error", "tool_error"
	} else {
		result.Status = "success"
	}
	g.audit.Record(result)
	return scrubToolResult(res, spec.Credential), nil
}

func rawArguments(raw json.RawMessage) any {
	if len(raw) == 0 {
		return map[string]any{}
	}
	return raw
}

func (g *mcpGatewayV1) ipcWorkspace() string {
	if g.ipc == nil {
		return ""
	}
	return g.ipc.WorkspaceID
}

func (g *mcpGatewayV1) ipcCrew() string {
	if g.ipc == nil {
		return ""
	}
	return g.ipc.CrewID
}

// egressRefusal checks the crew network policy and the plaintext rule before
// anything leaves the sidecar.
func (g *mcpGatewayV1) egressRefusal(spec mcpV1ServerSpec) string {
	u, err := url.Parse(spec.Endpoint)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return fmt.Sprintf("MCP server %q has an invalid endpoint", spec.Name)
	}
	if spec.Transport != "" && spec.Transport != "streamable-http" {
		return fmt.Sprintf("MCP server %q uses transport %q, which the gateway does not serve", spec.Name, spec.Transport)
	}
	if !g.freeMode && g.allowlist != nil && !g.allowlist.IsAllowed(u.Host) {
		return fmt.Sprintf("MCP server %q is blocked by the crew network policy", spec.Name)
	}
	if spec.Credential.hasSecret() && u.Scheme != "https" {
		return fmt.Sprintf("refusing to send the credential for MCP server %q over plaintext http: configure an https endpoint", spec.Name)
	}
	return ""
}
