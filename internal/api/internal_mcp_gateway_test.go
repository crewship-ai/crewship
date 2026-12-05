package api

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/auth/internaltoken"
	"github.com/crewship-ai/crewship/internal/encryption"
)

// Tests for the crewshipd side of the sidecar MCP gateway v1:
// POST /api/v1/internal/mcp-gateway/servers and /audit.

const mcpGwSecret = "mcp-upstream-secret-0123456789abcdef"

type mcpGwFixture struct {
	h                      *InternalHandler
	db                     *sql.DB
	ws, crew, agent, other string
	user, run, otherRun    string
}

func newMCPGwFixture(t *testing.T) mcpGwFixture {
	t.Helper()
	h, db, userID, wsID := covICRig(t)
	f := mcpGwFixture{h: h, db: db, ws: wsID, crew: "crew-gw", agent: "agent-gw", other: "agent-other", user: userID, run: "run-gw", otherRun: "run-other"}
	mustExec(t, db, `INSERT INTO crews (id, workspace_id, name, slug) VALUES (?, ?, 'GW', 'gw')`, f.crew, wsID)
	mustExec(t, db, `INSERT INTO agents (id, workspace_id, crew_id, name, slug) VALUES (?, ?, ?, 'Agent', 'agent-gw')`, f.agent, wsID, f.crew)
	mustExec(t, db, `INSERT INTO agents (id, workspace_id, crew_id, name, slug) VALUES (?, ?, ?, 'Other', 'agent-other')`, f.other, wsID, f.crew)
	f.liveRun(t, f.run, f.agent)
	f.liveRun(t, f.otherRun, f.other)
	return f
}

func (f mcpGwFixture) liveRun(t *testing.T, run, agent string) {
	t.Helper()
	mustExec(t, f.db, `INSERT INTO work_items (id, workspace_id, source, agent_id, crew_id, state, generation, eligible_at, created_at, updated_at)
		VALUES (?, ?, 'manual', ?, ?, 'running', 1, datetime('now'), datetime('now'), datetime('now'))`, "wi-"+run, f.ws, agent, f.crew)
	mustExec(t, f.db, `INSERT INTO work_attempts (run_id, work_id, attempt, generation, lease_owner, lease_expires_at, heartbeat_at, started_at)
		VALUES (?, ?, 1, 1, 'test', '2126-01-01T00:00:00Z', datetime('now'), datetime('now'))`, run, "wi-"+run)
}

func (f mcpGwFixture) proof(agent, run string) string {
	return internaltoken.DeriveAgentRunToken(internaltoken.DeriveAgentRunKey("test-token", f.ws, f.crew), f.ws, agent, run)
}

func (f mcpGwFixture) server(t *testing.T, id, transport, endpoint, access string) {
	t.Helper()
	mustExec(t, f.db, `INSERT INTO workspace_mcp_servers (id, workspace_id, name, display_name, transport, endpoint, enabled, default_access)
		VALUES (?, ?, ?, ?, ?, ?, 1, ?)`, id, f.ws, "name-"+id, "Display "+id, transport, endpoint, access)
}

func (f mcpGwFixture) credential(t *testing.T, id, plaintext, sensitivity string) {
	t.Helper()
	enc, err := encryption.Encrypt(plaintext)
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, f.db, `INSERT INTO credentials (id, workspace_id, name, encrypted_value, type, provider, scope, status, sensitivity, created_by, created_at, updated_at)
		VALUES (?, ?, ?, ?, 'API_KEY', 'NONE', 'WORKSPACE', 'ACTIVE', ?, ?, datetime('now'), datetime('now'))`, id, f.ws, "cred-"+id, enc, sensitivity, f.user)
}

// bind inserts a binding as an OWNER/ADMIN makes it: a credential on it carries
// the admin's approval (mcp_binding_authz.go).
func (f mcpGwFixture) bind(t *testing.T, agent, server, cred string, enabled int, credType, header string) {
	t.Helper()
	var credArg, approvedBy any
	if cred != "" {
		credArg, approvedBy = cred, f.user
	}
	mustExec(t, f.db, `INSERT INTO agent_mcp_bindings (id, agent_id, mcp_server_id, mcp_server_scope, credential_id, enabled, cred_type, cred_header, credential_approved_by)
		VALUES (?, ?, ?, 'workspace', ?, ?, ?, ?, ?)`, "b-"+agent+"-"+server, agent, server, credArg, enabled, credType, header, approvedBy)
}

