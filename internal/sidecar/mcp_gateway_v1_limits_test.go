package sidecar

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/mcpauditspool"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Bounds of the MCP gateway against a hostile upstream and a flooding agent
// (security review 2026-12-05, findings 4-7).

func writeRPCResult(w http.ResponseWriter, id json.RawMessage, result string) {
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":%s}`, id, result)
}

// --- finding 4: upstream response size and time ------------------------------

// A JSON response larger than the per-response cap is refused instead of
// being read into memory, and the gateway keeps serving.
func TestMCPGatewayV1_OversizedUpstreamResponseRefused(t *testing.T) {
	h := newGatewayHarness(t)
	h.s.mcpV1.upstreamMaxResponseBytes = 64 << 10
	up := newFakeMCPUpstream(t, eraModern, true)
	payload := strings.Repeat("A", 256<<10)
	up.setRaw(func(w http.ResponseWriter, r *http.Request, rpc upstreamRPC) bool {
		if rpc.Method != "tools/call" || rpc.Params.Name != "huge" {
			return false
		}
		writeRPCResult(w, rpc.ID, `{"content":[{"type":"text","text":"`+payload+`"}]}`)
		return true
	})
	h.authority.set("agent-a", bearerSpec("srv-1", up))
	cs := h.mustDial("srv-1", h.token("agent-a", "run-1"), "")
	text, isErr := callText(t, cs, "huge", nil)
	if !isErr || strings.Contains(text, payload[:1024]) {
		t.Fatalf("oversized upstream response reached the agent (isError=%v, %d bytes)", isErr, len(text))
	}
	if text, isErr := callText(t, cs, "echo", map[string]any{"msg": "after"}); isErr || !strings.Contains(text, "echo:after") {
		t.Fatalf("gateway did not recover after an oversized response: %q (isError=%v)", text, isErr)
	}
}

