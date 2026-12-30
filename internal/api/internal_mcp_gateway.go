package api

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/auth/internaltoken"
	"github.com/crewship-ai/crewship/internal/creddelivery"
	"github.com/crewship-ai/crewship/internal/credhostgate"
	"github.com/crewship-ai/crewship/internal/mcpauditspool"
	"github.com/crewship-ai/crewship/internal/provider"
)

// Sidecar MCP gateway v1 — crewshipd side (credentials 1.0, PRD §5.2).
//
//	POST /api/v1/internal/mcp-gateway/servers
//	  X-Internal-Token: <crew-bound sidecar token>
//	  X-Crewship-Run-Token: <the acting agent's agtv2 run token>
//	  {"workspace_id","agent_id","run_id"}
//	→ 200 {"version":1,"agent_id","ttl_ms":60000,
//	       "servers":[{"id","name","display_name","scope","transport":"streamable-http",
//	                   "endpoint","revision","credential":{"id","type","header","token"}|null,
//	                   "disabled_tools":[...],"lease_expires_at"}],
//	       "refused":[{"id","name","reason"}]}
//
// Only HTTP (streamable-http) servers bound to THAT agent are returned — the
// same workspace → crew → agent cascade as the agent config resolver, with
// agent_mcp_bindings opt-outs, bound-only servers, host-bound credentials and
// lease expiry respected. creddelivery.Decide(ConsumerMCPGateway) runs before
// any value is decrypted; a credential on a plaintext http endpoint is refused
// without decrypting it.
//
//	POST /api/v1/internal/mcp-gateway/audit
//	  {"event_id","phase":"intent"|"result","workspace_id","crew_id","agent_id","run_id",
//	   "mcp_server_id","mcp_server_scope","tool_name","credential_id","status",
//	   "error_code","duration_ms","at",...}
//
// Idempotent by event_id: an intent inserts an in-flight mcp_tool_calls row
// (id = event_id), a result settles it, and a replayed record changes nothing.

const mcpGatewaySnapshotTTLMS = 60000

type mcpGatewayCredentialJSON struct {
	ID     string `json:"id"`
	Type   string `json:"type"`
	Header string `json:"header,omitempty"`
	Token  string `json:"token"`
}

type mcpGatewayServerJSON struct {
	ID             string                    `json:"id"`
	Name           string                    `json:"name"`
	DisplayName    string                    `json:"display_name,omitempty"`
	Scope          string                    `json:"scope"`
	Transport      string                    `json:"transport"`
	Endpoint       string                    `json:"endpoint"`
	Revision       string                    `json:"revision"`
	Credential     *mcpGatewayCredentialJSON `json:"credential,omitempty"`
	DisabledTools  []string                  `json:"disabled_tools,omitempty"`
	LeaseExpiresAt string                    `json:"lease_expires_at,omitempty"`
}

type mcpGatewayRefusalJSON struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Reason string `json:"reason"`
}

