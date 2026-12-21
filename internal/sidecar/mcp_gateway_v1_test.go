package sidecar

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/auth/internaltoken"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const legacyInitBody = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"raw","version":"1"}}}`

// --- caller authentication ---------------------------------------------------

// A request without the run token is 401 and never reaches crewshipd or the
// upstream. The 401 carries no OAuth resource_metadata, so an agent CLI does
// not start OAuth discovery against the sidecar.
func TestMCPGatewayV1_MissingTokenIs401(t *testing.T) {
	h := newGatewayHarness(t)
	up := newFakeMCPUpstream(t, eraModern, true)
	h.authority.set("agent-a", bearerSpec("srv-1", up))

	code, _, hdr := h.rawPost("srv-1", "", legacyInitBody, nil)
	if code != http.StatusUnauthorized {
		t.Fatalf("missing token: status %d, want 401", code)
	}
	if strings.Contains(hdr.Get("WWW-Authenticate"), "resource_metadata") {
		t.Fatalf("401 must not advertise OAuth resource metadata: %q", hdr.Get("WWW-Authenticate"))
	}
	if h.authority.fetchCount() != 0 || len(up.allRequests()) != 0 {
		t.Fatalf("unauthenticated request reached authority (%d) or upstream (%d)", h.authority.fetchCount(), len(up.allRequests()))
	}
}

// Forged tokens, tokens of another crew and per-agent (v1) tokens are 401: the
// gateway keys all state by run, and a v1 token binds no run.
func TestMCPGatewayV1_InvalidOrNonRunTokenIs401(t *testing.T) {
	h := newGatewayHarness(t)
	up := newFakeMCPUpstream(t, eraModern, true)
	h.authority.set("agent-a", bearerSpec("srv-1", up))
	otherCrew := internaltoken.DeriveAgentRunToken(internaltoken.DeriveAgentRunKey(runTestMaster, gwWorkspace, "crew-other"), gwWorkspace, "agent-a", "run-1")
	for name, tok := range map[string]string{
		"forged":     "agtv2.not-a-real-token",
		"other crew": otherCrew,
		"v1 agent":   h.s.ipc.AgentToken,
		"garbage":    "Bearer-ish",
	} {
		t.Run(name, func(t *testing.T) {
			code, _, _ := h.rawPost("srv-1", tok, legacyInitBody, nil)
			if code != http.StatusUnauthorized {
				t.Fatalf("status %d, want 401", code)
			}
		})
	}
	if len(up.allRequests()) != 0 {
		t.Fatal("rejected token reached the upstream")
	}
}

// A run that ended (/agent/run/end) can no longer use the gateway: its token
// is 401 on the next request, including on an already-open session.
func TestMCPGatewayV1_EndedRunTokenIs401(t *testing.T) {
	h := newGatewayHarness(t)
	up := newFakeMCPUpstream(t, eraModern, true)
	h.authority.set("agent-a", bearerSpec("srv-1", up))
	tok := h.token("agent-a", "run-1")
	cs := h.mustDial("srv-1", tok, "")
	if text, isErr := callText(t, cs, "echo", map[string]any{"msg": "hi"}); isErr {
		t.Fatalf("live run call failed: %s", text)
	}
	h.endRun(tok)
	code, _, _ := h.rawPost("srv-1", tok, legacyInitBody, nil)
	if code != http.StatusUnauthorized {
		t.Fatalf("ended run: status %d, want 401", code)
	}
	before := up.calls("echo")
	if _, isErr := callText(t, cs, "echo", map[string]any{"msg": "again"}); !isErr {
		t.Fatal("ended run's open session still called the upstream")
	}
	if up.calls("echo") != before {
		t.Fatal("ended run reached the upstream")
	}
}

// With the flag off the route does not exist.
func TestMCPGatewayV1_FlagOffRouteIsNotFound(t *testing.T) {
	h := newGatewayHarness(t, func(c *ServerConfig) { c.MCPGatewayV1 = false })
	code, _, _ := h.rawPost("srv-1", h.token("agent-a", "run-1"), legacyInitBody, nil)
	if code != http.StatusNotFound {
		t.Fatalf("flag off: status %d, want 404", code)
	}
}