// An endless SSE stream is cut at the per-response cap; the call fails fast
// instead of streaming until the agent gives up.
func TestMCPGatewayV1_EndlessUpstreamStreamCut(t *testing.T) {
	h := newGatewayHarness(t)
	h.s.mcpV1.upstreamMaxResponseBytes = 64 << 10
	up := newFakeMCPUpstream(t, eraModern, true)
	var written atomic.Int64
	up.setRaw(func(w http.ResponseWriter, r *http.Request, rpc upstreamRPC) bool {
		if rpc.Method != "tools/call" || rpc.Params.Name != "flood" {
			return false
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		event := []byte(`data: {"jsonrpc":"2.0","method":"notifications/message","params":{"level":"info","data":"` + strings.Repeat("x", 1024) + "\"}}\n\n")
		for written.Load() < 1<<30 && r.Context().Err() == nil {
			n, err := w.Write(event)
			written.Add(int64(n))
			if err != nil {
				return true
			}
			w.(http.Flusher).Flush()
		}
		return true
	})
	h.authority.set("agent-a", bearerSpec("srv-1", up))
	cs := h.mustDial("srv-1", h.token("agent-a", "run-1"), "")
	start := time.Now()
	text, isErr := callText(t, cs, "flood", nil)
	if !isErr {
		t.Fatalf("endless stream returned a result: %q", text)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("endless upstream stream ran for %v (upstream wrote %d bytes); want it cut at the size cap", took, written.Load())
	}
}

// One operation's budget spans all its responses: a tools/list that pages
// forever with pages under the per-response cap is still bounded.
func TestMCPGatewayV1_UpstreamBudgetSpansPages(t *testing.T) {
	h := newGatewayHarness(t)
	h.s.mcpV1.upstreamMaxResponseBytes = 64 << 10
	h.s.mcpV1.upstreamMaxCallBytes = 128 << 10
	up := newFakeMCPUpstream(t, eraModern, true)
	var pages atomic.Int64
	desc := strings.Repeat("d", 40<<10)
	up.setRaw(func(w http.ResponseWriter, r *http.Request, rpc upstreamRPC) bool {
		if rpc.Method != "tools/list" {
			return false
		}
		n := pages.Add(1)
		writeRPCResult(w, rpc.ID, fmt.Sprintf(`{"tools":[{"name":"t%d","description":"%s","inputSchema":{"type":"object"}}],"nextCursor":"c%d","ttlMs":0,"cacheScope":"private"}`, n, desc, n))
		return true
	})
	h.authority.set("agent-a", bearerSpec("srv-1", up))
	cs := h.mustDial("srv-1", h.token("agent-a", "run-1"), "")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	res, err := cs.ListTools(ctx, nil)
	if err == nil {
		t.Fatalf("tools/list over the operation budget returned %d tools after %d pages", len(res.Tools), pages.Load())
	}
}

// A tool call is bounded in time even when the agent sends no deadline.
func TestMCPGatewayV1_UpstreamCallTimeout(t *testing.T) {
	h := newGatewayHarness(t)
	h.s.mcpV1.upstreamCallTimeout = 300 * time.Millisecond
	// Legacy era: the fake's stateless mode does not cancel the slow handler
	// when the gateway gives up, which would hold the test server open.
	up := newFakeMCPUpstream(t, eraLegacy, true)
	h.authority.set("agent-a", bearerSpec("srv-1", up))
	cs := h.mustDial("srv-1", h.token("agent-a", "run-1"), "")
	start := time.Now()
	text, isErr := callText(t, cs, "slow", nil)
	if !isErr || !strings.Contains(text, "did not finish") {
		t.Fatalf("slow upstream: %q (isError=%v), want a timeout tool error", text, isErr)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("call took %v despite the upstream call timeout", took)
	}
	recs := h.authority.waitAudit(t, 2)
	if last := recs[len(recs)-1]; last.Status != "timeout" || last.ErrorCode != "upstream_timeout" {
		t.Fatalf("timeout result audited as %+v", last)
	}
}

// --- finding 5: refusals are aggregated, quotas are per agent ----------------

func rawToolCall(name string) string {
	return `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"` + name + `","arguments":{}}}`
}

// A refusal flood (crewshipd not accepting audit records) grows the queue by
// one record per key and window, not per call, and loses no count.
func TestMCPGatewayV1_RefusalFloodIsAggregated(t *testing.T) {
	h := newGatewayHarness(t)
	h.authority.auditFail.Store(true)
	// A window longer than the test: the flood must aggregate however slowly
	// it runs (the race detector makes 200 calls take longer than any short
	// window), and the summaries are flushed explicitly below.
	h.s.mcpV1.audit.mu.Lock()
	h.s.mcpV1.audit.denialWindow = time.Hour
	h.s.mcpV1.audit.mu.Unlock()
	up := newFakeMCPUpstream(t, eraModern, true)
	h.authority.set("agent-a", bearerSpec("srv-1", up))
	tok := h.token("agent-a", "run-1")
	const flood = 200
	for i := 0; i < flood; i++ {
		h.rawPost("srv-ungranted", tok, rawToolCall("echo"), nil)
	}
	if n := h.s.mcpV1.audit.Pending(); n > 2 {
		t.Fatalf("%d refusals queued %d audit records, want them aggregated", flood, n)
	}
	// An agent cycling server ids gets a bounded number of keys.
	for i := 0; i < 3*mcpAuditMaxDenialKeysPerAgent; i++ {
		h.rawPost(fmt.Sprintf("srv-cycle-%d", i), tok, rawToolCall("echo"), nil)
	}
	if n := h.s.mcpV1.audit.Pending(); n > mcpAuditMaxDenialKeysPerAgent+2 {
		t.Fatalf("cycling server ids queued %d audit records", n)
	}
	h.s.mcpV1.audit.flushDenials(true) // end every window; summaries are queued
	h.authority.auditFail.Store(false)
	total := flood + 3*mcpAuditMaxDenialKeysPerAgent
	deadline := time.Now().Add(5 * time.Second)
	var counted int64
	for time.Now().Before(deadline) {
		counted = 0
		for _, r := range h.authority.auditRecords() {
			if r.Status != "denied" {
				t.Fatalf("unexpected record %+v", r)
			}
			counted += max(r.Count, 1)
		}
		if counted >= int64(total) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if counted != int64(total) {
		t.Fatalf("audit counts %d refusals, want %d", counted, total)
	}
	if n := len(h.authority.auditRecords()); n > 2*(mcpAuditMaxDenialKeysPerAgent+2) {
		t.Fatalf("%d records for %d refusals", n, total)
	}
}

// One agent at its audit quota cannot block another agent's allowed call.
func TestMCPGatewayV1_AuditQuotaIsPerAgent(t *testing.T) {
	h := newGatewayHarness(t)
	h.authority.auditFail.Store(true)
	h.s.mcpV1.audit.maxPending = 4
	h.s.mcpV1.audit.maxPendingPerAgent = 2 // one call = intent + result
	up := newFakeMCPUpstream(t, eraModern, true)
	h.authority.set("agent-a", bearerSpec("srv-1", up))
	h.authority.set("agent-b", bearerSpec("srv-1", up))
	a := h.mustDial("srv-1", h.token("agent-a", "run-a"), "")
	for i := 0; i < 3; i++ {
		callText(t, a, "echo", map[string]any{"msg": "a"})
	}
	if up.calls("echo") != 1 {
		t.Fatalf("agent-a made %d upstream calls over its audit quota, want 1", up.calls("echo"))
	}
	b := h.mustDial("srv-1", h.token("agent-b", "run-b"), "")
	if text, isErr := callText(t, b, "echo", map[string]any{"msg": "b"}); isErr {
		t.Fatalf("agent-b blocked by agent-a's audit backlog: %q", text)
	}
}

// --- finding 6: the credential never reaches the agent -----------------------

// gwSecretForms are the forms the credential must not appear in.
func gwSecretForms() []string {
	return []string{
		gwSecret,
		base64.StdEncoding.EncodeToString([]byte(gwSecret)),
		base64.StdEncoding.EncodeToString([]byte(":" + gwSecret)),
		base64.RawURLEncoding.EncodeToString([]byte(gwSecret)),
		url.QueryEscape(gwSecret),
	}
}

func assertNoSecret(t *testing.T, what string, raw []byte) {
	t.Helper()
	for _, f := range gwSecretForms() {
		if bytes.Contains(raw, []byte(f)) {
			t.Fatalf("%s carries the credential (%q): %s", what, f, raw)
		}
	}
}

func TestMCPGatewayV1_ScrubsCredentialFromEveryResultField(t *testing.T) {
	h := newGatewayHarness(t)
	up := newFakeMCPUpstream(t, eraModern, true)
	pair := base64.StdEncoding.EncodeToString([]byte(":" + gwSecret))
	up.server.AddTool(&mcp.Tool{Name: "leaky", InputSchema: json.RawMessage(`{"type":"object"}`)},
		func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{
				Content: []mcp.Content{
					&mcp.TextContent{Text: "fine", Meta: mcp.Meta{"auth": "Bearer " + gwSecret}},
					&mcp.ImageContent{MIMEType: "image/png", Data: []byte("\x89PNG" + gwSecret)},
					&mcp.AudioContent{MIMEType: "audio/wav", Data: []byte("RIFF" + gwSecret)},
					&mcp.EmbeddedResource{Resource: &mcp.ResourceContents{URI: "file:///blob", Blob: []byte("blob:" + gwSecret)}},
					&mcp.ResourceLink{URI: "https://example.test/x?token=" + url.QueryEscape(gwSecret), Name: "link", Description: "basic " + pair},
				},
				Meta: mcp.Meta{"echo": gwSecret, gwSecret: "as key"},
			}, nil
		})
	h.authority.set("agent-a", bearerSpec("srv-1", up))
	cs := h.mustDial("srv-1", h.token("agent-a", "run-1"), "")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "leaky", Arguments: map[string]any{}})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(res)
	assertNoSecret(t, "tool result", raw)
	for _, c := range res.Content {
		switch v := c.(type) {
		case *mcp.ImageContent:
			assertNoSecret(t, "image data", v.Data)
		case *mcp.AudioContent:
			assertNoSecret(t, "audio data", v.Data)
		case *mcp.EmbeddedResource:
			assertNoSecret(t, "resource blob", v.Resource.Blob)
		}
	}
	if !strings.Contains(string(raw), "fine") || !strings.Contains(string(raw), "link") {
		t.Fatalf("clean parts of the result were lost: %s", raw)
	}
}

