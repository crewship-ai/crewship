package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/auth/internaltoken"
	"github.com/crewship-ai/crewship/internal/egressallow"
	"github.com/crewship-ai/crewship/internal/runauthority"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

// A denial carries an authority (host and optional port), never a URL or wildcard.
func deniedNetworkTarget(authority string, defaultPort int) (string, int, bool) {
	host := authority
	port := defaultPort
	if h, p, err := net.SplitHostPort(authority); err == nil {
		parsed, err := strconv.Atoi(p)
		if err != nil {
			return "", 0, false
		}
		host, port = h, parsed
	}
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if port < 1 || port > 65535 || len(host) > 253 || !strings.Contains(host, ".") {
		return "", 0, false
	}
	for _, label := range strings.Split(host, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return "", 0, false
		}
		for _, c := range label {
			if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
				return "", 0, false
			}
		}
	}
	return host, port, true
}

// cliTelemetryDomains are telemetry endpoints that only a coding CLI itself
// calls. The proxy still refuses them, but a refusal there is not the
// agent's work asking for a site, so no approver gets a card for it.
// General services (Datadog, Sentry, Statsig) stay out of this list: an
// agent may integrate them for real, and its request must reach a person.
// The CLIs' own traffic to them is switched off in the agent environment.
var cliTelemetryDomains = []string{
	"statsig.anthropic.com",
}

func isCLITelemetryHost(host string) bool {
	for _, domain := range cliTelemetryDomains {
		if host == domain || strings.HasSuffix(host, "."+domain) {
			return true
		}
	}
	return false
}

type networkDenial struct {
	OriginProof string `json:"origin_proof"`
	CrewID      string `json:"crew_id"`
	WorkspaceID string `json:"workspace_id"`
	Authority   string `json:"authority"`
	DefaultPort int    `json:"default_port"`
}

func (r *Router) recordNetworkDenial(w http.ResponseWriter, req *http.Request) {
	var d networkDenial
	if json.NewDecoder(http.MaxBytesReader(w, req.Body, 4096)).Decode(&d) != nil {
		replyError(w, 400, "Invalid network denial")
		return
	}
	if !assertInternalTokenWorkspace(w, req, d.WorkspaceID) || !assertBoundCrewWorkspaceDB(w, req, r.db, r.logger, &d.CrewID) {
		return
	}
	host, port, ok := deniedNetworkTarget(d.Authority, d.DefaultPort)
	if !ok {
		replyError(w, 400, "Invalid network destination")
		return
	}
	if isCLITelemetryHost(host) {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	tx, err := r.db.BeginTx(req.Context(), nil)
	if err != nil {
		replyInternalError(w, r.logger, "begin network denial", err)
		return
	}
	defer tx.Rollback()
	var origin *networkRequestOrigin
	key := internaltoken.DeriveAgentRunKey(r.internalToken, d.WorkspaceID, d.CrewID)
	if ws, agent, run, ok := internaltoken.VerifyNetworkDenialProof(key, d.OriginProof); ok && ws == d.WorkspaceID {
		authority, err := runauthority.Resolve(req.Context(), tx, run, agent, ws)
		if err == nil && authority.ChatID != "" {
			origin = &networkRequestOrigin{RunID: run, ChatID: authority.ChatID, AgentID: agent}
		}
	}
	id, err := recordCrewNetworkRequest(req.Context(), tx, d.WorkspaceID, d.CrewID, host, port, origin)
	if err == nil {
		err = tx.Commit()
	}
	if errors.Is(err, sql.ErrNoRows) {
		replyError(w, 404, "Crew not found")
		return
	}
	if errors.Is(err, errNetworkRequestLimit) {
		replyError(w, http.StatusTooManyRequests, "Too many open network requests for this crew")
		return
	}
	if err != nil {
		replyInternalError(w, r.logger, "record network request", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"request_id": id})
}

type networkRequestOrigin struct{ RunID, ChatID, AgentID string }

// maxOpenNetworkRequests bounds the approvers' queue for one crew. An agent
// probing many hosts still gets refused; only new cards stop appearing. Only
// requests asked for within openNetworkRequestWindow count, so hosts nobody
// approved stop blocking new requests a day after their last attempt.
const (
	maxOpenNetworkRequests   = 50
	openNetworkRequestWindow = 24 * time.Hour
)

var errNetworkRequestLimit = errors.New("too many open network requests for this crew")

func recordCrewNetworkRequest(ctx context.Context, tx *sql.Tx, workspaceID, crewID, host string, port int, origin *networkRequestOrigin) (string, error) {
	if value, p, ok := deniedNetworkTarget(host, port); !ok || value != host || p != port {
		return "", errors.New("invalid request destination")
	}
	var open int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM crew_network_requests WHERE crew_id=? AND state='pending_approval' AND last_requested_at>?
        AND NOT EXISTS(SELECT 1 FROM crew_network_requests s WHERE s.crew_id=? AND s.host=? AND s.port=? AND s.state IN ('pending_approval','pending_idle'))`, crewID, tsformat.Format(time.Now().Add(-openNetworkRequestWindow)), crewID, host, port).Scan(&open); err != nil {
		return "", err
	}
	if open >= maxOpenNetworkRequests {
		return "", errNetworkRequestLimit
	}
	now := tsformat.Format(time.Now())
	var id string
	err := tx.QueryRowContext(ctx, `INSERT INTO crew_network_requests(id,crew_id,host,port,created_at,last_requested_at)
        SELECT ?,id,?,?,?,? FROM crews WHERE id=? AND workspace_id=? AND deleted_at IS NULL
        ON CONFLICT(crew_id,host,port) WHERE state IN ('pending_approval','pending_idle')
        DO UPDATE SET attempts=attempts+1,last_requested_at=excluded.last_requested_at RETURNING id`, generateCUID(), host, port, now, now, crewID, workspaceID).Scan(&id)

	if err != nil {
		return "", err
	}
	if origin != nil {
		if origin.RunID == "" {
			return "", errors.New("missing run identity")
		}
		var bound string
		if err := tx.QueryRowContext(ctx, `SELECT a.id FROM agents a JOIN chats ch ON ch.agent_id=a.id AND ch.workspace_id=a.workspace_id WHERE ch.id=? AND a.id=? AND a.crew_id=? AND a.workspace_id=? AND a.deleted_at IS NULL`, origin.ChatID, origin.AgentID, crewID, workspaceID).Scan(&bound); err != nil {
			return "", err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO crew_network_request_runs(request_id,run_id,chat_id,agent_id) VALUES(?,?,?,?) ON CONFLICT(request_id,run_id) DO NOTHING`, id, origin.RunID, origin.ChatID, bound)
	}
	return id, err
}