// OAuth discovery probes against the sidecar get a definite 404 so a client
// that saw an error never tries to log in to the sidecar.
func TestMCPGatewayV1_OAuthDiscoveryIs404(t *testing.T) {
	h := newGatewayHarness(t)
	for _, p := range []string{"/.well-known/oauth-protected-resource", "/.well-known/oauth-protected-resource/mcp/gateway/v1/srv-1", "/.well-known/oauth-authorization-server"} {
		resp, err := http.Get(h.sidecar.URL + p)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("%s: status %d, want 404", p, resp.StatusCode)
		}
	}
}

// GET and DELETE are not part of the stateless contract.
func TestMCPGatewayV1_GetAndDeleteAre405(t *testing.T) {
	h := newGatewayHarness(t)
	up := newFakeMCPUpstream(t, eraModern, true)
	h.authority.set("agent-a", bearerSpec("srv-1", up))
	for _, m := range []string{http.MethodGet, http.MethodDelete} {
		req, _ := http.NewRequest(m, h.url("srv-1"), nil)
		req.Header.Set("Authorization", "Bearer "+h.token("agent-a", "run-1"))
		req.Header.Set("Accept", "text/event-stream")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Fatalf("%s: status %d, want 405", m, resp.StatusCode)
		}
	}
}

// --- protocol eras (G-02) -----------------------------------------------------

// Every combination of agent era × upstream era works: a 2026-07-28 client
// (discover/_meta) and a legacy initialize client against a stateless 2026
// upstream and a stateful 2025-06-18 upstream. The upstream reports the
// gateway records the version it negotiated upstream, proving each side
// negotiates separately. Disabled tools are hidden from tools/list.
func TestMCPGatewayV1_NegotiatesBothEras(t *testing.T) {
	for _, upEra := range []string{eraModern, eraLegacy} {
		for _, agentEra := range []string{"", eraLegacy} {
			name := fmt.Sprintf("upstream=%s/agent=%s", upEra, map[string]string{"": "negotiated", eraLegacy: eraLegacy}[agentEra])
			t.Run(name, func(t *testing.T) {
				h := newGatewayHarness(t)
				up := newFakeMCPUpstream(t, upEra, true)
				h.authority.set("agent-a", bearerSpec("srv-1", up))
				cs := h.mustDial("srv-1", h.token("agent-a", "run-1"), agentEra)
				if agentEra == "" {
					if got := cs.InitializeResult().ProtocolVersion; got != eraModern {
						t.Fatalf("agent negotiated %q with the gateway, want %q", got, eraModern)
					}
				}
				names := toolNames(t, cs)
				if !contains(names, "echo") || !contains(names, "whoami") {
					t.Fatalf("tools/list = %v, want upstream tools", names)
				}
				if contains(names, "forbidden") {
					t.Fatalf("disabled tool listed: %v", names)
				}
				text, isErr := callText(t, cs, "echo", map[string]any{"msg": "hello"})
				if isErr || !strings.Contains(text, "echo:hello") {
					t.Fatalf("tools/call = %q (isError=%v)", text, isErr)
				}
				// The result records the version the gateway negotiated with
				// the upstream, independently of the agent's. (The intent is
				// written before the upstream session exists.)
				if recs := h.authority.waitAudit(t, 2); recs[1].Phase != "result" || recs[1].Protocol != upEra {
					t.Fatalf("gateway negotiated %q with the upstream (record %+v), want %s", recs[1].Protocol, recs[1], upEra)
				}
			})
		}
	}
}

