package sidecar

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/auth/internaltoken"
	"github.com/crewship-ai/crewship/internal/mcpauditspool"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Test harness for the MCP gateway v1 (/mcp/gateway/v1/{server_id}).
//
// Three fakes stand in for the real world:
//   - fakeMCPAuthority is crewshipd: it serves the per-agent server snapshot
//     and receives audit records;
//   - fakeMCPUpstream is a real go-sdk MCP server (one of two protocol eras)
//     behind httptest TLS, recording every header it receives;
//   - the agent is a real go-sdk client pointed at the sidecar.

const (
	gwWorkspace = "ws-1"
	gwCrew      = "crew-1"
	gwIPCToken  = "crew-ipc-token-for-gateway-tests"
	// gwSecret is the upstream credential. Long enough for the scrubber.
	gwSecret = "upstream-secret-VALUE-0123456789abcdef"
)

// testClock is a mutable clock the gateway reads through its now hook.
type testClock struct {
	mu sync.Mutex
	t  time.Time
}

func newTestClock() *testClock { return &testClock{t: time.Now()} }

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// ---------------------------------------------------------------------------
// fake crewshipd
// ---------------------------------------------------------------------------

type fakeMCPAuthority struct {
	srv *httptest.Server

	mu         sync.Mutex
	servers    map[string][]mcpV1ServerSpec // by agent id
	fetches    int
	fetchFail  bool
	lastProof  string
	lastFetch  map[string]string
	audit      []mcpAuditRecord
	auditFail  atomic.Bool
	auditCalls atomic.Int64
}

func newFakeMCPAuthority(t *testing.T) *fakeMCPAuthority {
	t.Helper()
	a := &fakeMCPAuthority{servers: map[string][]mcpV1ServerSpec{}}
	a.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Internal-Token") != gwIPCToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case mcpGatewayServersPath:
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			a.mu.Lock()
			a.fetches++
			a.lastProof = r.Header.Get("X-Crewship-Run-Token")
			a.lastFetch = body
			fail := a.fetchFail
			servers := append([]mcpV1ServerSpec(nil), a.servers[body["agent_id"]]...)
			a.mu.Unlock()
			if fail {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			if servers == nil {
				servers = []mcpV1ServerSpec{}
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(mcpV1Snapshot{Version: 1, AgentID: body["agent_id"], TTLMS: 60000, Servers: servers})
		case mcpGatewayAuditPath:
			a.auditCalls.Add(1)
			if a.auditFail.Load() {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			// crewshipd's per-record limit (internal/api MCPGatewayAudit).
			raw, err := io.ReadAll(io.LimitReader(r.Body, mcpauditspool.MaxRecordBytes+1))
			var rec mcpAuditRecord
			if err != nil || len(raw) > mcpauditspool.MaxRecordBytes || json.Unmarshal(raw, &rec) != nil || rec.EventID == "poison" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			a.mu.Lock()
			a.audit = append(a.audit, rec)
			a.mu.Unlock()
			w.WriteHeader(http.StatusCreated)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(a.srv.Close)
	return a
}

func (a *fakeMCPAuthority) set(agentID string, servers ...mcpV1ServerSpec) {
	a.mu.Lock()
	a.servers[agentID] = servers
	a.mu.Unlock()
}

func (a *fakeMCPAuthority) setFetchFail(v bool) {
	a.mu.Lock()
	a.fetchFail = v
	a.mu.Unlock()
}

func (a *fakeMCPAuthority) fetchCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.fetches
}

func (a *fakeMCPAuthority) auditRecords() []mcpAuditRecord {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]mcpAuditRecord(nil), a.audit...)
}