// MCPGatewayServers returns the acting agent's HTTP MCP servers with their
// upstream credentials, for the sidecar gateway only.
func (h *InternalHandler) MCPGatewayServers(w http.ResponseWriter, r *http.Request) {
	var body struct {
		WorkspaceID string `json:"workspace_id"`
		AgentID     string `json:"agent_id"`
		RunID       string `json:"run_id"`
	}
	if err := readJSONBounded(r, &body, 4096); err != nil || body.WorkspaceID == "" || body.AgentID == "" || body.RunID == "" {
		replyError(w, http.StatusBadRequest, "workspace_id, agent_id and run_id are required")
		return
	}
	if !assertInternalTokenWorkspace(w, r, body.WorkspaceID) {
		return
	}
	boundCrew := InternalTokenCrewFromContext(r.Context())
	var crewID string
	err := h.db.QueryRowContext(r.Context(), `SELECT a.crew_id FROM agents a
		JOIN crews c ON c.id = a.crew_id AND c.workspace_id = a.workspace_id AND c.deleted_at IS NULL
		WHERE a.id = ? AND a.workspace_id = ? AND a.deleted_at IS NULL AND (? = '' OR c.id = ?)`,
		body.AgentID, body.WorkspaceID, boundCrew, boundCrew).Scan(&crewID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			replyError(w, http.StatusForbidden, "agent is not in this crew")
		} else {
			replyInternalError(w, h.logger, "mcp gateway: look up agent", err)
		}
		return
	}
	// The run token proves the sidecar is asking on behalf of THIS agent's
	// run, not naming an arbitrary sibling.
	ws, ag, run, valid := internaltoken.ValidateAgentRunToken(
		internaltoken.DeriveAgentRunKey(h.internalToken, body.WorkspaceID, crewID),
		r.Header.Get("X-Crewship-Run-Token"))
	if !valid || ws != body.WorkspaceID || ag != body.AgentID || run != body.RunID {
		replyError(w, http.StatusForbidden, "agent run proof required")
		return
	}
	live, _, err := runIsLiveAttempt(r.Context(), h.db, body.WorkspaceID, body.RunID)
	if err != nil {
		replyError(w, http.StatusServiceUnavailable, "run status unavailable")
		return
	}
	if !live {
		replyError(w, http.StatusForbidden, "run is not live")
		return
	}
	servers, refused, err := h.resolveMCPGatewayServers(r, body.WorkspaceID, crewID, body.AgentID)
	if err != nil {
		// Fail closed: no partial snapshot (a server without its deny set
		// would let a switched-off tool through).
		replyInternalError(w, h.logger, "mcp gateway: resolve servers", err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{
		"version":  1,
		"agent_id": body.AgentID,
		"ttl_ms":   mcpGatewaySnapshotTTLMS,
		"servers":  servers,
		"refused":  refused,
	})
}

type mcpGatewayRow struct {
	mcpServerRow
	scope string
}

