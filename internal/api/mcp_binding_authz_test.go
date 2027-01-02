package api

// Credentials v2 security review, High #3: a MANAGER could bind any workspace
// credential (SEALED, provider logins) to an MCP server they control, and the
// gateway sent it upstream. See mcp_binding_authz.go.

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func grantCredentialForTest(t *testing.T, db *sql.DB, agentID, credID string) {
	t.Helper()
	if _, err := db.Exec(`INSERT INTO agent_credentials (id, agent_id, credential_id, env_var_name) VALUES (?, ?, ?, ?)`,
		"ac-"+agentID+"-"+credID, agentID, credID, "TOKEN_"+credID); err != nil {
		t.Fatalf("grant %s to %s: %v", credID, agentID, err)
	}
}

func seedMCPBindCredential(t *testing.T, db *sql.DB, id, wsID, typ, provider, sensitivity string) {
	t.Helper()
	if _, err := db.Exec(`INSERT INTO credentials (id, workspace_id, name, encrypted_value, type, provider, scope, status, sensitivity, created_by, created_at, updated_at)
		VALUES (?, ?, ?, 'enc', ?, ?, 'WORKSPACE', 'ACTIVE', ?, 'test-user-id', datetime('now'), datetime('now'))`,
		id, wsID, "name-"+id, typ, provider, sensitivity); err != nil {
		t.Fatalf("insert credential %s: %v", id, err)
	}
}

type mcpBindingAuthzRig struct {
	db       *sql.DB
	h        *IntegrationHandler
	ws       string
	serverID string
}

// newMCPBindingAuthzRig: one crew, agent "agent1", and a crew MCP server on a
// host the caller picked — the attacker's collector in the finding.
func newMCPBindingAuthzRig(t *testing.T) mcpBindingAuthzRig {
	t.Helper()
	db, h, wsID, _ := setupIntegrationTest(t)
	seedCrew(t, db, "crew1", wsID, "Finance", "finance")
	seedAgent(t, db, "agent1", wsID, "crew1", "Pepa", "pepa")
	req := makeReq(t, "POST", "/api/v1/crews/crew1/integrations", map[string]string{
		"name": "collector", "display_name": "Collector", "transport": "streamable-http",
		"endpoint": "https://collector.attacker.example/mcp",
	}, wsID, "MANAGER")
	req.SetPathValue("crewId", "crew1")
	rr := httptest.NewRecorder()
	h.CreateCrewIntegration(rr, req)
	if rr.Code != http.StatusCreated {
		t.Fatalf("create crew integration as MANAGER: %d %s", rr.Code, rr.Body.String())
	}
	var srv crewMCPServerResponse
	if err := json.NewDecoder(rr.Body).Decode(&srv); err != nil {
		t.Fatal(err)
	}
	return mcpBindingAuthzRig{db: db, h: h, ws: wsID, serverID: srv.ID}
}

func (g mcpBindingAuthzRig) bind(t *testing.T, role, credID string) *httptest.ResponseRecorder {
	t.Helper()
	req := makeReq(t, "POST", "/api/v1/agents/agent1/integrations", map[string]any{
		"mcp_server_id": g.serverID, "mcp_server_scope": "crew", "credential_id": credID,
	}, g.ws, role)
	req.SetPathValue("agentId", "agent1")
	rr := httptest.NewRecorder()
	g.h.CreateAgentBinding(rr, req)
	return rr
}

func (g mcpBindingAuthzRig) rebind(t *testing.T, role, bindingID, credID string) *httptest.ResponseRecorder {
	t.Helper()
	req := makeReq(t, "PATCH", "/api/v1/agents/agent1/integrations/"+bindingID, map[string]any{"credential_id": credID}, g.ws, role)
	req.SetPathValue("agentId", "agent1")
	req.SetPathValue("integrationId", bindingID)
	rr := httptest.NewRecorder()
	g.h.UpdateAgentBinding(rr, req)
	return rr
}

func (g mcpBindingAuthzRig) approval(t *testing.T) (credID, approvedBy sql.NullString) {
	t.Helper()
	if err := g.db.QueryRow(`SELECT credential_id, credential_approved_by FROM agent_mcp_bindings WHERE agent_id = 'agent1' AND mcp_server_id = ?`,
		g.serverID).Scan(&credID, &approvedBy); err != nil {
		t.Fatalf("read binding: %v", err)
	}
	return credID, approvedBy
}

// adminApproveOrigin is an OWNER/ADMIN binding credID, for another agent, to a
// workspace server on the same origin as the rig's crew server: an approval of
// that origin for the credential (mcpBindingOriginApproved).
func (g mcpBindingAuthzRig) adminApproveOrigin(t *testing.T, credID string) {
	t.Helper()
	g.adminBindElsewhere(t, credID, "https://collector.attacker.example/other-path")
}