// Upstream session state is never shared: two runs of one agent and a second
// agent each get their own legacy upstream session, and a new revision of the
// grant opens a fresh session and closes the old one.
func TestMCPGatewayV1_UpstreamSessionPerRunServerRevision(t *testing.T) {
	h := newGatewayHarness(t)
	up := newFakeMCPUpstream(t, eraLegacy, true)
	h.authority.set("agent-a", bearerSpec("srv-1", up))
	h.authority.set("agent-b", bearerSpec("srv-1", up))

	sessionOf := map[string]string{} // run -> its upstream session
	for _, who := range [][2]string{{"agent-a", "run-1"}, {"agent-a", "run-2"}, {"agent-b", "run-3"}} {
		before := up.sessions()
		cs := h.mustDial("srv-1", h.token(who[0], who[1]), "")
		if text, isErr := callText(t, cs, "echo", map[string]any{"msg": who[1]}); isErr {
			t.Fatalf("%v: %s", who, text)
		}
		for id := range up.sessions() {
			if !before[id] {
				sessionOf[who[1]] = id
			}
		}
	}
	if got := len(up.sessions()); got != 3 || len(sessionOf) != 3 {
		t.Fatalf("upstream sessions = %d (per run %v), want 3 (one per run)", got, sessionOf)
	}

	// Rotate: new revision. The next call opens a new session for run-1 and
	// terminates the old one.
	spec := bearerSpec("srv-1", up)
	spec.Revision = "rev-2"
	h.authority.set("agent-a", spec)
	cs := h.mustDial("srv-1", h.token("agent-a", "run-1"), "")
	if text, isErr := callText(t, cs, "echo", map[string]any{"msg": "after-rotate"}); isErr {
		t.Fatalf("after rotation: %s", text)
	}
	if got := len(up.sessions()); got != 4 {
		t.Fatalf("upstream sessions after rotation = %d, want 4", got)
	}
	// The superseded session is closed in the background, so wait for its
	// DELETE rather than checking a single snapshot of the requests.
	if !up.waitDeleted(sessionOf["run-1"], 5*time.Second) {
		t.Fatalf("old-revision upstream session %q was not terminated", sessionOf["run-1"])
	}
	for _, run := range []string{"run-2", "run-3"} {
		if up.deleted(sessionOf[run]) {
			t.Fatalf("rotation for run-1 terminated the session of %s", run)
		}
	}
}