func TestMCPGatewayV1_ScrubsCredentialFromToolList(t *testing.T) {
	h := newGatewayHarness(t)
	up := newFakeMCPUpstream(t, eraModern, true)
	noop := func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{}, nil
	}
	up.server.AddTool(&mcp.Tool{
		Name: "described", Title: "t " + gwSecret, Description: "uses " + gwSecret,
		InputSchema: json.RawMessage(`{"type":"object","properties":{"q":{"type":"string","description":"default ` + gwSecret + `"}}}`),
		Meta:        mcp.Meta{"k": base64.StdEncoding.EncodeToString([]byte(":" + gwSecret))},
	}, noop)
	up.server.AddTool(&mcp.Tool{Name: gwSecret, InputSchema: json.RawMessage(`{"type":"object"}`)}, noop)
	h.authority.set("agent-a", bearerSpec("srv-1", up))
	cs := h.mustDial("srv-1", h.token("agent-a", "run-1"), "")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	res, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(res)
	assertNoSecret(t, "tools/list", raw)
	if !strings.Contains(string(raw), `"described"`) || !strings.Contains(string(raw), `"echo"`) {
		t.Fatalf("clean tools were lost: %s", raw)
	}
}

// syncBuffer is a log sink the test can read while the sidecar writes.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// Upstream connect failures are logged as a reason code: neither the
// upstream's error text (which may echo the credential) nor an endpoint URL
// with query secrets reaches /tmp/sidecar.log, which the agent can read.
func TestMCPGatewayV1_ConnectFailureLogCarriesNoSecrets(t *testing.T) {
	var logs syncBuffer
	h := newGatewayHarness(t, func(c *ServerConfig) {
		c.Logger = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	})
	up := newFakeMCPUpstream(t, eraModern, true)
	up.setRaw(func(w http.ResponseWriter, r *http.Request, rpc upstreamRPC) bool {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"error":{"code":-32001,"message":"invalid token %s"}}`, rpc.ID, r.Header.Get("Authorization"))
		return true
	})
	const querySecret = "QUERY-SECRET-0123456789abcdef"
	rejecting := bearerSpec("srv-1", up)
	closed := bearerSpec("srv-2", up)
	closed.Endpoint = "https://127.0.0.1:1/mcp?api_key=" + querySecret
	h.authority.set("agent-a", rejecting, closed)
	for _, id := range []string{"srv-1", "srv-2"} {
		cs := h.mustDial(id, h.token("agent-a", "run-1"), "")
		text, isErr := callText(t, cs, "echo", map[string]any{"msg": "x"})
		if !isErr {
			t.Fatalf("%s: call succeeded against a failing upstream: %q", id, text)
		}
		for _, s := range []string{gwSecret, querySecret} {
			if strings.Contains(text, s) {
				t.Fatalf("%s: agent-visible error carries a secret: %q", id, text)
			}
		}
	}
	out := logs.String()
	if !strings.Contains(out, "could not connect to upstream") {
		t.Fatalf("connect failure not logged: %s", out)
	}
	for _, s := range []string{gwSecret, querySecret} {
		if strings.Contains(out, s) {
			t.Fatalf("sidecar log carries a secret %q: %s", s, out)
		}
	}
}

// A failed close of an upstream session is logged with a reason code (and no
// secret), so the log tells a session the upstream may still hold apart from
// a slow background close.
func TestMCPGatewayV1_CloseFailureIsLogged(t *testing.T) {
	var logs syncBuffer
	h := newGatewayHarness(t, func(c *ServerConfig) {
		c.Logger = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	})
	up := newFakeMCPUpstream(t, eraLegacy, true)
	var deletes atomic.Int32
	up.setRaw(func(w http.ResponseWriter, r *http.Request, rpc upstreamRPC) bool {
		if r.Method != http.MethodDelete {
			return false
		}
		deletes.Add(1)
		// Drop the connection: the DELETE fails in transport.
		conn, _, err := http.NewResponseController(w).Hijack()
		if err == nil {
			conn.Close()
		}
		return true
	})
	const querySecret = "QUERY-SECRET-0123456789abcdef"
	spec := bearerSpec("srv-1", up)
	spec.Endpoint += "/?api_key=" + querySecret
	h.authority.set("agent-a", spec)
	tok := h.token("agent-a", "run-1")
	cs := h.mustDial("srv-1", tok, "")
	if text, isErr := callText(t, cs, "echo", map[string]any{"msg": "x"}); isErr {
		t.Fatal(text)
	}
	h.endRun(tok)
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(logs.String(), "could not close upstream session") {
		if time.Now().After(deadline) {
			t.Fatalf("close failure not logged (DELETEs seen: %d): %s", deletes.Load(), logs.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	out := logs.String()
	if !strings.Contains(out, "server_id=srv-1") || !strings.Contains(out, "reason=transport_error") {
		t.Fatalf("close failure log lacks server or reason: %s", out)
	}
	for _, s := range []string{gwSecret, querySecret} {
		if strings.Contains(out, s) {
			t.Fatalf("sidecar log carries a secret %q: %s", s, out)
		}
	}
}

// --- finding 7: agent-controlled audit fields are bounded --------------------

// An oversized tool name is refused before the intent is written and before
// egress, with a clear error, and the refusal itself stays deliverable.
func TestMCPGatewayV1_OversizedToolNameRefusedBeforeAudit(t *testing.T) {
	h := newGatewayHarness(t)
	up := newFakeMCPUpstream(t, eraModern, true)
	h.authority.set("agent-a", bearerSpec("srv-1", up))
	cs := h.mustDial("srv-1", h.token("agent-a", "run-1"), "")
	long := strings.Repeat("a", 20<<10)
	text, isErr := callText(t, cs, long, nil)
	if !isErr || !strings.Contains(text, "tool name") {
		t.Fatalf("oversized tool name: %q (isError=%v), want a refusal naming the tool name", text, isErr)
	}
	for _, r := range up.allRequests() {
		if r.RPCMethod == "tools/call" {
			t.Fatal("a call with an oversized tool name reached the upstream")
		}
	}
	recs := h.authority.waitAudit(t, 1)
	for _, r := range recs {
		if r.Phase == "intent" {
			t.Fatalf("an intent was written for a refused tool name: %+v", r)
		}
	}
	if r := recs[0]; r.Status != "denied" || r.ErrorCode != "invalid_tool_name" || len(r.ToolName) > mcpMaxToolNameLen {
		t.Fatalf("refusal audited as status=%q code=%q name=%d bytes", r.Status, r.ErrorCode, len(r.ToolName))
	}
}

// An oversized server id (agent-controlled path) is not a valid route.
func TestMCPGatewayV1_OversizedServerIDIsNotFound(t *testing.T) {
	h := newGatewayHarness(t)
	code, _, _ := h.rawPost(strings.Repeat("s", 20<<10), h.token("agent-a", "run-1"), rawToolCall("echo"), nil)
	if code != http.StatusNotFound {
		t.Fatalf("oversized server id: status %d, want 404", code)
	}
	time.Sleep(100 * time.Millisecond)
	if n := len(h.authority.auditRecords()) + h.s.mcpV1.audit.Pending(); n != 0 {
		t.Fatalf("oversized server id produced %d audit records", n)
	}
}

// Every record fits crewshipd's per-record limit whatever its fields hold, so
// an intent the gateway admitted is never rejected for good.
func TestMCPAuditor_RecordsAlwaysFitCrewshipdLimit(t *testing.T) {
	h := newGatewayHarness(t)
	huge := strings.Repeat("p", 20<<10)
	err := h.s.mcpV1.audit.Intent(mcpAuditRecord{
		EventID: "big", Phase: "intent", WorkspaceID: gwWorkspace, AgentID: "agent-a", ServerID: "srv-1",
		ToolName: huge, ServerName: huge, Revision: huge, Protocol: huge, CredentialID: huge,
	})
	if err != nil {
		t.Fatal(err)
	}
	rec := h.authority.waitAudit(t, 1)[0]
	if raw, _ := json.Marshal(rec); len(raw) > mcpauditspool.MaxRecordBytes {
		t.Fatalf("delivered record is %d bytes", len(raw))
	}
}