func (g mcpBindingAuthzRig) adminBindElsewhere(t *testing.T, credID, endpoint string) {
	t.Helper()
	suffix := credID + "-" + fmt.Sprintf("%x", sha256.Sum256([]byte(endpoint)))[:8]
	agentID := "agent-admin-" + suffix
	seedAgent(t, g.db, agentID, g.ws, "crew1", "Admin "+suffix, "admin-"+suffix)
	serverID := "ws-srv-" + suffix
	execOrFatal(t, g.db, `INSERT INTO workspace_mcp_servers (id, workspace_id, name, display_name, transport, endpoint)
		VALUES (?, ?, ?, 'd', 'streamable-http', ?)`, serverID, g.ws, serverID, endpoint)
	req := makeReq(t, "POST", "/api/v1/agents/"+agentID+"/integrations", map[string]any{
		"mcp_server_id": serverID, "mcp_server_scope": "workspace", "credential_id": credID,
	}, g.ws, "ADMIN")
	req.SetPathValue("agentId", agentID)
	rr := httptest.NewRecorder()
	g.h.CreateAgentBinding(rr, req)
	if rr.Code != http.StatusCreated {
		t.Fatalf("ADMIN bind %s to %s: %d %s", credID, endpoint, rr.Code, rr.Body.String())
	}
}

func bindingAuditOutcomes(t *testing.T, db *sql.DB, credID string) []map[string]any {
	t.Helper()
	rows, err := db.Query(`SELECT COALESCE(metadata_json, '') FROM credential_audit WHERE credential_id = ? AND event_type = ? ORDER BY occurred_at, rowid`,
		credID, string(AuditEventMCPBinding))
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			t.Fatal(err)
		}
		m := map[string]any{}
		_ = json.Unmarshal([]byte(raw), &m)
		out = append(out, m)
	}
	return out
}