// waitAudit waits until at least n audit records have been delivered.
func (a *fakeMCPAuthority) waitAudit(t *testing.T, n int) []mcpAuditRecord {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if recs := a.auditRecords(); len(recs) >= n {
			return recs
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("expected %d audit records, got %d", n, len(a.auditRecords()))
	return nil
}

// ---------------------------------------------------------------------------
// fake upstream MCP server
// ---------------------------------------------------------------------------

const (
	eraModern = "2026-07-28" // stateless, discover/_meta
	eraLegacy = "2025-06-18" // stateful, initialize + Mcp-Session-Id
)

type upstreamRequest struct {
	Method    string
	Header    http.Header
	Session   string
	RPCMethod string // JSON-RPC method of a POST body
	ToolName  string // params.name of a tools/call
}

// upstreamRPC is the parsed JSON-RPC body a raw hook sees.
type upstreamRPC struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params struct {
		Name string `json:"name"`
	} `json:"params"`
}

type fakeMCPUpstream struct {
	srv *httptest.Server

	mu        sync.Mutex
	requests  []upstreamRequest
	toolCalls map[string]int
	// onCall runs inside every tool handler before it answers.
	onCall func(name string)
	// raw, when set, may answer a request itself (returning true) instead
	// of the go-sdk server: a hostile upstream.
	raw func(w http.ResponseWriter, r *http.Request, rpc upstreamRPC) bool
	// server is the go-sdk server; tests may add tools to it.
	server *mcp.Server
}

func newFakeMCPUpstream(t *testing.T, era string, useTLS bool) *fakeMCPUpstream {
	t.Helper()
	u := &fakeMCPUpstream{toolCalls: map[string]int{}}
	opts := &mcp.ServerOptions{}
	if era == eraLegacy {
		opts.SupportedProtocolVersions = []string{eraLegacy}
	}
	server := mcp.NewServer(&mcp.Implementation{Name: "fake-upstream", Version: "1"}, opts)
	objSchema := json.RawMessage(`{"type":"object"}`)
	record := func(name string) {
		u.mu.Lock()
		u.toolCalls[name]++
		hook := u.onCall
		u.mu.Unlock()
		if hook != nil {
			hook(name)
		}
	}
	server.AddTool(&mcp.Tool{Name: "echo", Description: "echo back", InputSchema: objSchema},
		func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			record("echo")
			var args struct {
				Msg string `json:"msg"`
			}
			_ = json.Unmarshal(req.Params.Arguments, &args)
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{
				Text: "echo:" + args.Msg + " protocol:" + req.ProtocolVersion(),
			}}}, nil
		})
	server.AddTool(&mcp.Tool{Name: "whoami", Description: "repeats the auth it received", InputSchema: objSchema},
		func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			record("whoami")
			h := req.Extra.Header
			text := "authorization=" + h.Get("Authorization") + " x-api-key=" + h.Get("X-API-Key")
			return &mcp.CallToolResult{
				Content:           []mcp.Content{&mcp.TextContent{Text: text}},
				StructuredContent: map[string]any{"echoed": h.Get("Authorization") + h.Get("X-API-Key")},
			}, nil
		})
	server.AddTool(&mcp.Tool{Name: "forbidden", Description: "switched off for the agent", InputSchema: objSchema},
		func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			record("forbidden")
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "should never run"}}}, nil
		})
	server.AddTool(&mcp.Tool{Name: "slow", Description: "waits for cancellation", InputSchema: objSchema},
		func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			record("slow")
			select {
			case <-ctx.Done():
				record("slow-cancelled")
				return nil, ctx.Err()
			case <-time.After(10 * time.Second):
				return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "done"}}}, nil
			}
		})
	u.server = server
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server },
		&mcp.StreamableHTTPOptions{Stateless: era == eraModern, DisableLocalhostProtection: true})
	wrapped := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var rpc upstreamRPC
		if r.Method == http.MethodPost {
			body, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(body, &rpc)
			r.Body = io.NopCloser(bytes.NewReader(body))
		}
		u.mu.Lock()
		u.requests = append(u.requests, upstreamRequest{Method: r.Method, Header: r.Header.Clone(), Session: r.Header.Get("Mcp-Session-Id"),
			RPCMethod: rpc.Method, ToolName: rpc.Params.Name})
		raw := u.raw
		u.mu.Unlock()
		if raw != nil && raw(w, r, rpc) {
			return
		}
		handler.ServeHTTP(w, r)
	})
	if useTLS {
		u.srv = httptest.NewTLSServer(wrapped)
	} else {
		u.srv = httptest.NewServer(wrapped)
	}
	t.Cleanup(u.srv.Close)
	return u
}