type mcpGwResponse struct {
	Version int                     `json:"version"`
	AgentID string                  `json:"agent_id"`
	Servers []mcpGatewayServerJSON  `json:"servers"`
	Refused []mcpGatewayRefusalJSON `json:"refused"`
}

func (f mcpGwFixture) fetch(t *testing.T, agent, run, proof string, ctx context.Context) (int, mcpGwResponse) {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"workspace_id": f.ws, "agent_id": agent, "run_id": run})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/internal/mcp-gateway/servers", bytes.NewReader(body))
	if ctx != nil {
		req = req.WithContext(ctx)
	}
	if proof != "" {
		req.Header.Set("X-Crewship-Run-Token", proof)
	}
	rr := httptest.NewRecorder()
	f.h.MCPGatewayServers(rr, req)
	var out mcpGwResponse
	_ = json.Unmarshal(rr.Body.Bytes(), &out)
	return rr.Code, out
}

func serverByID(list []mcpGatewayServerJSON, id string) *mcpGatewayServerJSON {
	for i := range list {
		if list[i].ID == id {
			return &list[i]
		}
	}
	return nil
}

// Only the acting agent's HTTP servers come back: bound servers with their
// decrypted credential and deny set, open servers without credential; not
// stdio, not opted-out, not bound-only servers of another agent.
func TestMCPGatewayServers_ReturnsOnlyTheAgentsHTTPServers(t *testing.T) {
	f := newMCPGwFixture(t)
	f.server(t, "srv-bound", "streamable-http", "https://mcp.example.com/a", "bound-only")
	f.server(t, "srv-open", "http", "https://open.example.com/mcp", "all")
	f.server(t, "srv-stdio", "stdio", "", "all")
	f.server(t, "srv-optout", "streamable-http", "https://optout.example.com", "all")
	f.server(t, "srv-others", "streamable-http", "https://others.example.com", "bound-only")
	f.credential(t, "cred-1", mcpGwSecret, "STANDARD")
	f.bind(t, f.agent, "srv-bound", "cred-1", 1, "api_key", "X-Linear-Key")
	f.bind(t, f.agent, "srv-optout", "", 0, "", "")
	f.bind(t, f.other, "srv-others", "", 1, "", "")
	mustExec(t, f.db, `INSERT INTO mcp_tool_bindings (id, mcp_server_id, mcp_server_scope, tool_name, enabled) VALUES ('tb1', 'srv-bound', 'workspace', 'delete_all', 0)`)

	code, resp := f.fetch(t, f.agent, f.run, f.proof(f.agent, f.run), nil)
	if code != http.StatusOK {
		t.Fatalf("status %d", code)
	}
	if resp.Version != 1 || resp.AgentID != f.agent {
		t.Fatalf("envelope = %+v", resp)
	}
	if len(resp.Servers) != 2 {
		t.Fatalf("servers = %+v, want srv-bound and srv-open only", resp.Servers)
	}
	bound := serverByID(resp.Servers, "srv-bound")
	if bound == nil || bound.Credential == nil || bound.Credential.Token != mcpGwSecret ||
		bound.Credential.Type != "api_key" || bound.Credential.Header != "X-Linear-Key" || bound.Credential.ID != "cred-1" {
		t.Fatalf("bound server = %+v", bound)
	}
	if len(bound.DisabledTools) != 1 || bound.DisabledTools[0] != "delete_all" {
		t.Fatalf("disabled tools = %v", bound.DisabledTools)
	}
	if bound.Revision == "" || bound.Transport != "streamable-http" {
		t.Fatalf("revision/transport missing: %+v", bound)
	}
	open := serverByID(resp.Servers, "srv-open")
	if open == nil || open.Credential != nil || open.Transport != "streamable-http" {
		t.Fatalf("open server = %+v", open)
	}

	// The sibling sees its own server and not agent-gw's credential.
	code, resp = f.fetch(t, f.other, f.otherRun, f.proof(f.other, f.otherRun), nil)
	if code != http.StatusOK || serverByID(resp.Servers, "srv-bound") != nil || serverByID(resp.Servers, "srv-others") == nil {
		t.Fatalf("sibling snapshot = %d %+v", code, resp.Servers)
	}
}