type networkDecision struct{ ID, Source string }

func (h *CrewHandler) approveNetworkRequest(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Source string `json:"source"`
	}
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&body) != nil || (body.Source != "chat" && body.Source != "inbox" && body.Source != "cli") {
		replyError(w, 400, "Expected chat, inbox or cli source")
		return
	}
	h.update(w, r, &networkDecision{ID: r.PathValue("request"), Source: body.Source})
}

// Waiting is an explicit decision by the current run. An optional failed
// fetch alone must never replay work that the agent finished another way.
func (r *Router) waitForNetworkRequest(w http.ResponseWriter, req *http.Request) {
	var body struct {
		Workspace string `json:"workspace_id"`
		Crew      string `json:"crew_id"`
		Request   string `json:"request_id"`
		// Host names the refused site when the agent never saw the request
		// id: HTTP clients rarely surface headers of a refused CONNECT.
		Host string `json:"host"`
	}
	if readJSONBounded(req, &body, 4096) != nil || (body.Request == "" && body.Host == "") {
		replyError(w, 400, "Network request required")
		return
	}
	if !assertInternalTokenWorkspace(w, req, body.Workspace) || !assertBoundCrewWorkspaceDB(w, req, r.db, r.logger, &body.Crew) {
		return
	}
	key := internaltoken.DeriveAgentRunKey(r.internalToken, body.Workspace, body.Crew)
	scheme, proof, _ := strings.Cut(req.Header.Get("Authorization"), " ")
	ws, agent, run, valid := internaltoken.ValidateAgentRunToken(key, proof)
	if scheme != "Bearer" || !valid || ws != body.Workspace {
		replyError(w, 403, "Live run required")
		return
	}
	tx, err := r.db.BeginTx(req.Context(), nil)
	if err != nil {
		replyInternalError(w, r.logger, "begin network wait", err)
		return
	}
	defer tx.Rollback()
	a, err := runauthority.Resolve(req.Context(), tx, run, agent, ws)
	if err != nil || a.HumanAuthority == nil || a.TriggerMessageID == "" || a.HumanAuthority.Kind != "" {
		replyError(w, 403, "A current human chat run is required")
		return
	}
	if body.Request == "" {
		host := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(body.Host)), ".")
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		// Only a request this very run raised: the host is a lookup key,
		// never a way to attach to another run's request. Agents often name
		// the site rather than the refused host (wikipedia.org for
		// www.wikipedia.org), so a parent or child domain of a refused host
		// matches too; the exact host wins.
		id, err := runNetworkRequestForHost(req.Context(), tx, body.Crew, run, agent, host)
		body.Request = id
		if errors.Is(err, sql.ErrNoRows) {
			replyError(w, 409, refusedHostsHint(req.Context(), tx, body.Crew, run, agent, host))
			return
		}
		if err != nil {
			replyInternalError(w, r.logger, "find network request for host", err)
			return
		}
	}
	raw, err := json.Marshal(a.HumanAuthority)
	if err != nil {
		replyInternalError(w, r.logger, "encode chat authority", err)
		return
	}
	result, err := tx.ExecContext(req.Context(), `UPDATE crew_network_request_runs SET wait_authority=? WHERE request_id=? AND run_id=? AND agent_id=? AND chat_id=? AND queued_message_id IS NULL
    AND EXISTS(SELECT 1 FROM crew_network_requests q WHERE q.id=request_id AND q.crew_id=? AND q.state<>'revoked')
    AND EXISTS(SELECT 1 FROM work_attempts t JOIN work_items i ON i.id=t.work_id AND i.generation=t.generation WHERE t.run_id=? AND t.ended_at IS NULL AND i.workspace_id=? AND i.crew_id=? AND i.agent_id=? AND i.session_id=? AND i.source='chat' AND i.domain_kind='host_chat_turn' AND i.source_ref=? AND i.authorized_by_user_id=? AND i.state IN ('starting','running'))`, string(raw), body.Request, run, agent, a.ChatID, body.Crew, run, ws, body.Crew, agent, a.ChatID, a.TriggerMessageID, a.HumanAuthority.UserID)
	if err != nil {
		replyInternalError(w, r.logger, "record network wait", err)
		return
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		replyError(w, 409, "Request is unavailable for this run")
		return
	}
	if err := tx.Commit(); err != nil {
		replyInternalError(w, r.logger, "commit network wait", err)
		return
	}
	writeJSON(w, 200, map[string]string{"state": "waiting_for_network", "instruction": "Finish this attempt. A new chat turn can continue after the host becomes available."})
}