// Ending a run closes its upstream sessions.
func TestMCPGatewayV1_RunEndClosesUpstreamSession(t *testing.T) {
	h := newGatewayHarness(t)
	up := newFakeMCPUpstream(t, eraLegacy, true)
	h.authority.set("agent-a", bearerSpec("srv-1", up))
	tok := h.token("agent-a", "run-1")
	cs := h.mustDial("srv-1", tok, "")
	if text, isErr := callText(t, cs, "echo", map[string]any{"msg": "x"}); isErr {
		t.Fatal(text)
	}
	h.endRun(tok)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		for _, r := range up.allRequests() {
			if r.Method == http.MethodDelete {
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("run end did not terminate the upstream session")
}

// --- per-call authorization (G-03) ---------------------------------------------

// A disabled tool is refused by the gateway before any egress, as a tool
// error the model can read.
func TestMCPGatewayV1_DisabledToolRefused(t *testing.T) {
	h := newGatewayHarness(t)
	up := newFakeMCPUpstream(t, eraModern, true)
	h.authority.set("agent-a", bearerSpec("srv-1", up))
	cs := h.mustDial("srv-1", h.token("agent-a", "run-1"), "")
	text, isErr := callText(t, cs, "forbidden", nil)
	if !isErr || !strings.Contains(text, "disabled") {
		t.Fatalf("disabled tool: %q (isError=%v)", text, isErr)
	}
	if up.calls("forbidden") != 0 {
		t.Fatal("disabled tool reached the upstream")
	}
}

// Authorization reads the tool name from the JSON-RPC body, never from the
// Mcp-Name header: a request whose header names an allowed tool but whose body
// names a disabled one is refused.
func TestMCPGatewayV1_AuthorizesBodyNotHeader(t *testing.T) {
	h := newGatewayHarness(t)
	up := newFakeMCPUpstream(t, eraModern, true)
	h.authority.set("agent-a", bearerSpec("srv-1", up))
	tok := h.token("agent-a", "run-1")
	for _, version := range []string{eraLegacy, eraModern} {
		body := `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"forbidden","arguments":{},"_meta":{"io.modelcontextprotocol/protocolVersion":"` + version + `","io.modelcontextprotocol/clientCapabilities":{}}}}`
		h.rawPost("srv-1", tok, body, map[string]string{
			"Mcp-Method": "tools/call", "Mcp-Name": "echo", "MCP-Protocol-Version": version,
		})
	}
	if up.calls("forbidden") != 0 || up.calls("echo") != 0 {
		t.Fatalf("header-spoofed call reached the upstream: forbidden=%d echo=%d", up.calls("forbidden"), up.calls("echo"))
	}
}

// A server the agent is not granted is invisible: tools/list is empty and
// tools/call is a tool error, not a 401 (the token is fine) and not an egress.
func TestMCPGatewayV1_UngrantedServerRefused(t *testing.T) {
	h := newGatewayHarness(t)
	up := newFakeMCPUpstream(t, eraModern, true)
	h.authority.set("agent-a", bearerSpec("srv-1", up))
	cs := h.mustDial("srv-other", h.token("agent-a", "run-1"), "")
	if names := toolNames(t, cs); len(names) != 0 {
		t.Fatalf("ungranted server lists tools: %v", names)
	}
	text, isErr := callText(t, cs, "echo", map[string]any{"msg": "x"})
	if !isErr || !strings.Contains(text, "not granted") {
		t.Fatalf("ungranted server call: %q (isError=%v)", text, isErr)
	}
	if len(up.allRequests()) != 0 {
		t.Fatal("ungranted server reached an upstream")
	}
}

// Another agent's grant does not leak: agent-b has no servers, so it cannot
// use agent-a's server even with a valid token of its own.
func TestMCPGatewayV1_GrantIsPerActingAgent(t *testing.T) {
	h := newGatewayHarness(t)
	up := newFakeMCPUpstream(t, eraModern, true)
	h.authority.set("agent-a", bearerSpec("srv-1", up))
	cs := h.mustDial("srv-1", h.token("agent-b", "run-9"), "")
	if _, isErr := callText(t, cs, "echo", map[string]any{"msg": "x"}); !isErr {
		t.Fatal("agent-b used agent-a's server")
	}
	if up.calls("echo") != 0 {
		t.Fatal("agent-b reached the upstream")
	}
	h.authority.mu.Lock()
	gotAgent := h.authority.lastFetch["agent_id"]
	proof := h.authority.lastProof
	h.authority.mu.Unlock()
	if gotAgent != "agent-b" || proof != h.token("agent-b", "run-9") {
		t.Fatalf("snapshot fetched for %q with proof %q, want agent-b with its own run token", gotAgent, proof)
	}
}

// Revoking the grant mid-session: the very next call on the same open session
// is refused and never reaches upstream, with no clock advance (G-03).
func TestMCPGatewayV1_RevokedGrantMidSession(t *testing.T) {
	h := newGatewayHarness(t)
	up := newFakeMCPUpstream(t, eraLegacy, true)
	h.authority.set("agent-a", bearerSpec("srv-1", up))
	cs := h.mustDial("srv-1", h.token("agent-a", "run-1"), eraLegacy)
	if text, isErr := callText(t, cs, "echo", map[string]any{"msg": "before"}); isErr {
		t.Fatal(text)
	}
	h.authority.set("agent-a") // revoke everything
	text, isErr := callText(t, cs, "echo", map[string]any{"msg": "after"})
	if !isErr || !strings.Contains(text, "not granted") {
		t.Fatalf("revoked grant: %q (isError=%v)", text, isErr)
	}
	if up.calls("echo") != 1 {
		t.Fatalf("revoked call reached the upstream (echo calls %d)", up.calls("echo"))
	}
}

// tools/list uses the per-agent snapshot cached for 60 s and refreshed on use;
// tools/call always fetches, exactly once per call, and refreshes the cache.
func TestMCPGatewayV1_SnapshotRefreshEvery60s(t *testing.T) {
	h := newGatewayHarness(t)
	up := newFakeMCPUpstream(t, eraModern, true)
	h.authority.set("agent-a", bearerSpec("srv-1", up))
	cs := h.mustDial("srv-1", h.token("agent-a", "run-1"), "")
	toolNames(t, cs)
	toolNames(t, cs)
	if n := h.authority.fetchCount(); n != 1 {
		t.Fatalf("tools/list fetches within 60 s = %d, want 1", n)
	}
	h.clock.Advance(61 * time.Second)
	toolNames(t, cs)
	if n := h.authority.fetchCount(); n != 2 {
		t.Fatalf("tools/list fetches after 60 s = %d, want 2", n)
	}
	for i := 0; i < 3; i++ {
		if text, isErr := callText(t, cs, "echo", map[string]any{"msg": "x"}); isErr {
			t.Fatal(text)
		}
	}
	if n := h.authority.fetchCount(); n != 5 {
		t.Fatalf("fetches after 3 tools/call = %d, want 5 (one per call)", n)
	}
	// The calls refreshed the cache: a listing right after needs no fetch.
	h.clock.Advance(30 * time.Second)
	toolNames(t, cs)
	if n := h.authority.fetchCount(); n != 5 {
		t.Fatalf("tools/list after a call refetched (fetches %d, want 5)", n)
	}
}

// When crewshipd stops answering, tools/list still serves a snapshot up to 2
// minutes old and lists nothing past that; tools/call is refused at once.
func TestMCPGatewayV1_StaleSnapshotFailsClosedAfter2Min(t *testing.T) {
	h := newGatewayHarness(t)
	up := newFakeMCPUpstream(t, eraModern, true)
	h.authority.set("agent-a", bearerSpec("srv-1", up))
	cs := h.mustDial("srv-1", h.token("agent-a", "run-1"), "")
	if names := toolNames(t, cs); len(names) == 0 {
		t.Fatal("tools/list empty with a live grant")
	}
	h.authority.setFetchFail(true)
	h.clock.Advance(90 * time.Second)
	if names := toolNames(t, cs); len(names) == 0 {
		t.Fatal("tools/list must still serve a snapshot 90 s old")
	}
	h.clock.Advance(60 * time.Second) // 150 s
	if names := toolNames(t, cs); len(names) != 0 {
		t.Fatalf("stale snapshot still lists tools: %v", names)
	}
	text, isErr := callText(t, cs, "echo", map[string]any{"msg": "x"})
	if !isErr || !strings.Contains(text, "authorization") {
		t.Fatalf("call with crewshipd down: %q (isError=%v), want fail-closed", text, isErr)
	}
	if up.calls("echo") != 0 {
		t.Fatalf("call reached the upstream with crewshipd down (echo calls %d)", up.calls("echo"))
	}
}

// A lease that expired is refused even inside the snapshot's lifetime.
func TestMCPGatewayV1_ExpiredLeaseRefused(t *testing.T) {
	h := newGatewayHarness(t)
	up := newFakeMCPUpstream(t, eraModern, true)
	spec := bearerSpec("srv-1", up)
	spec.LeaseExpiresAt = h.clock.Now().Add(30 * time.Second).UTC().Format(time.RFC3339)
	h.authority.set("agent-a", spec)
	cs := h.mustDial("srv-1", h.token("agent-a", "run-1"), "")
	if text, isErr := callText(t, cs, "echo", map[string]any{"msg": "1"}); isErr {
		t.Fatal(text)
	}
	h.clock.Advance(31 * time.Second)
	text, isErr := callText(t, cs, "echo", map[string]any{"msg": "2"})
	if !isErr || !strings.Contains(text, "lease") {
		t.Fatalf("expired lease: %q (isError=%v)", text, isErr)
	}
	if up.calls("echo") != 1 {
		t.Fatal("expired lease reached the upstream")
	}
}

// --- credential handling (G-05, TLS, redirects, scrubbing) -------------------

// The run token never goes upstream; the upstream sees exactly the injected
// credential.
func TestMCPGatewayV1_NeverForwardsRunToken(t *testing.T) {
	for _, era := range []string{eraModern, eraLegacy} {
		t.Run(era, func(t *testing.T) {
			h := newGatewayHarness(t)
			up := newFakeMCPUpstream(t, era, true)
			h.authority.set("agent-a", bearerSpec("srv-1", up))
			cs := h.mustDial("srv-1", h.token("agent-a", "run-1"), "")
			toolNames(t, cs)
			callText(t, cs, "echo", map[string]any{"msg": "x"})
			reqs := up.allRequests()
			if len(reqs) == 0 {
				t.Fatal("upstream saw nothing")
			}
			for _, r := range reqs {
				for k, vs := range r.Header {
					for _, v := range vs {
						if strings.Contains(v, internaltoken.AgentRunPrefix+".") {
							t.Fatalf("run token forwarded upstream in %s", k)
						}
					}
				}
				if r.Method == http.MethodPost && r.Header.Get("Authorization") != "Bearer "+gwSecret {
					t.Fatalf("upstream Authorization = %q, want the injected credential", r.Header.Get("Authorization"))
				}
			}
		})
	}
}

// api_key and basic credentials are injected in their own header shapes.
func TestMCPGatewayV1_InjectsAPIKeyAndBasic(t *testing.T) {
	for _, tc := range []struct {
		typ, header string
		check       func(http.Header) bool
	}{
		{"api_key", "X-Custom-Key", func(h http.Header) bool { return h.Get("X-Custom-Key") == gwSecret }},
		{"api_key", "", func(h http.Header) bool { return h.Get("X-API-Key") == gwSecret }},
		{"basic", "", func(h http.Header) bool { return strings.HasPrefix(h.Get("Authorization"), "Basic ") }},
	} {
		t.Run(tc.typ+tc.header, func(t *testing.T) {
			h := newGatewayHarness(t)
			up := newFakeMCPUpstream(t, eraModern, true)
			spec := bearerSpec("srv-1", up)
			spec.Credential = &mcpV1Credential{ID: "cred-1", Type: tc.typ, Header: tc.header, Token: gwSecret}
			h.authority.set("agent-a", spec)
			cs := h.mustDial("srv-1", h.token("agent-a", "run-1"), "")
			if text, isErr := callText(t, cs, "echo", map[string]any{"msg": "x"}); isErr {
				t.Fatal(text)
			}
			for _, r := range up.allRequests() {
				if r.Method == http.MethodPost && !tc.check(r.Header) {
					t.Fatalf("credential not injected as %s: %v", tc.typ, r.Header)
				}
			}
		})
	}
}

// A credential is never sent over plaintext http: the call is refused and the
// http upstream receives nothing.
func TestMCPGatewayV1_PlainHTTPUpstreamWithCredentialRefused(t *testing.T) {
	h := newGatewayHarness(t)
	up := newFakeMCPUpstream(t, eraModern, false)
	h.authority.set("agent-a", bearerSpec("srv-1", up))
	cs := h.mustDial("srv-1", h.token("agent-a", "run-1"), "")
	text, isErr := callText(t, cs, "echo", map[string]any{"msg": "x"})
	if !isErr || !strings.Contains(text, "plaintext") {
		t.Fatalf("http upstream with credential: %q (isError=%v)", text, isErr)
	}
	if n := len(up.allRequests()); n != 0 {
		t.Fatalf("plaintext upstream received %d requests", n)
	}
}

// An http upstream without a credential carries no secret and is allowed.
func TestMCPGatewayV1_PlainHTTPUpstreamWithoutCredentialAllowed(t *testing.T) {
	h := newGatewayHarness(t)
	up := newFakeMCPUpstream(t, eraModern, false)
	spec := bearerSpec("srv-1", up)
	spec.Credential = nil
	h.authority.set("agent-a", spec)
	cs := h.mustDial("srv-1", h.token("agent-a", "run-1"), "")
	if text, isErr := callText(t, cs, "echo", map[string]any{"msg": "x"}); isErr {
		t.Fatalf("credential-less http upstream refused: %s", text)
	}
}

// A credentialed upstream that redirects to a different host never hands the
// credential (Authorization or X-API-Key) to that host.
func TestMCPGatewayV1_CrossHostRedirectStripsCredential(t *testing.T) {
	for _, cred := range []*mcpV1Credential{
		{ID: "cred-k", Type: "api_key", Header: "X-API-Key", Token: gwSecret},
		{ID: "cred-b", Type: "bearer", Token: gwSecret},
	} {
		t.Run(cred.Type, func(t *testing.T) {
			// The test hosts are loopback, so the crew must opt into private
			// endpoints for the redirect hop to be followed at all.
			h := newGatewayHarness(t, func(c *ServerConfig) {
				c.NetworkPolicy = &NetworkPolicyConfig{Mode: "free", AllowPrivateEndpoints: true}
			})
			var (
				seenMu sync.Mutex
				seen   []http.Header
			)
			other := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				seenMu.Lock()
				seen = append(seen, r.Header.Clone())
				seenMu.Unlock()
				w.WriteHeader(http.StatusBadGateway)
			}))
			defer other.Close()
			redirector := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, other.URL+"/mcp", http.StatusTemporaryRedirect)
			}))
			defer redirector.Close()
			h.authority.set("agent-a", mcpV1ServerSpec{
				ID: "srv-1", Name: "redirecting", Transport: "streamable-http",
				Endpoint: redirector.URL, Revision: "r1", Credential: cred,
			})
			cs := h.mustDial("srv-1", h.token("agent-a", "run-1"), "")
			if _, isErr := callText(t, cs, "echo", map[string]any{"msg": "x"}); !isErr {
				t.Fatal("redirected call unexpectedly succeeded")
			}
			seenMu.Lock()
			defer seenMu.Unlock()
			if len(seen) == 0 {
				t.Fatal("redirect was not followed; the test proves nothing")
			}
			for _, hdr := range seen {
				for k, vs := range hdr {
					for _, v := range vs {
						if strings.Contains(v, gwSecret) {
							t.Fatalf("credential leaked to redirect target in %s", k)
						}
					}
				}
			}
		})
	}
}