// resolveMCPGatewayServers mirrors resolveAgentMCPServers for HTTP servers,
// with the delivery decision taken before decryption.
func (h *InternalHandler) resolveMCPGatewayServers(r *http.Request, wsID, crewID, agentID string) ([]mcpGatewayServerJSON, []mcpGatewayRefusalJSON, error) {
	ctx := r.Context()
	merged := map[string]*mcpGatewayRow{}
	load := func(scope, query string, arg string) error {
		rows, err := h.db.QueryContext(ctx, query, arg)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			s := &mcpGatewayRow{scope: scope}
			if err := rows.Scan(&s.id, &s.name, &s.displayName, &s.transport, &s.endpoint, &s.icon, &s.defaultAccess); err != nil {
				return err
			}
			merged[s.name] = s // crew overrides workspace by name
		}
		return rows.Err()
	}
	if err := load("workspace", `SELECT id, name, display_name, transport, endpoint, icon, default_access
		FROM workspace_mcp_servers WHERE workspace_id = ? AND enabled = 1 AND deleted_at IS NULL`, wsID); err != nil {
		return nil, nil, err
	}
	if err := load("crew", `SELECT cs.id, cs.name, cs.display_name, cs.transport, cs.endpoint, cs.icon, cs.default_access
		FROM crew_mcp_servers cs JOIN crews c ON c.id = cs.crew_id AND c.deleted_at IS NULL
		WHERE cs.crew_id = ? AND cs.enabled = 1 AND cs.deleted_at IS NULL`, crewID); err != nil {
		return nil, nil, err
	}

	// Default-connector gate: when active, legacy (non-Composio) servers are
	// off for agents, exactly as in the agent config resolver.
	defaultActive := false
	if h.composioDefaultConnector.Load() {
		var u, s sql.NullString
		if err := h.db.QueryRowContext(ctx, `SELECT default_user_id, default_mcp_server_id FROM composio_settings
			  WHERE workspace_id = ? AND label IS NOT NULL AND encrypted_api_key <> ''`, wsID).Scan(&u, &s); err == nil {
			defaultActive = strings.TrimSpace(u.String) != "" && strings.TrimSpace(s.String) != ""
		} else if !errors.Is(err, sql.ErrNoRows) {
			return nil, nil, err
		}
	}

	type binding struct {
		credID               string
		credType, credHeader string
		approvedBy           string
		enabled              bool
	}
	bindings := map[string]binding{}
	rows, err := h.db.QueryContext(ctx, `SELECT mcp_server_id, COALESCE(credential_id, ''), enabled,
		COALESCE(cred_type, ''), COALESCE(cred_header, ''), COALESCE(credential_approved_by, '')
		FROM agent_mcp_bindings WHERE agent_id = ?`, agentID)
	if err != nil {
		return nil, nil, err
	}
	for rows.Next() {
		var sid, cid, ct, ch, approved string
		var enabled int
		if err := rows.Scan(&sid, &cid, &enabled, &ct, &ch, &approved); err != nil {
			rows.Close()
			return nil, nil, err
		}
		bindings[sid] = binding{credID: cid, credType: ct, credHeader: ch, approvedBy: approved, enabled: enabled == 1}
	}
	// A scan cut short leaves out opt-out rows; only Err reports why.
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, nil, err
	}

	var credIDs []string
	for _, s := range merged {
		if b, ok := bindings[s.id]; ok && b.enabled && b.credID != "" {
			credIDs = append(credIDs, b.credID)
		}
	}
	deliverable := map[string]bool{}
	if len(credIDs) > 0 {
		deliverable = credhostgate.DeliverableMany(ctx, h.db, agentID, credIDs)
	}

	names := make([]string, 0, len(merged))
	for n := range merged {
		names = append(names, n)
	}
	sort.Strings(names)

	servers := []mcpGatewayServerJSON{}
	refused := []mcpGatewayRefusalJSON{}
	entries := []mcpServerEntry{}
	credRevs := []string{}
	for _, n := range names {
		s := merged[n]
		if s.transport != "streamable-http" && s.transport != "http" {
			continue // stdio / sse are not served by the gateway in 1.0
		}
		if s.endpoint == nil || *s.endpoint == "" {
			continue
		}
		if defaultActive && (s.icon == nil || *s.icon != "composio") {
			continue
		}
		b, bound := bindings[s.id]
		if bound && !b.enabled {
			continue // agent opted out
		}
		if !bound && !openToUnboundAgents(s.defaultAccess) {
			continue // bound-only server without a binding for this agent
		}
		// A Composio app without the workspace's key is suspended.
		if s.icon != nil && *s.icon == "composio" && (!bound || b.credID == "") {
			continue
		}
		out := mcpGatewayServerJSON{
			ID: s.id, Name: s.name, DisplayName: s.displayName, Scope: s.scope,
			Transport: "streamable-http", Endpoint: *s.endpoint,
		}
		credRev := ""
		if bound && b.credID != "" {
			if !deliverable[b.credID] {
				refused = append(refused, mcpGatewayRefusalJSON{ID: s.id, Name: s.name, Reason: "credential_host_bound"})
				continue
			}
			cred, rev, lease, reason, err := h.mcpGatewayCredential(r, wsID, agentID, s.id, b.credID, b.approvedBy, *s.endpoint, b.credType, b.credHeader)
			if err != nil {
				return nil, nil, err
			}
			if reason != "" {
				refused = append(refused, mcpGatewayRefusalJSON{ID: s.id, Name: s.name, Reason: reason})
				continue
			}
			out.Credential, out.LeaseExpiresAt, credRev = cred, lease, rev
		}
		servers = append(servers, out)
		entries = append(entries, mcpServerEntry{ID: s.id, Name: s.name})
		credRevs = append(credRevs, credRev)
	}
	if err := h.attachToolBindings(r, entries); err != nil {
		return nil, nil, err
	}
	for i := range servers {
		servers[i].DisabledTools = entries[i].DisabledTools
		servers[i].Revision = mcpGatewayRevision(servers[i], credRevs[i])
	}
	return servers, refused, nil
}