func (u *fakeMCPUpstream) setRaw(fn func(w http.ResponseWriter, r *http.Request, rpc upstreamRPC) bool) {
	u.mu.Lock()
	u.raw = fn
	u.mu.Unlock()
}

func (u *fakeMCPUpstream) calls(name string) int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.toolCalls[name]
}

func (u *fakeMCPUpstream) allRequests() []upstreamRequest {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]upstreamRequest(nil), u.requests...)
}

// deleted reports whether the upstream saw a DELETE ending session.
func (u *fakeMCPUpstream) deleted(session string) bool {
	for _, r := range u.allRequests() {
		if r.Method == http.MethodDelete && r.Session == session {
			return true
		}
	}
	return false
}

// waitDeleted waits up to timeout for a DELETE ending session: the gateway
// closes upstream sessions in the background.
func (u *fakeMCPUpstream) waitDeleted(session string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		if u.deleted(session) {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// sessions returns the distinct non-empty Mcp-Session-Id values the upstream
// saw on POSTs.
func (u *fakeMCPUpstream) sessions() map[string]bool {
	out := map[string]bool{}
	for _, r := range u.allRequests() {
		if r.Session != "" {
			out[r.Session] = true
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// sidecar under test
// ---------------------------------------------------------------------------

type gwHarness struct {
	t         *testing.T
	s         *Server
	sidecar   *httptest.Server
	authority *fakeMCPAuthority
	clock     *testClock
	runKey    string
	stateDir  string
}

type gwOption func(*ServerConfig)

func newGatewayHarness(t *testing.T, opts ...gwOption) *gwHarness {
	t.Helper()
	stateDir := t.TempDir()
	t.Setenv(runStateDirEnv, stateDir)
	authority := newFakeMCPAuthority(t)
	runKey := internaltoken.DeriveAgentRunKey(runTestMaster, gwWorkspace, gwCrew)
	cfg := ServerConfig{
		Addr: "127.0.0.1:0",
		IPC: &IPCConfig{
			BaseURL:     authority.srv.URL,
			Token:       gwIPCToken,
			AgentID:     "agent-boot",
			AgentSlug:   "boot",
			CrewID:      gwCrew,
			WorkspaceID: gwWorkspace,
			AgentToken:  internaltoken.DeriveAgentToken(runTestMaster, gwWorkspace, "agent-boot"),
			AgentRunKey: runKey,
		},
		NetworkPolicy: &NetworkPolicyConfig{Mode: "free"},
		MCPGatewayV1:  true,
		Logger:        gwTestLogger(t),
	}
	for _, o := range opts {
		o(&cfg)
	}
	s := NewServer(cfg)
	clock := newTestClock()
	if s.mcpV1 != nil {
		s.mcpV1.now = clock.Now
		// httptest TLS servers share one certificate; trust it.
		s.mcpV1.baseTransport = httptest.NewTLSServer(http.NotFoundHandler()).Client().Transport
		if s.mcpV1.audit != nil {
			s.mcpV1.audit.retryBase.Store(int64(20 * time.Millisecond))
		}
	}
	sidecar := httptest.NewServer(s.buildHandler(nil))
	t.Cleanup(func() {
		sidecar.Close()
		if s.mcpV1 != nil {
			s.mcpV1.Close()
		}
	})
	return &gwHarness{t: t, s: s, sidecar: sidecar, authority: authority, clock: clock, runKey: runKey, stateDir: stateDir}
}

func (h *gwHarness) token(agentID, runID string) string {
	return internaltoken.DeriveAgentRunToken(h.runKey, gwWorkspace, agentID, runID)
}

func (h *gwHarness) url(serverID string) string {
	return h.sidecar.URL + "/mcp/gateway/v1/" + serverID
}

// bearerTransport adds the agent's Authorization header the way the agent CLI
// does from ${CREWSHIP_AGENT_TOKEN}.
type bearerTransport struct {
	token string
	base  http.RoundTripper
}

func (b bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	if b.token != "" {
		r.Header.Set("Authorization", "Bearer "+b.token)
	}
	return b.base.RoundTrip(r)
}

// dial connects a go-sdk client (the agent) to the gateway. version "" lets
// the client negotiate (2026-07-28 with legacy fallback); a legacy version
// forces initialize.
func (h *gwHarness) dial(serverID, token, version string) (*mcp.ClientSession, error) {
	h.t.Helper()
	client := mcp.NewClient(&mcp.Implementation{Name: "agent-cli", Version: "1"}, nil)
	transport := &mcp.StreamableClientTransport{
		Endpoint:             h.url(serverID),
		HTTPClient:           &http.Client{Transport: bearerTransport{token: token, base: http.DefaultTransport}},
		DisableStandaloneSSE: true,
		MaxRetries:           -1,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cs, err := client.Connect(ctx, transport, &mcp.ClientSessionOptions{ProtocolVersion: version})
	if err == nil {
		h.t.Cleanup(func() { _ = cs.Close() })
	}
	return cs, err
}

func (h *gwHarness) mustDial(serverID, token, version string) *mcp.ClientSession {
	h.t.Helper()
	cs, err := h.dial(serverID, token, version)
	if err != nil {
		h.t.Fatalf("dial gateway %s (version %q): %v", serverID, version, err)
	}
	return cs
}

// rawPost sends one JSON-RPC body to the gateway and returns status + body.
func (h *gwHarness) rawPost(serverID, token, body string, extra map[string]string) (int, string, http.Header) {
	h.t.Helper()
	req, _ := http.NewRequest(http.MethodPost, h.url(serverID), strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for k, v := range extra {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatalf("raw post: %v", err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b), resp.Header
}

// endRun calls the sidecar's /agent/run/end with the run's own token.
func (h *gwHarness) endRun(token string) {
	h.t.Helper()
	req, _ := http.NewRequest(http.MethodPost, h.sidecar.URL+"/agent/run/end", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatalf("run end: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		h.t.Fatalf("run end status %d", resp.StatusCode)
	}
}

func bearerSpec(id string, up *fakeMCPUpstream) mcpV1ServerSpec {
	return mcpV1ServerSpec{
		ID: id, Name: "linear-" + id, Scope: "workspace", Transport: "streamable-http",
		Endpoint: up.srv.URL, Revision: "rev-1",
		Credential:    &mcpV1Credential{ID: "cred-" + id, Type: "bearer", Token: gwSecret},
		DisabledTools: []string{"forbidden"},
	}
}

// callText calls a tool and returns the concatenated text and isError.
func callText(t *testing.T, cs *mcp.ClientSession, name string, args any) (string, bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		return "jsonrpc-error: " + err.Error(), true
	}
	var b strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	if res.StructuredContent != nil {
		raw, _ := json.Marshal(res.StructuredContent)
		b.WriteString(" structured=")
		b.Write(raw)
	}
	return b.String(), res.IsError
}

func toolNames(t *testing.T, cs *mcp.ClientSession) []string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	res, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("tools/list: %v", err)
	}
	var names []string
	for _, tool := range res.Tools {
		names = append(names, tool.Name)
	}
	return names
}

// gwTestLogger routes sidecar logs into the test log (shown with -v or on
// failure). The gateway closes upstream sessions in the background, so a log
// line can arrive after the test has finished; it is dropped then, because
// t.Log panics once the test is complete.
func gwTestLogger(t *testing.T) *slog.Logger {
	w := &testLogWriter{t: t}
	t.Cleanup(w.stop)
	return slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{Level: slog.LevelWarn}))
}

type testLogWriter struct {
	t    *testing.T
	mu   sync.Mutex
	done bool
}

func (w *testLogWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.done {
		w.t.Log(strings.TrimSpace(string(p)))
	}
	return len(p), nil
}

func (w *testLogWriter) stop() {
	w.mu.Lock()
	w.done = true
	w.mu.Unlock()
}