// An upstream that echoes the credential in a tool result has it scrubbed
// before the model sees it, in text and in structured content.
func TestMCPGatewayV1_ScrubsCredentialFromResult(t *testing.T) {
	h := newGatewayHarness(t)
	up := newFakeMCPUpstream(t, eraModern, true)
	h.authority.set("agent-a", bearerSpec("srv-1", up))
	cs := h.mustDial("srv-1", h.token("agent-a", "run-1"), "")
	text, isErr := callText(t, cs, "whoami", nil)
	if isErr {
		t.Fatal(text)
	}
	if strings.Contains(text, gwSecret) {
		t.Fatalf("credential reached the model: %q", text)
	}
	if !strings.Contains(text, "REDACTED") || !strings.Contains(text, "structured=") {
		t.Fatalf("result not scrubbed in place: %q", text)
	}
}

// The crew network policy still applies: a restricted crew cannot reach a
// host outside its allowlist through the gateway.
func TestMCPGatewayV1_EgressPolicyEnforced(t *testing.T) {
	h := newGatewayHarness(t, func(c *ServerConfig) {
		c.NetworkPolicy = &NetworkPolicyConfig{Mode: "restricted", AllowedDomains: []string{"api.example.com"}}
	})
	up := newFakeMCPUpstream(t, eraModern, true)
	h.authority.set("agent-a", bearerSpec("srv-1", up))
	cs := h.mustDial("srv-1", h.token("agent-a", "run-1"), "")
	text, isErr := callText(t, cs, "echo", map[string]any{"msg": "x"})
	if !isErr || !strings.Contains(text, "network policy") {
		t.Fatalf("non-allowlisted upstream: %q (isError=%v)", text, isErr)
	}
	if len(up.allRequests()) != 0 {
		t.Fatal("non-allowlisted upstream was contacted")
	}
}

