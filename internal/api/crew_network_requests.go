package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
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

type networkDenial struct {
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
	tx, err := r.db.BeginTx(req.Context(), nil)
	if err != nil {
		replyInternalError(w, r.logger, "begin network denial", err)
		return
	}
	defer tx.Rollback()
	id, err := recordCrewNetworkRequest(req.Context(), tx, d.WorkspaceID, d.CrewID, host, port, nil)
	if err == nil {
		err = tx.Commit()
	}
	if errors.Is(err, sql.ErrNoRows) {
		replyError(w, 404, "Crew not found")
		return
	}
	if err != nil {
		replyInternalError(w, r.logger, "record network request", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"request_id": id})
}

type networkRequestOrigin struct{ RunID, ChatID, AgentID string }

func recordCrewNetworkRequest(ctx context.Context, tx *sql.Tx, workspaceID, crewID, host string, port int, origin *networkRequestOrigin) (string, error) {
	if value, p, ok := deniedNetworkTarget(host, port); !ok || value != host || p != port {
		return "", errors.New("invalid request destination")
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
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
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&body) != nil || (body.Source != "chat" && body.Source != "inbox") {
		replyError(w, 400, "Expected chat or inbox source")
		return
	}
	h.update(w, r, &networkDecision{ID: r.PathValue("request"), Source: body.Source})
}