func recordNetworkApprovals(ctx context.Context, tx *sql.Tx, crew, workspace, actor, source, oldMode string, oldDomains []string, mode string, domains []string, decision *networkDecision) error {
	before, after := egressallow.NewDomainAllowlist(oldDomains), egressallow.NewDomainAllowlist(domains)
	rows, err := tx.QueryContext(ctx, `SELECT id,host FROM crew_network_requests WHERE crew_id=? AND state='pending_approval'`, crew)
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var id, host string
		if err := rows.Scan(&id, &host); err != nil {
			rows.Close()
			return err
		}
		newlyAllowed := oldMode != "free" && !before.IsAllowed(host) && (mode == "free" || after.IsAllowed(host))
		if newlyAllowed || (decision != nil && decision.ID == id) {
			ids = append(ids, id)
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	endpoint := "crew_settings"
	if decision != nil {
		endpoint = "request_approval"
	}
	for _, id := range ids {
		_, err := tx.ExecContext(ctx, `UPDATE crew_network_requests SET approved_by=?,
			approved_role=(SELECT role FROM workspace_members WHERE user_id=? AND workspace_id=?),
			approved_source=?, client_reported_surface=?, approved_at=strftime('%Y-%m-%dT%H:%M:%fZ','now'),
			approved_grant=(SELECT g.id FROM live_access_grants g JOIN workspace_members wm ON wm.id=g.member_id WHERE wm.user_id=? AND wm.workspace_id=? AND wm.role='MANAGER' AND g.crew_id=? AND g.resource_kind='crew' AND g.operation='manage' LIMIT 1),
			state=CASE WHEN (SELECT network_apply_state FROM crews WHERE id=?)='active' THEN 'active' ELSE 'pending_idle' END,
			policy_revision=(SELECT network_policy_revision FROM crews WHERE id=?) WHERE id=?`, actor, actor, workspace, endpoint, source, actor, workspace, crew, crew, crew, id)
		if err != nil {
			return err
		}
	}
	return nil
}

// runNetworkRequestForHost finds the request this run raised for host: the
// exact host first, else a parent or child domain of a refused host (a bare
// top-level name such as "org" matches nothing but itself).
func runNetworkRequestForHost(ctx context.Context, tx *sql.Tx, crew, run, agent, host string) (string, error) {
	var id string
	err := tx.QueryRowContext(ctx, `SELECT q.id FROM crew_network_requests q JOIN crew_network_request_runs o ON o.request_id=q.id
        WHERE q.crew_id=? AND o.run_id=? AND o.agent_id=? AND q.state<>'revoked'
          AND (q.host=? OR (instr(?,'.')>0 AND (substr(q.host,-length(?)-1)='.'||? OR substr(?,-length(q.host)-1)='.'||q.host)))
        ORDER BY q.host=? DESC,q.last_requested_at DESC,q.id LIMIT 1`, crew, run, agent, host, host, host, host, host, host).Scan(&id)
	return id, err
}

// refusedHostsHint tells an agent that named the wrong host which hosts this
// run was refused, so its next attempt can name one of them.
func refusedHostsHint(ctx context.Context, tx *sql.Tx, crew, run, agent, host string) string {
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT q.host FROM crew_network_requests q JOIN crew_network_request_runs o ON o.request_id=q.id
        WHERE q.crew_id=? AND o.run_id=? AND o.agent_id=? AND q.state<>'revoked' ORDER BY q.host LIMIT 10`, crew, run, agent)
	if err != nil {
		return "Request is unavailable for this run"
	}
	defer rows.Close()
	var hosts []string
	for rows.Next() {
		var h string
		if rows.Scan(&h) == nil {
			hosts = append(hosts, h)
		}
	}
	if len(hosts) == 0 {
		return "Request is unavailable for this run: the proxy refused no host in this run"
	}
	return fmt.Sprintf("Request is unavailable for this run: %s was not refused here; refused hosts: %s", host, strings.Join(hosts, ", "))
}