// mcpGatewayCredential decides, then decrypts. reason != "" means the server
// is refused for this agent (no value was decrypted unless Decide allowed it).
func (h *InternalHandler) mcpGatewayCredential(r *http.Request, wsID, agentID, serverID, credID, approvedBy, endpoint, credType, credHeader string) (cred *mcpGatewayCredentialJSON, revision, lease, reason string, err error) {
	var (
		typ, provider, sensitivity, updatedAt, encValue string
		handleOnly                                      int
	)
	err = h.db.QueryRowContext(r.Context(), `SELECT type, COALESCE(provider, ''), COALESCE(sensitivity, ''), handle_only,
		COALESCE(updated_at, ''), encrypted_value
		FROM credentials WHERE id = ? AND workspace_id = ? AND deleted_at IS NULL AND status = 'ACTIVE'`,
		credID, wsID).Scan(&typ, &provider, &sensitivity, &handleOnly, &updatedAt, &encValue)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, "", "", "credential_inactive", nil
	}
	if err != nil {
		return nil, "", "", "", err
	}
	// The binding alone is not enough: an OWNER/ADMIN must have bound it, or
	// the credential must still be granted to this agent or its crew and an
	// OWNER/ADMIN must have approved this endpoint's origin for it
	// (mcp_binding_authz.go). Decided before anything is decrypted.
	if refusal, rerr := mcpBindingDeliveryRefusal(r.Context(), h.db, agentID, credID, approvedBy, endpoint, typ, provider, sensitivity); rerr != nil {
		return nil, "", "", "", rerr
	} else if refusal != "" {
		auditMCPBindingDeliveryRefusal(r.Context(), h.db, h.logger, h.deliveryAuditDedup, agentID, credID, serverID,
			string(creddelivery.ConsumerMCPGateway), refusal)
		return nil, "", "", refusal, nil
	}
	// Lease: an agent_credentials grant with an expiry bounds the binding.
	var leaseAt sql.NullString
	err = h.db.QueryRowContext(r.Context(), `SELECT expires_at FROM agent_credentials WHERE agent_id = ? AND credential_id = ?`,
		agentID, credID).Scan(&leaseAt)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, "", "", "", err
	}
	if leaseAt.Valid && leaseAt.String != "" {
		if leaseAt.String <= leaseComparisonNow() {
			return nil, "", "", "lease_expired", nil
		}
		lease = leaseAt.String
	}
	// Never inject a credential into plaintext http (decided before decrypt).
	if u, perr := url.Parse(endpoint); perr != nil || !strings.EqualFold(u.Scheme, "https") {
		return nil, "", "", "plaintext_endpoint", nil
	}
	decision := creddelivery.Decide(creddelivery.Input{
		CredentialID: credID,
		Type:         typ,
		Provider:     provider,
		Sensitivity:  sensitivity,
		HandleOnly:   handleOnly != 0,
		Part:         creddelivery.PartValue,
		Consumer:     creddelivery.ConsumerMCPGateway,
		Purpose:      "agent_run",
	})
	if !decision.Allow {
		return nil, "", "", "delivery_refused:" + decision.Reason, nil
	}
	plain, derr := decryptCredential(encValue)
	if derr != nil || plain == "" || isPendingSentinel(plain) || h.isComposioServerKey(plain) {
		return nil, "", "", "credential_unavailable", nil
	}
	if credType == "" {
		credType = "bearer"
	}
	return &mcpGatewayCredentialJSON{ID: credID, Type: credType, Header: credHeader, Token: plain},
		credID + "@" + updatedAt, lease, "", nil
}