// The run token must prove the request is for this agent's live run.
func TestMCPGatewayServers_RequiresLiveRunProof(t *testing.T) {
	f := newMCPGwFixture(t)
	f.liveRun(t, "run-ended", f.agent)
	mustExec(t, f.db, `UPDATE work_attempts SET ended_at = datetime('now') WHERE run_id = 'run-ended'`)
	cases := map[string]struct {
		agent, run, proof string
		want              int
	}{
		"missing proof":           {f.agent, f.run, "", http.StatusForbidden},
		"sibling's proof":         {f.agent, f.run, f.proof(f.other, f.otherRun), http.StatusForbidden},
		"proof for another run":   {f.agent, f.run, f.proof(f.agent, "run-x"), http.StatusForbidden},
		"other crew's key":        {f.agent, f.run, internaltoken.DeriveAgentRunToken(internaltoken.DeriveAgentRunKey("test-token", f.ws, "crew-x"), f.ws, f.agent, f.run), http.StatusForbidden},
		"ended run":               {f.agent, "run-ended", f.proof(f.agent, "run-ended"), http.StatusForbidden},
		"unknown agent":           {"agent-nope", f.run, f.proof("agent-nope", f.run), http.StatusForbidden},
		"valid live run of agent": {f.agent, f.run, f.proof(f.agent, f.run), http.StatusOK},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if code, _ := f.fetch(t, tc.agent, tc.run, tc.proof, nil); code != tc.want {
				t.Fatalf("status %d, want %d", code, tc.want)
			}
		})
	}
}

// A crew-bound internal token cannot fetch another crew's agent.
func TestMCPGatewayServers_CrewBoundTokenScope(t *testing.T) {
	f := newMCPGwFixture(t)
	ctx := context.WithValue(context.Background(), ctxInternalTokenWS, f.ws)
	ctx = context.WithValue(ctx, ctxInternalTokenCrew, "crew-elsewhere")
	if code, _ := f.fetch(t, f.agent, f.run, f.proof(f.agent, f.run), ctx); code != http.StatusForbidden {
		t.Fatalf("foreign crew token: %d, want 403", code)
	}
	ctx = context.WithValue(context.Background(), ctxInternalTokenWS, "ws-elsewhere")
	if code, _ := f.fetch(t, f.agent, f.run, f.proof(f.agent, f.run), ctx); code != http.StatusForbidden {
		t.Fatalf("foreign workspace token: %d, want 403", code)
	}
}

// A credential bound to a plaintext http endpoint is refused, and the refusal
// happens before decryption (the stored value here is not decryptable, which
// would otherwise surface as credential_unavailable).
func TestMCPGatewayServers_PlaintextEndpointRefusedBeforeDecrypt(t *testing.T) {
	f := newMCPGwFixture(t)
	f.server(t, "srv-http", "streamable-http", "http://mcp.example.com", "bound-only")
	mustExec(t, f.db, `INSERT INTO credentials (id, workspace_id, name, encrypted_value, type, scope, status, created_by)
		VALUES ('cred-bad', ?, 'bad', 'not-a-ciphertext', 'API_KEY', 'WORKSPACE', 'ACTIVE', ?)`, f.ws, f.user)
	f.bind(t, f.agent, "srv-http", "cred-bad", 1, "bearer", "")
	code, resp := f.fetch(t, f.agent, f.run, f.proof(f.agent, f.run), nil)
	if code != http.StatusOK || len(resp.Servers) != 0 {
		t.Fatalf("plaintext server served: %d %+v", code, resp.Servers)
	}
	if len(resp.Refused) != 1 || resp.Refused[0].Reason != "plaintext_endpoint" {
		t.Fatalf("refused = %+v, want plaintext_endpoint", resp.Refused)
	}
}

