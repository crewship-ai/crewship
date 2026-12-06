package api

import (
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
	now := time.Now().UTC().Format(time.RFC3339Nano)
	var id string
	err := r.db.QueryRowContext(req.Context(), `INSERT INTO crew_network_requests(id,crew_id,host,port,created_at,last_requested_at)
        SELECT ?,id,?,?,?,? FROM crews WHERE id=? AND workspace_id=? AND deleted_at IS NULL
        ON CONFLICT(crew_id,host,port) WHERE state IN ('pending_approval','pending_idle')
        DO UPDATE SET attempts=attempts+1,last_requested_at=excluded.last_requested_at RETURNING id`, generateCUID(), host, port, now, now, d.CrewID, d.WorkspaceID).Scan(&id)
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