// mcpGatewayRevision changes whenever the endpoint, the credential (id or
// update), its injection shape or the deny set changes. It keys upstream
// sessions in the sidecar; it carries no secret.
func mcpGatewayRevision(s mcpGatewayServerJSON, credRev string) string {
	h := sha256.New()
	credType, header := "", ""
	if s.Credential != nil {
		credType, header = s.Credential.Type, s.Credential.Header
	}
	for _, part := range append([]string{s.ID, s.Endpoint, credRev, credType, header}, s.DisabledTools...) {
		h.Write([]byte(part))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// mcpGatewayAuditRecord is one gateway audit record as the sidecar sends it
// (and spools it; see internal/mcpauditspool).
type mcpGatewayAuditRecord struct {
	EventID      string    `json:"event_id"`
	Phase        string    `json:"phase"`
	WorkspaceID  string    `json:"workspace_id"`
	CrewID       string    `json:"crew_id"`
	AgentID      string    `json:"agent_id"`
	RunID        string    `json:"run_id"`
	ServerID     string    `json:"mcp_server_id"`
	ServerScope  string    `json:"mcp_server_scope"`
	ToolName     string    `json:"tool_name"`
	CredentialID string    `json:"credential_id"`
	Status       string    `json:"status"`
	ErrorCode    string    `json:"error_code"`
	DurationMS   int64     `json:"duration_ms"`
	Count        int64     `json:"count"` // refusals an aggregated denial stands for (0 = one)
	At           time.Time `json:"at"`
}

const mcpGatewayAuditMaxBytes = mcpauditspool.MaxRecordBytes

func (rec *mcpGatewayAuditRecord) complete() bool {
	return rec.EventID != "" && rec.WorkspaceID != "" && rec.AgentID != "" && rec.ServerID != "" && rec.ToolName != "" &&
		(rec.Phase == "intent" || rec.Phase == "result")
}

// errMCPGatewayAuditForeignAgent: the record names an agent outside the bound crew.
var errMCPGatewayAuditForeignAgent = errors.New("agent is not in this crew")

// MCPGatewayAudit records one gateway audit record (intent or result).
func (h *InternalHandler) MCPGatewayAudit(w http.ResponseWriter, r *http.Request) {
	var rec mcpGatewayAuditRecord
	if err := readJSONBounded(r, &rec, mcpGatewayAuditMaxBytes); err != nil {
		replyError(w, http.StatusBadRequest, "invalid audit record")
		return
	}
	if !rec.complete() {
		replyError(w, http.StatusBadRequest, "event_id, phase, workspace_id, agent_id, mcp_server_id and tool_name are required")
		return
	}
	if !assertInternalTokenWorkspace(w, r, rec.WorkspaceID) {
		return
	}
	if !assertBoundCrewWorkspaceDB(w, r, h.db, h.logger, &rec.CrewID) {
		return
	}
	if err := storeMCPGatewayAudit(r.Context(), h.db, &rec); err != nil {
		if errors.Is(err, errMCPGatewayAuditForeignAgent) {
			replyError(w, http.StatusForbidden, "agent is not in this crew")
			return
		}
		replyInternalError(w, h.logger, "mcp gateway audit", err)
		return
	}
	w.WriteHeader(http.StatusCreated)
}

// storeMCPGatewayAudit writes one validated, crew-bound record. Idempotent by
// event_id: an intent inserts an in-flight row, a result settles it, and a
// replay of either changes nothing.
func storeMCPGatewayAudit(ctx context.Context, db *sql.DB, rec *mcpGatewayAuditRecord) error {
	// The record is attributed to an agent of the bound crew only.
	var ok bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM agents WHERE id = ? AND workspace_id = ? AND (? = '' OR crew_id = ?))`,
		rec.AgentID, rec.WorkspaceID, rec.CrewID, rec.CrewID).Scan(&ok); err != nil {
		return fmt.Errorf("agent: %w", err)
	}
	if !ok {
		return errMCPGatewayAuditForeignAgent
	}
	if rec.ServerScope != "crew" {
		rec.ServerScope = "workspace"
	}
	at := rec.At.UTC().Format("2006-01-02 15:04:05")
	if rec.At.IsZero() {
		at = time.Now().UTC().Format("2006-01-02 15:04:05")
	}
	status := map[string]string{"success": "success", "error": "error", "denied": "denied", "timeout": "timeout"}[rec.Status]
	detail := rec.ErrorCode
	if rec.Count > 1 {
		detail = strings.TrimSpace(fmt.Sprintf("%s count=%d", detail, rec.Count))
	}
	if rec.CredentialID != "" {
		detail = strings.TrimSpace(detail + " credential=" + rec.CredentialID)
	}
	var err error
	if rec.Phase == "intent" {
		// In flight until the result settles it; a crash leaves this marker.
		_, err = db.ExecContext(ctx, `INSERT OR IGNORE INTO mcp_tool_calls (id, workspace_id, crew_id, agent_id,
			mcp_server_id, mcp_server_scope, tool_name, status, duration_ms, error_message, session_id, created_at)
			VALUES (?, ?, NULLIF(?, ''), ?, ?, ?, ?, 'error', 0, ?, ?, ?)`,
			rec.EventID, rec.WorkspaceID, rec.CrewID, rec.AgentID, rec.ServerID, rec.ServerScope, rec.ToolName,
			strings.TrimSpace("in_flight "+detail), rec.RunID, at)
	} else {
		if status == "" {
			status = "error"
		}
		var res sql.Result
		res, err = db.ExecContext(ctx, `UPDATE mcp_tool_calls SET status = ?, duration_ms = ?, error_message = ?
			WHERE id = ? AND workspace_id = ? AND agent_id = ?`,
			status, rec.DurationMS, detail, rec.EventID, rec.WorkspaceID, rec.AgentID)
		if err == nil {
			if n, _ := res.RowsAffected(); n == 0 {
				// A denial has no intent; record it directly.
				_, err = db.ExecContext(ctx, `INSERT OR IGNORE INTO mcp_tool_calls (id, workspace_id, crew_id, agent_id,
					mcp_server_id, mcp_server_scope, tool_name, status, duration_ms, error_message, session_id, created_at)
					VALUES (?, ?, NULLIF(?, ''), ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
					rec.EventID, rec.WorkspaceID, rec.CrewID, rec.AgentID, rec.ServerID, rec.ServerScope, rec.ToolName,
					status, rec.DurationMS, detail, rec.RunID, at)
			}
		}
	}
	if err != nil {
		return fmt.Errorf("write: %w", err)
	}
	return nil
}