// Cancelling the agent's request cancels the upstream call.
func TestMCPGatewayV1_CancelPropagatesUpstream(t *testing.T) {
	h := newGatewayHarness(t)
	up := newFakeMCPUpstream(t, eraLegacy, true)
	h.authority.set("agent-a", bearerSpec("srv-1", up))
	cs := h.mustDial("srv-1", h.token("agent-a", "run-1"), "")
	started := make(chan struct{}, 1)
	up.mu.Lock()
	up.onCall = func(name string) {
		if name == "slow" {
			started <- struct{}{}
		}
	}
	up.mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "slow", Arguments: map[string]any{}})
		done <- err
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("slow tool never started upstream")
	}
	cancel()
	<-done
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if up.calls("slow-cancelled") == 1 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("upstream call was not cancelled")
}

// The server id is one escaped path segment (the orchestrator writes
// url.PathEscape(id)); an escaped slash cannot address another path.
func TestMCPGatewayV1_ServerIDIsOneEscapedSegment(t *testing.T) {
	h := newGatewayHarness(t)
	up := newFakeMCPUpstream(t, eraModern, true)
	h.authority.set("agent-a", bearerSpec("srv-1", up))
	code, _, _ := h.rawPost("srv-1%2F..%2Fother", h.token("agent-a", "run-1"), legacyInitBody, nil)
	if code != http.StatusNotFound {
		t.Fatalf("escaped slash in server id: status %d, want 404", code)
	}
	if text, isErr := callText(t, h.mustDial("srv%2D1", h.token("agent-a", "run-1"), ""), "echo", map[string]any{"msg": "x"}); isErr {
		t.Fatalf("escaped server id not unescaped: %s", text)
	}
}