// SEALED credentials are deliverable to the gateway (protected mode: the
// value stays in the sidecar), per creddelivery.Decide.
func TestMCPGatewayServers_SealedCredentialGoesToGateway(t *testing.T) {
	f := newMCPGwFixture(t)
	f.server(t, "srv-1", "streamable-http", "https://mcp.example.com", "bound-only")
	f.credential(t, "cred-sealed", mcpGwSecret, "SEALED")
	f.bind(t, f.agent, "srv-1", "cred-sealed", 1, "", "")
	_, resp := f.fetch(t, f.agent, f.run, f.proof(f.agent, f.run), nil)
	if s := serverByID(resp.Servers, "srv-1"); s == nil || s.Credential == nil || s.Credential.Token != mcpGwSecret || s.Credential.Type != "bearer" {
		t.Fatalf("sealed credential not delivered to the gateway: %+v", resp)
	}
}

// An expired agent_credentials lease refuses the server; a live one is passed
// on so the sidecar can enforce it per call.
func TestMCPGatewayServers_LeaseRespected(t *testing.T) {
	f := newMCPGwFixture(t)
	f.server(t, "srv-old", "streamable-http", "https://old.example.com", "bound-only")
	f.server(t, "srv-new", "streamable-http", "https://new.example.com", "bound-only")
	f.credential(t, "cred-old", mcpGwSecret, "STANDARD")
	f.credential(t, "cred-new", mcpGwSecret+"-2", "STANDARD")
	f.bind(t, f.agent, "srv-old", "cred-old", 1, "", "")
	f.bind(t, f.agent, "srv-new", "cred-new", 1, "", "")
	mustExec(t, f.db, `INSERT INTO agent_credentials (id, agent_id, credential_id, env_var_name, expires_at) VALUES ('ac1', ?, 'cred-old', 'X', '2001-01-01T00:00:00Z')`, f.agent)
	mustExec(t, f.db, `INSERT INTO agent_credentials (id, agent_id, credential_id, env_var_name, expires_at) VALUES ('ac2', ?, 'cred-new', 'Y', '2126-01-01T00:00:00Z')`, f.agent)
	_, resp := f.fetch(t, f.agent, f.run, f.proof(f.agent, f.run), nil)
	if serverByID(resp.Servers, "srv-old") != nil {
		t.Fatal("expired lease served")
	}
	if s := serverByID(resp.Servers, "srv-new"); s == nil || s.LeaseExpiresAt != "2126-01-01T00:00:00Z" {
		t.Fatalf("live lease = %+v", s)
	}
}

// Rotating the credential changes the revision (new upstream session).
func TestMCPGatewayServers_RevisionChangesOnRotation(t *testing.T) {
	f := newMCPGwFixture(t)
	f.server(t, "srv-1", "streamable-http", "https://mcp.example.com", "bound-only")
	f.credential(t, "cred-1", mcpGwSecret, "STANDARD")
	f.bind(t, f.agent, "srv-1", "cred-1", 1, "", "")
	_, before := f.fetch(t, f.agent, f.run, f.proof(f.agent, f.run), nil)
	mustExec(t, f.db, `UPDATE credentials SET updated_at = '2099-01-01 00:00:00' WHERE id = 'cred-1'`)
	_, after := f.fetch(t, f.agent, f.run, f.proof(f.agent, f.run), nil)
	if before.Servers[0].Revision == after.Servers[0].Revision {
		t.Fatal("revision unchanged after rotation")
	}
	_, again := f.fetch(t, f.agent, f.run, f.proof(f.agent, f.run), nil)
	if again.Servers[0].Revision != after.Servers[0].Revision {
		t.Fatal("revision not stable")
	}
}

func (f mcpGwFixture) audit(t *testing.T, rec map[string]any) int {
	t.Helper()
	body, _ := json.Marshal(rec)
	rr := httptest.NewRecorder()
	f.h.MCPGatewayAudit(rr, httptest.NewRequest(http.MethodPost, "/api/v1/internal/mcp-gateway/audit", bytes.NewReader(body)))
	return rr.Code
}