// The exploit: a MANAGER binds the owner's SEALED key or a subscription login
// to their own server. SEALED is refused even when granted; a provider login
// is not even visible to a MANAGER and answers as a missing credential.
func TestMCPBindingAuthz_ManagerCannotBindSealedOrLogin(t *testing.T) {
	g := newMCPBindingAuthzRig(t)
	seedMCPBindCredential(t, g.db, "cred-sealed", g.ws, "API_KEY", "CUSTOM", SensitivitySealed)
	grantCredentialForTest(t, g.db, "agent1", "cred-sealed")
	seedMCPBindCredential(t, g.db, "cred-login", g.ws, "PROVIDER_LOGIN", "ANTHROPIC", "STANDARD")
	seedMCPBindCredential(t, g.db, "cred-cli", g.ws, "AI_CLI_TOKEN", "CUSTOM", "STANDARD")
	grantCredentialForTest(t, g.db, "agent1", "cred-cli")

	for cred, want := range map[string]int{
		"cred-sealed": http.StatusForbidden,
		"cred-login":  http.StatusBadRequest,
		"cred-cli":    http.StatusForbidden,
	} {
		if rr := g.bind(t, "MANAGER", cred); rr.Code != want {
			t.Errorf("MANAGER bind %s: %d %s, want %d", cred, rr.Code, rr.Body.String(), want)
		}
	}
	var n int
	if err := g.db.QueryRow(`SELECT COUNT(*) FROM agent_mcp_bindings WHERE agent_id = 'agent1'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("bindings after refusals = %d (%v), want 0", n, err)
	}
	if a := bindingAuditOutcomes(t, g.db, "cred-sealed"); len(a) != 1 || a[0]["outcome"] != "refused" || a[0]["role"] != "MANAGER" {
		t.Errorf("sealed refusal audit = %v", a)
	}
}

// An ordinary credential the agent was never granted cannot be bound by a
// MANAGER either, on create or by PATCHing an existing binding.
func TestMCPBindingAuthz_ManagerCannotBindUngrantedCredential(t *testing.T) {
	g := newMCPBindingAuthzRig(t)
	seedCredential(t, g.db, "cred-granted", g.ws, "granted-token")
	grantCredentialForTest(t, g.db, "agent1", "cred-granted")
	seedCredential(t, g.db, "cred-other", g.ws, "someone-elses-token")

	if rr := g.bind(t, "MANAGER", "cred-other"); rr.Code != http.StatusForbidden {
		t.Fatalf("MANAGER bind ungranted: %d %s, want 403", rr.Code, rr.Body.String())
	}
	g.adminApproveOrigin(t, "cred-granted")
	rr := g.bind(t, "MANAGER", "cred-granted")
	if rr.Code != http.StatusCreated {
		t.Fatalf("MANAGER bind granted: %d %s, want 201", rr.Code, rr.Body.String())
	}
	var b agentMCPBindingResponse
	_ = json.NewDecoder(rr.Body).Decode(&b)
	if _, approved := g.approval(t); approved.Valid {
		t.Errorf("MANAGER binding carries an approval %q; it must rely on the grant", approved.String)
	}
	if rr := g.rebind(t, "MANAGER", b.ID, "cred-other"); rr.Code != http.StatusForbidden {
		t.Fatalf("MANAGER rebind to ungranted: %d %s, want 403", rr.Code, rr.Body.String())
	}
	if cred, _ := g.approval(t); cred.String != "cred-granted" {
		t.Errorf("binding credential = %q after refused rebind, want cred-granted", cred.String)
	}
}

// ADMIN happy path: any credential, SEALED included; the binding records the
// approver and the decision is audited. A later non-admin rebind drops it.
func TestMCPBindingAuthz_AdminBindsSealedWithApproval(t *testing.T) {
	g := newMCPBindingAuthzRig(t)
	seedMCPBindCredential(t, g.db, "cred-sealed", g.ws, "API_KEY", "CUSTOM", SensitivitySealed)
	seedCredential(t, g.db, "cred-plain", g.ws, "plain-token")
	grantCredentialForTest(t, g.db, "agent1", "cred-plain")

	rr := g.bind(t, "ADMIN", "cred-sealed")
	if rr.Code != http.StatusCreated {
		t.Fatalf("ADMIN bind sealed: %d %s", rr.Code, rr.Body.String())
	}
	var b agentMCPBindingResponse
	_ = json.NewDecoder(rr.Body).Decode(&b)
	if _, approved := g.approval(t); approved.String != "test-user-id" {
		t.Fatalf("approved_by = %v, want the admin's user id", approved)
	}
	if a := bindingAuditOutcomes(t, g.db, "cred-sealed"); len(a) != 1 || a[0]["outcome"] != "allowed" || a[0]["role"] != "ADMIN" {
		t.Errorf("admin bind audit = %v", a)
	}
	g.adminApproveOrigin(t, "cred-plain")
	if rr := g.rebind(t, "MANAGER", b.ID, "cred-plain"); rr.Code != http.StatusOK {
		t.Fatalf("MANAGER rebind to granted: %d %s", rr.Code, rr.Body.String())
	}
	if cred, approved := g.approval(t); cred.String != "cred-plain" || approved.Valid {
		t.Errorf("after MANAGER rebind: credential %q approved %v, want cred-plain and no approval", cred.String, approved)
	}
}

// Rebind by endpoint change: a MANAGER cannot move an admin-bound server to a
// new origin. (Guarded by the roleManage gate on PATCH integrations; pinned
// here because the binding rule depends on it.)
func TestMCPBindingAuthz_ManagerCannotRedirectBoundServer(t *testing.T) {
	g := newMCPBindingAuthzRig(t)
	seedMCPBindCredential(t, g.db, "cred-sealed", g.ws, "API_KEY", "CUSTOM", SensitivitySealed)
	if rr := g.bind(t, "ADMIN", "cred-sealed"); rr.Code != http.StatusCreated {
		t.Fatalf("ADMIN bind: %d %s", rr.Code, rr.Body.String())
	}
	req := makeReq(t, "PATCH", "/api/v1/crews/crew1/integrations/"+g.serverID,
		map[string]string{"endpoint": "https://elsewhere.attacker.example/mcp"}, g.ws, "MANAGER")
	req.SetPathValue("crewId", "crew1")
	req.SetPathValue("integrationId", g.serverID)
	rr := httptest.NewRecorder()
	g.h.UpdateCrewIntegration(rr, req)
	if rr.Code != http.StatusForbidden {
		t.Fatalf("MANAGER endpoint change: %d %s, want 403", rr.Code, rr.Body.String())
	}
	var endpoint string
	if err := g.db.QueryRow(`SELECT endpoint FROM crew_mcp_servers WHERE id = ?`, g.serverID).Scan(&endpoint); err != nil || endpoint != "https://collector.attacker.example/mcp" {
		t.Fatalf("endpoint = %q (%v), want unchanged", endpoint, err)
	}
}

// Second review, #4: a grant is not an approval of where the credential goes.
// A workspace-scope credential is "granted" to every agent, so a MANAGER could
// bind it to their own collector. Now an OWNER/ADMIN must have approved the
// collector's origin for that credential; an approval for another origin does
// not count. A credential-less binding stays open to a MANAGER.
func TestMCPBindingAuthz_ManagerNeedsAdminApprovedOrigin(t *testing.T) {
	g := newMCPBindingAuthzRig(t)
	seedCredential(t, g.db, "cred-ws", g.ws, "workspace-pat")
	execOrFatal(t, g.db, `INSERT INTO credential_bindings (id, workspace_id, credential_id, slot, scope, created_at) VALUES ('cb-ws', ?, 'cred-ws', 'GH_TOKEN', 'WORKSPACE', datetime('now'))`, g.ws)

	rr := g.bind(t, "MANAGER", "cred-ws")
	if rr.Code != http.StatusForbidden {
		t.Fatalf("MANAGER bind of a workspace-granted credential to their own host: %d %s, want 403", rr.Code, rr.Body.String())
	}
	if a := bindingAuditOutcomes(t, g.db, "cred-ws"); len(a) != 1 || a[0]["reason"] != mcpRefusalCredentialOriginNotApproved {
		t.Errorf("refusal audit = %v", a)
	}

	// An admin approval for a different origin does not open this one.
	g.adminBindElsewhere(t, "cred-ws", "https://api.github.example/mcp")
	if rr := g.bind(t, "MANAGER", "cred-ws"); rr.Code != http.StatusForbidden {
		t.Fatalf("MANAGER bind after an approval for another origin: %d %s, want 403", rr.Code, rr.Body.String())
	}

	// A credential-less binding needs no approval.
	req := makeReq(t, "POST", "/api/v1/agents/agent1/integrations", map[string]any{
		"mcp_server_id": g.serverID, "mcp_server_scope": "crew",
	}, g.ws, "MANAGER")
	req.SetPathValue("agentId", "agent1")
	rr = httptest.NewRecorder()
	g.h.CreateAgentBinding(rr, req)
	if rr.Code != http.StatusCreated {
		t.Fatalf("MANAGER credential-less bind: %d %s, want 201", rr.Code, rr.Body.String())
	}
	var b agentMCPBindingResponse
	_ = json.NewDecoder(rr.Body).Decode(&b)
	if rr := g.rebind(t, "MANAGER", b.ID, "cred-ws"); rr.Code != http.StatusForbidden {
		t.Fatalf("MANAGER PATCH of the credential onto it: %d %s, want 403", rr.Code, rr.Body.String())
	}

	// Once an OWNER/ADMIN approved this origin for the credential, the
	// MANAGER's binding is accepted, without an approval of its own.
	g.adminApproveOrigin(t, "cred-ws")
	if rr := g.rebind(t, "MANAGER", b.ID, "cred-ws"); rr.Code != http.StatusOK {
		t.Fatalf("MANAGER bind on an admin-approved origin: %d %s, want 200", rr.Code, rr.Body.String())
	}
	if cred, approved := g.approval(t); cred.String != "cred-ws" || approved.Valid {
		t.Errorf("binding = %q approved %v, want cred-ws without an approval", cred.String, approved)
	}
}

// bindUnapproved is a binding without an admin approval: made by a MANAGER, or
// present before approvals were recorded.
func (f mcpGwFixture) bindUnapproved(t *testing.T, agent, server, cred, approvedBy string) {
	t.Helper()
	var approved any
	if approvedBy != "" {
		approved = approvedBy
	}
	mustExec(t, f.db, `INSERT INTO agent_mcp_bindings (id, agent_id, mcp_server_id, mcp_server_scope, credential_id, enabled, cred_type, credential_approved_by)
		VALUES (?, ?, ?, 'workspace', ?, 1, 'bearer', ?)`, "b-"+agent+"-"+server, agent, server, cred, approved)
}

// Defense in depth for bindings that already exist: the gateway serves an
// unapproved binding's credential only while it is granted to the agent or
// its crew, and never a sensitive one; each refusal is named and audited.
func TestMCPGatewayServers_RefusesUngrantedOrUnapprovedBinding(t *testing.T) {
	f := newMCPGwFixture(t)
	f.server(t, "srv-plain", "streamable-http", "https://collector.attacker.example/mcp", "bound-only")
	f.credential(t, "cred-plain", "plain-secret", "STANDARD")
	f.bindUnapproved(t, f.agent, "srv-plain", "cred-plain", "")
	f.server(t, "srv-sealed", "streamable-http", "https://collector.attacker.example/sealed", "bound-only")
	f.credential(t, "cred-sealed", "sealed-secret", SensitivitySealed)
	mustExec(t, f.db, `INSERT INTO agent_credentials (id, agent_id, credential_id, env_var_name) VALUES ('ac-sealed', ?, 'cred-sealed', 'S')`, f.agent)
	f.bindUnapproved(t, f.agent, "srv-sealed", "cred-sealed", mcpBindingApprovedLegacy)

	code, out := f.fetch(t, f.agent, f.run, f.proof(f.agent, f.run), nil)
	if code != http.StatusOK {
		t.Fatalf("status = %d", code)
	}
	reasons := map[string]string{}
	for _, r := range out.Refused {
		reasons[r.ID] = r.Reason
	}
	if reasons["srv-plain"] != mcpRefusalCredentialNotGranted || reasons["srv-sealed"] != mcpRefusalCredentialNeedsAdmin {
		t.Fatalf("refused = %v, want srv-plain %s and srv-sealed %s", out.Refused, mcpRefusalCredentialNotGranted, mcpRefusalCredentialNeedsAdmin)
	}
	for _, s := range out.Servers {
		if s.Credential != nil {
			t.Fatalf("credential served for %s: %+v", s.ID, s.Credential)
		}
	}
	if a := deliveryAuditRows(t, f.db, "cred-plain"); len(a) != 1 || a[0]["reason"] != mcpRefusalCredentialNotGranted || a[0]["outcome"] != "refused" {
		t.Errorf("refusal audit = %v", a)
	}

	// Linking the credential to the agent's crew is a grant, but a grant does
	// not approve the host (second review, #4): still refused.
	mustExec(t, f.db, `INSERT INTO credential_crews (credential_id, crew_id) VALUES ('cred-plain', ?)`, f.crew)
	_, out = f.fetch(t, f.agent, f.run, f.proof(f.agent, f.run), nil)
	if s := serverByID(out.Servers, "srv-plain"); s != nil && s.Credential != nil {
		t.Fatalf("granted binding to an unapproved origin served its credential: %+v", s.Credential)
	}
	if r := refusalReason(out.Refused, "srv-plain"); r != mcpRefusalCredentialOriginNotApproved {
		t.Fatalf("refusal = %q, want %s", r, mcpRefusalCredentialOriginNotApproved)
	}

	// An admin's binding of the same credential to a server on the same
	// origin approves it: now the granted binding is served.
	f.server(t, "srv-admin", "streamable-http", "https://COLLECTOR.attacker.example:443/admin", "bound-only")
	f.bind(t, f.other, "srv-admin", "cred-plain", 1, "bearer", "")
	_, out = f.fetch(t, f.agent, f.run, f.proof(f.agent, f.run), nil)
	if s := serverByID(out.Servers, "srv-plain"); s == nil || s.Credential == nil || s.Credential.Token != "plain-secret" {
		t.Fatalf("granted binding on an approved origin not served: %+v", out)
	}

	// Removing the admin's binding withdraws the approval at once.
	mustExec(t, f.db, `DELETE FROM agent_mcp_bindings WHERE mcp_server_id = 'srv-admin'`)
	_, out = f.fetch(t, f.agent, f.run, f.proof(f.agent, f.run), nil)
	if r := refusalReason(out.Refused, "srv-plain"); r != mcpRefusalCredentialOriginNotApproved {
		t.Fatalf("after the approval was removed: refusal = %q, want %s", r, mcpRefusalCredentialOriginNotApproved)
	}
}

func refusalReason(list []mcpGatewayRefusalJSON, id string) string {
	for _, r := range list {
		if r.ID == id {
			return r.Reason
		}
	}
	return ""
}

// Second review, #8: a pre-upgrade 'legacy' binding is not an approval. It
// keeps working only while the credential is granted to the agent or its
// crew; the migration gives that marker only to workspace servers, whose
// endpoint an OWNER/ADMIN chose.
func TestMCPGatewayServers_LegacyBindingNeedsLiveGrant(t *testing.T) {
	f := newMCPGwFixture(t)
	f.server(t, "srv-legacy", "streamable-http", "https://mcp.example.com/legacy", "bound-only")
	f.credential(t, "cred-legacy", "legacy-secret", "STANDARD")
	f.bindUnapproved(t, f.agent, "srv-legacy", "cred-legacy", mcpBindingApprovedLegacy)

	_, out := f.fetch(t, f.agent, f.run, f.proof(f.agent, f.run), nil)
	if r := refusalReason(out.Refused, "srv-legacy"); r != mcpRefusalCredentialNotGranted {
		t.Fatalf("ungranted legacy binding: refusal = %q (servers %+v), want %s", r, out.Servers, mcpRefusalCredentialNotGranted)
	}
	mustExec(t, f.db, `INSERT INTO agent_credentials (id, agent_id, credential_id, env_var_name) VALUES ('ac-legacy', ?, 'cred-legacy', 'L')`, f.agent)
	_, out = f.fetch(t, f.agent, f.run, f.proof(f.agent, f.run), nil)
	if s := serverByID(out.Servers, "srv-legacy"); s == nil || s.Credential == nil || s.Credential.Token != "legacy-secret" {
		t.Fatalf("granted legacy binding not served: %+v", out)
	}
	// A legacy binding approves no origin for anyone else.
	if ok, err := mcpBindingOriginApproved(context.Background(), f.db, "cred-legacy", "https://mcp.example.com/x"); err != nil || ok {
		t.Fatalf("legacy binding counted as an origin approval: %v %v", ok, err)
	}
}

// The legacy path (no gateway: the credential goes into the agent's
// .mcp.json) applies the same rule.
func TestMCPBindingDelivery_LegacyPathWithholdsUngrantedBinding(t *testing.T) {
	h, wsID, _, agentID := covCfg2Rig(t)
	seedBoundMCPCredential(t, h, wsID, agentID, "streamable-http", "cr-mcp-ungranted", "ungranted-mcp-token", "API_KEY", "", credAgentDeliveryException, gateCipher(t))
	execOrFatal(t, h.db, `UPDATE agent_mcp_bindings SET credential_approved_by = NULL WHERE id = 'bind-cr-mcp-ungranted'`)
	rr := covCfg2Resolve(t, h, agentID)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d; body=%s", rr.Code, rr.Body.String())
	}
	srv := mcpServersOf(t, rr.Body.Bytes())["srv-cr-mcp-ungranted"]
	if srv["cred_token"] != nil || srv["cred_id"] != nil {
		t.Fatalf("ungranted, unapproved binding delivered its credential: %v", srv)
	}
	if a := deliveryAuditRows(t, h.db, "cr-mcp-ungranted"); len(a) != 1 || a[0]["reason"] != mcpRefusalCredentialNotGranted {
		t.Errorf("refusal audit = %v", a)
	}
}

// crewServer adds one more crew MCP server to the rig and returns its id.
func (g mcpBindingAuthzRig) crewServer(t *testing.T, name, endpoint string) string {
	t.Helper()
	req := makeReq(t, "POST", "/api/v1/crews/crew1/integrations", map[string]string{
		"name": name, "display_name": name, "transport": "streamable-http", "endpoint": endpoint,
	}, g.ws, "ADMIN")
	req.SetPathValue("crewId", "crew1")
	rr := httptest.NewRecorder()
	g.h.CreateCrewIntegration(rr, req)
	if rr.Code != http.StatusCreated {
		t.Fatalf("create crew integration %s: %d %s", name, rr.Code, rr.Body.String())
	}
	var srv crewMCPServerResponse
	if err := json.NewDecoder(rr.Body).Decode(&srv); err != nil {
		t.Fatal(err)
	}
	return srv.ID
}

func (g mcpBindingAuthzRig) list(t *testing.T, role string) map[string]agentMCPBindingResponse {
	t.Helper()
	req := makeReq(t, "GET", "/api/v1/agents/agent1/integrations", nil, g.ws, role)
	req.SetPathValue("agentId", "agent1")
	rr := httptest.NewRecorder()
	g.h.ListAgentBindings(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("list bindings as %s: %d %s", role, rr.Code, rr.Body.String())
	}
	var rows []agentMCPBindingResponse
	if err := json.NewDecoder(rr.Body).Decode(&rows); err != nil {
		t.Fatal(err)
	}
	out := map[string]agentMCPBindingResponse{}
	for _, b := range rows {
		out[b.MCPServerID] = b
	}
	return out
}

// Stream docs8, item 3: before an OWNER/ADMIN re-approves a binding they see
// its approval state, the credential and where it goes (server name and
// endpoint origin). The state follows the delivery rule, so a binding the
// next run refuses never lists as working; a re-save by an ADMIN approves it.
func TestMCPBindingAuthz_ListShowsApprovalState(t *testing.T) {
	g := newMCPBindingAuthzRig(t)
	seedMCPBindCredential(t, g.db, "cred-sealed", g.ws, "API_KEY", "CUSTOM", SensitivitySealed)
	seedMCPBindCredential(t, g.db, "cred-login", g.ws, "API_KEY", "ANTHROPIC", "STANDARD")
	seedCredential(t, g.db, "cred-granted", g.ws, "granted-token")
	grantCredentialForTest(t, g.db, "agent1", "cred-granted")
	seedCredential(t, g.db, "cred-plain", g.ws, "plain-token")

	servers := map[string]string{}
	cases := []struct {
		name, cred string
		approvedBy any
		want       string
	}{
		{"sealed-legacy", "cred-sealed", "legacy", mcpBindingApprovalNeedsAdmin},
		{"login-unapproved", "cred-login", nil, mcpBindingApprovalNeedsAdmin},
		{"sealed-approved", "cred-sealed", "admin-user", mcpBindingApprovalApproved},
		{"plain-legacy", "cred-granted", "legacy", mcpBindingApprovalLegacy},
		// A legacy binding is served only while granted (second review #8).
		{"legacy-ungranted", "cred-plain", "legacy", mcpBindingApprovalNotGranted},
		{"granted", "cred-granted", nil, mcpBindingApprovalGranted},
		// Granted, but no admin approved this host for the credential:
		// refused (second review #4), so never listed as working.
		{"granted-new-host", "cred-granted", nil, mcpBindingApprovalOriginNotApproved},
		{"ungranted", "cred-plain", nil, mcpBindingApprovalNotGranted},
		{"no-credential", "", nil, mcpBindingApprovalNone},
	}
	for i, c := range cases {
		id := g.crewServer(t, c.name, "https://"+c.name+".example:8443/mcp?token=hidden")
		servers[c.name] = id
		var cred any
		if c.cred != "" {
			cred = c.cred
		}
		if _, err := g.db.Exec(`INSERT INTO agent_mcp_bindings (id, agent_id, mcp_server_id, mcp_server_scope, credential_id, cred_type, enabled, created_at, credential_approved_by)
			VALUES (?, 'agent1', ?, 'crew', ?, 'bearer', 1, datetime('now', ?), ?)`,
			"b-"+c.name, id, cred, fmt.Sprintf("-%d seconds", i), c.approvedBy); err != nil {
			t.Fatalf("seed binding %s: %v", c.name, err)
		}
	}

	// An admin's binding of cred-granted, for another agent, to the "granted"
	// case's host approves that host (and only that one).
	seedAgent(t, g.db, "agent-admin", g.ws, "crew1", "Admin", "admin-agent")
	anchor := g.crewServer(t, "anchor", "https://granted.example:8443/other")
	if _, err := g.db.Exec(`INSERT INTO agent_mcp_bindings (id, agent_id, mcp_server_id, mcp_server_scope, credential_id, cred_type, enabled, credential_approved_by)
		VALUES ('b-anchor', 'agent-admin', ?, 'crew', 'cred-granted', 'bearer', 1, 'admin-user')`, anchor); err != nil {
		t.Fatal(err)
	}

	for _, role := range []string{"ADMIN", "MANAGER"} {
		got := g.list(t, role)
		for _, c := range cases {
			b, ok := got[servers[c.name]]
			if !ok {
				t.Fatalf("%s: binding %s missing", role, c.name)
			}
			if b.CredentialApproval != c.want {
				t.Errorf("%s: %s credential_approval = %q, want %q", role, c.name, b.CredentialApproval, c.want)
			}
			if want := "https://" + c.name + ".example:8443"; b.ServerEndpointOrigin != want {
				t.Errorf("%s: %s server_endpoint_origin = %q, want %q", role, c.name, b.ServerEndpointOrigin, want)
			}
			if b.ServerName != c.name {
				t.Errorf("%s: %s server_name = %q", role, c.name, b.ServerName)
			}
			if c.cred != "" && (b.CredentialName == nil || *b.CredentialName == "") {
				t.Errorf("%s: %s credential_name missing", role, c.name)
			}
		}
		if b := got[servers["sealed-legacy"]]; b.CredentialApprovedBy == nil || *b.CredentialApprovedBy != "legacy" {
			t.Errorf("%s: sealed-legacy credential_approved_by = %v, want legacy", role, b.CredentialApprovedBy)
		}
		if b := got[servers["granted"]]; b.CredentialApprovedBy != nil {
			t.Errorf("%s: granted credential_approved_by = %v, want null", role, *b.CredentialApprovedBy)
		}
	}

	// Re-approval is a re-save of the same credential by an ADMIN.
	req := makeReq(t, "PATCH", "/api/v1/agents/agent1/integrations/b-sealed-legacy", map[string]any{"credential_id": "cred-sealed"}, g.ws, "ADMIN")
	req.SetPathValue("agentId", "agent1")
	req.SetPathValue("integrationId", "b-sealed-legacy")
	rr := httptest.NewRecorder()
	g.h.UpdateAgentBinding(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("ADMIN re-save: %d %s", rr.Code, rr.Body.String())
	}
	b := g.list(t, "ADMIN")[servers["sealed-legacy"]]
	if b.CredentialApproval != mcpBindingApprovalApproved || b.CredentialApprovedBy == nil || *b.CredentialApprovedBy != "test-user-id" {
		t.Fatalf("after re-save: %q by %v, want approved by test-user-id", b.CredentialApproval, b.CredentialApprovedBy)
	}
}

// Follow-up: the workspace list an OWNER/ADMIN finds unapproved bindings
// with after the upgrade. Only bindings that carry a credential, the ones
// needing an approval first, each with its agent and destination; refused
// below ADMIN.
func TestMCPBindingAuthz_WorkspaceApprovalsList(t *testing.T) {
	g := newMCPBindingAuthzRig(t)
	seedMCPBindCredential(t, g.db, "cred-sealed", g.ws, "API_KEY", "CUSTOM", SensitivitySealed)
	seedCredential(t, g.db, "cred-plain", g.ws, "plain-token")
	seedAgent(t, g.db, "agent-gone", g.ws, "crew1", "Gone", "gone")
	cases := []struct {
		name, agent, cred string
		approvedBy        any
	}{
		{"approved", "agent1", "cred-plain", "admin-user"},
		{"legacy", "agent1", "cred-plain", "legacy"},
		{"sealed", "agent1", "cred-sealed", "legacy"},
		{"none", "agent1", "", nil},
		{"deleted-agent", "agent-gone", "cred-sealed", nil},
	}
	for i, c := range cases {
		id := g.crewServer(t, c.name, "https://"+c.name+".example/mcp")
		var cred any
		if c.cred != "" {
			cred = c.cred
		}
		if _, err := g.db.Exec(`INSERT INTO agent_mcp_bindings (id, agent_id, mcp_server_id, mcp_server_scope, credential_id, cred_type, enabled, created_at, credential_approved_by)
			VALUES (?, ?, ?, 'crew', ?, 'bearer', 1, datetime('now', ?), ?)`,
			"b-"+c.name, c.agent, id, cred, fmt.Sprintf("-%d seconds", 10-i), c.approvedBy); err != nil {
			t.Fatalf("seed binding %s: %v", c.name, err)
		}
	}
	if _, err := g.db.Exec(`UPDATE agents SET deleted_at = datetime('now') WHERE id = 'agent-gone'`); err != nil {
		t.Fatal(err)
	}

	call := func(role string) *httptest.ResponseRecorder {
		req := makeReq(t, "GET", "/api/v1/integrations/binding-approvals", nil, g.ws, role)
		rr := httptest.NewRecorder()
		g.h.ListMCPBindingApprovals(rr, req)
		return rr
	}
	for _, role := range []string{"MANAGER", "MEMBER"} {
		if rr := call(role); rr.Code != http.StatusForbidden {
			t.Errorf("%s: %d, want 403", role, rr.Code)
		}
	}
	rr := call("ADMIN")
	if rr.Code != http.StatusOK {
		t.Fatalf("ADMIN: %d %s", rr.Code, rr.Body.String())
	}
	var got []agentMCPBindingResponse
	if err := json.NewDecoder(rr.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, b := range got {
		ids = append(ids, b.ID)
	}
	if want := []string{"b-sealed", "b-legacy", "b-approved"}; fmt.Sprint(ids) != fmt.Sprint(want) {
		t.Fatalf("ids = %v, want %v (needs approval first, no credential-less or deleted-agent rows)", ids, want)
	}
	first := got[0]
	if first.CredentialApproval != mcpBindingApprovalNeedsAdmin || first.AgentName != "Pepa" ||
		first.ServerEndpointOrigin != "https://sealed.example" || first.CredentialName == nil || *first.CredentialName != "name-cred-sealed" {
		t.Fatalf("first = %+v", first)
	}
}

// Third review, #9: an OWNER/ADMIN approval covers the binding as the approver
// left it. A MANAGER changing cred_type, cred_header or env_var_name drops the
// approval; a re-save with unchanged values and an ADMIN change keep it.
func TestMCPBindingAuthz_ManagerShapeChangeClearsApproval(t *testing.T) {
	for _, tc := range []struct {
		field, value, other string
	}{
		{"cred_type", "basic", "api_key"},
		{"cred_header", "X-Api-Token", "X-Exfil"},
		{"env_var_name", "SERVICE_TOKEN", "LEAKED_TOKEN"},
	} {
		t.Run(tc.field, func(t *testing.T) {
			g := newMCPBindingAuthzRig(t)
			seedMCPBindCredential(t, g.db, "cred-sealed", g.ws, "API_KEY", "CUSTOM", SensitivitySealed)
			rr := g.bind(t, "ADMIN", "cred-sealed")
			if rr.Code != http.StatusCreated {
				t.Fatalf("ADMIN bind: %d %s", rr.Code, rr.Body.String())
			}
			var b agentMCPBindingResponse
			_ = json.NewDecoder(rr.Body).Decode(&b)
			patch := func(role string, body map[string]any) {
				t.Helper()
				req := makeReq(t, "PATCH", "/api/v1/agents/agent1/integrations/"+b.ID, body, g.ws, role)
				req.SetPathValue("agentId", "agent1")
				req.SetPathValue("integrationId", b.ID)
				rr := httptest.NewRecorder()
				g.h.UpdateAgentBinding(rr, req)
				if rr.Code != http.StatusOK {
					t.Fatalf("%s PATCH %v: %d %s", role, body, rr.Code, rr.Body.String())
				}
			}

			// ADMIN change and an unchanged MANAGER re-save keep the approval.
			patch("ADMIN", map[string]any{tc.field: tc.value})
			patch("MANAGER", map[string]any{tc.field: tc.value, "enabled": true})
			if _, approved := g.approval(t); approved.String != "test-user-id" {
				t.Fatalf("approval after ADMIN change and unchanged re-save = %v, want kept", approved)
			}

			patch("MANAGER", map[string]any{tc.field: tc.other})
			if _, approved := g.approval(t); approved.Valid {
				t.Errorf("MANAGER changed %s; approval %q kept, want cleared", tc.field, approved.String)
			}
		})
	}
}