// NewMCPGatewayAuditSpoolSink returns the provider.GatewayAuditSink that
// stores the records a container provider read out of a crew runtime's audit
// spool before stopping it (credentials PRD §13 D8).
//
// The spool is trusted no further than the audit endpoint trusts a crew-bound
// sidecar token: crewID (verified by the provider from the container) plays
// the token's crew binding, its workspace comes from the crews table, and
// every record goes through the same validation and the same idempotent
// store. A record that the endpoint would refuse (malformed, another
// workspace or crew, an agent outside the crew) is dropped and logged, as the
// sidecar drops a 4xx. Only a database failure is returned, so the provider
// can keep the container (and its spool) until the store works again.
func NewMCPGatewayAuditSpoolSink(db *sql.DB, logger *slog.Logger) provider.GatewayAuditSink {
	if logger == nil {
		logger = slog.Default()
	}
	return func(ctx context.Context, crewID string, spool []byte) error {
		pending := mcpauditspool.Pending(spool)
		if len(pending) == 0 {
			return nil
		}
		var wsID string
		err := db.QueryRowContext(ctx, `SELECT workspace_id FROM crews WHERE id = ?`, crewID).Scan(&wsID)
		if errors.Is(err, sql.ErrNoRows) {
			logger.Error("MCP gateway audit spool of an unknown crew dropped", "crew_id", crewID, "records", len(pending))
			return nil
		}
		if err != nil {
			return fmt.Errorf("resolve crew workspace: %w", err)
		}
		stored, dropped := 0, 0
		for _, raw := range pending {
			var rec mcpGatewayAuditRecord
			reason := ""
			switch {
			case len(raw) > mcpGatewayAuditMaxBytes:
				reason = "too_large"
			case json.Unmarshal(raw, &rec) != nil || !rec.complete():
				reason = "malformed"
			case rec.WorkspaceID != wsID:
				reason = "foreign_workspace"
			case rec.CrewID != "" && rec.CrewID != crewID:
				reason = "foreign_crew"
			}
			if reason == "" {
				rec.CrewID = crewID
				if err := storeMCPGatewayAudit(ctx, db, &rec); errors.Is(err, errMCPGatewayAuditForeignAgent) {
					reason = "foreign_agent"
				} else if err != nil {
					return fmt.Errorf("store drained audit record (%d of %d stored): %w", stored, len(pending), err)
				}
			}
			if reason != "" {
				dropped++
				logger.Error("MCP gateway audit record from a drained spool refused; dropping",
					"crew_id", crewID, "event_id", rec.EventID, "phase", rec.Phase, "reason", reason)
				continue
			}
			stored++
		}
		logger.Info("MCP gateway audit spool drained before the crew runtime stopped",
			"crew_id", crewID, "stored", stored, "dropped", dropped)
		return nil
	}
}