// Intent creates an in-flight row, result settles it, and replays of either
// change nothing (exactly-once by event_id).
func TestMCPGatewayAudit_IntentResultIdempotent(t *testing.T) {
	f := newMCPGwFixture(t)
	base := map[string]any{"event_id": "evt-1", "workspace_id": f.ws, "crew_id": f.crew, "agent_id": f.agent, "run_id": f.run,
		"mcp_server_id": "srv-1", "mcp_server_scope": "workspace", "tool_name": "echo", "credential_id": "cred-1"}
	intent := map[string]any{"phase": "intent"}
	result := map[string]any{"phase": "result", "status": "success", "duration_ms": 42}
	for k, v := range base {
		intent[k], result[k] = v, v
	}
	read := func() (n int, status, msg, session string) {
		_ = f.db.QueryRow(`SELECT COUNT(*) FROM mcp_tool_calls WHERE id = 'evt-1'`).Scan(&n)
		_ = f.db.QueryRow(`SELECT status, COALESCE(error_message,''), COALESCE(session_id,'') FROM mcp_tool_calls WHERE id = 'evt-1'`).Scan(&status, &msg, &session)
		return
	}
	for i := 0; i < 2; i++ {
		if code := f.audit(t, intent); code != http.StatusCreated {
			t.Fatalf("intent: %d", code)
		}
	}
	if n, status, msg, session := read(); n != 1 || status != "error" || msg == "" || session != f.run {
		t.Fatalf("in-flight row = n%d %s %q %q", n, status, msg, session)
	}
	for i := 0; i < 2; i++ {
		if code := f.audit(t, result); code != http.StatusCreated {
			t.Fatalf("result: %d", code)
		}
	}
	if n, status, _, _ := read(); n != 1 || status != "success" {
		t.Fatalf("settled row = n%d %s", n, status)
	}
	// A late intent replay after the result must not reopen it.
	f.audit(t, intent)
	if _, status, _, _ := read(); status != "success" {
		t.Fatalf("intent replay reopened the call: %s", status)
	}
	// A denial has no intent and is recorded directly.
	denial := map[string]any{"event_id": "evt-deny", "phase": "result", "status": "denied", "error_code": "tool_disabled",
		"workspace_id": f.ws, "crew_id": f.crew, "agent_id": f.agent, "run_id": f.run, "mcp_server_id": "srv-1", "tool_name": "rm"}
	if code := f.audit(t, denial); code != http.StatusCreated {
		t.Fatalf("denial: %d", code)
	}
	var st string
	_ = f.db.QueryRow(`SELECT status FROM mcp_tool_calls WHERE id = 'evt-deny'`).Scan(&st)
	if st != "denied" {
		t.Fatalf("denial status %q", st)
	}
}

// Records attributed to an agent outside the workspace/crew are refused, and
// malformed records are 4xx (the sidecar drops them instead of retrying).
func TestMCPGatewayAudit_RejectsForeignOrMalformed(t *testing.T) {
	f := newMCPGwFixture(t)
	if code := f.audit(t, map[string]any{"event_id": "e", "phase": "intent", "workspace_id": f.ws, "agent_id": "agent-nope", "mcp_server_id": "s", "tool_name": "t"}); code != http.StatusForbidden {
		t.Fatalf("foreign agent: %d, want 403", code)
	}
	if code := f.audit(t, map[string]any{"event_id": "e", "phase": "bogus", "workspace_id": f.ws, "agent_id": f.agent, "mcp_server_id": "s", "tool_name": "t"}); code != http.StatusBadRequest {
		t.Fatalf("bad phase: %d, want 400", code)
	}
}

// An aggregated refusal (the sidecar collapses repeats within a window) keeps
// its count.
func TestMCPGatewayAudit_AggregatedDenialKeepsCount(t *testing.T) {
	f := newMCPGwFixture(t)
	denial := map[string]any{"event_id": "evt-agg", "phase": "result", "status": "denied", "error_code": "not_authorized", "count": 57,
		"workspace_id": f.ws, "crew_id": f.crew, "agent_id": f.agent, "run_id": f.run, "mcp_server_id": "srv-x", "tool_name": "echo"}
	if code := f.audit(t, denial); code != http.StatusCreated {
		t.Fatalf("aggregated denial: %d", code)
	}
	var msg string
	_ = f.db.QueryRow(`SELECT error_message FROM mcp_tool_calls WHERE id = 'evt-agg'`).Scan(&msg)
	if !strings.Contains(msg, "count=57") {
		t.Fatalf("aggregated denial stored without its count: %q", msg)
	}
}
