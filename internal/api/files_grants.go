package api

import (
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/files/authz"
)

// Crew file grants: explicit access for one person to one file or folder of a
// crew, and everything beneath it (docs/specs/crew-files.md). Granting needs
// Share on the item, which crew managers have. A grant never lifts a person
// above their workspace role, never opens a chat's attachments or run
// records to someone outside that chat, and shows the grantee only the item:
// no siblings, no names of the folders above it.

type fileGrantView struct {
	ID        string  `json:"id"`
	Path      string  `json:"path"`
	UserID    string  `json:"user_id"`
	Email     string  `json:"email,omitempty"`
	Name      string  `json:"name,omitempty"`
	Level     string  `json:"level"`
	CreatedBy *string `json:"created_by,omitempty"`
	CreatedAt string  `json:"created_at"`
	ExpiresAt *string `json:"expires_at,omitempty"`
}

// CrewFileGrants serves GET /api/v1/crews/{crewId}/files/grants?path=…: who
// holds a grant on the item or beneath it. Without a path, every grant of the
// crew, for those who may share at the crew's places.
func (h *ProxyHandler) CrewFileGrants(w http.ResponseWriter, r *http.Request) {
	crewID := r.PathValue("crewId")
	_, key, ok := h.fileGrantGate(w, r, crewID, r.URL.Query().Get("path"))
	if !ok {
		return
	}
	query := `SELECT g.id, g.storage_key, g.user_id, COALESCE(u.email, ''), COALESCE(u.full_name, ''), g.level, g.created_by, g.created_at, g.expires_at
		FROM crew_file_grants g LEFT JOIN users u ON u.id = g.user_id
		WHERE g.crew_id = ? AND g.workspace_id = ?`
	args := []any{crewID, WorkspaceIDFromContext(r.Context())}
	if key != "" {
		query += ` AND (g.storage_key = ? OR g.storage_key LIKE ? ESCAPE '\')`
		args = append(args, key, escapeLike(key)+"/%")
	}
	query += ` ORDER BY g.storage_key, g.created_at`
	rows, err := h.db.QueryContext(r.Context(), query, args...)
	if err != nil {
		replyInternalError(w, h.logger, "list crew file grants", err)
		return
	}
	defer rows.Close()
	out := []fileGrantView{}
	for rows.Next() {
		var g fileGrantView
		var createdBy, expires sql.NullString
		if err := rows.Scan(&g.ID, &g.Path, &g.UserID, &g.Email, &g.Name, &g.Level, &createdBy, &g.CreatedAt, &expires); err != nil {
			replyInternalError(w, h.logger, "scan crew file grant", err)
			return
		}
		if createdBy.Valid {
			g.CreatedBy = &createdBy.String
		}
		if expires.Valid {
			g.ExpiresAt = &expires.String
		}
		out = append(out, g)
	}
	if err := rows.Err(); err != nil {
		replyInternalError(w, h.logger, "list crew file grants", err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// CreateCrewFileGrant serves POST /api/v1/crews/{crewId}/files/grants with
// {"path", "user_id", "level", "expires_at"?}. A repeated grant for the same
// person and item replaces the level and expiry.
func (h *ProxyHandler) CreateCrewFileGrant(w http.ResponseWriter, r *http.Request) {
	crewID := r.PathValue("crewId")
	var body struct {
		Path      string `json:"path"`
		UserID    string `json:"user_id"`
		Level     string `json:"level"`
		ExpiresAt string `json:"expires_at"`
	}
	if err := readJSON(r, &body); err != nil {
		replyError(w, http.StatusBadRequest, "Invalid request body")
		return
	}
	if strings.TrimSpace(body.Path) == "" {
		replyError(w, http.StatusBadRequest, "path is required")
		return
	}
	level := authz.ParseLevel(body.Level)
	if level == authz.None {
		replyError(w, http.StatusBadRequest, "level must be viewer, editor or manager")
		return
	}
	var expires any
	if body.ExpiresAt != "" {
		t, err := time.Parse(time.RFC3339, body.ExpiresAt)
		if err != nil || !t.After(time.Now()) {
			replyError(w, http.StatusBadRequest, "expires_at must be a future RFC 3339 time")
			return
		}
		expires = t.UTC().Format(time.RFC3339Nano)
	}
	_, key, ok := h.fileGrantGate(w, r, crewID, body.Path)
	if !ok {
		return
	}
	if key == "" {
		replyError(w, http.StatusBadRequest, "path is required")
		return
	}
	ws := WorkspaceIDFromContext(r.Context())
	var memberRole string
	err := h.db.QueryRowContext(r.Context(),
		`SELECT role FROM workspace_members WHERE workspace_id = ? AND user_id = ?`, ws, body.UserID).Scan(&memberRole)
	if errors.Is(err, sql.ErrNoRows) {
		replyError(w, http.StatusBadRequest, "That person is not a member of this workspace")
		return
	}
	if err != nil {
		replyInternalError(w, h.logger, "grant member lookup", err)
		return
	}
	var createdBy any
	if u := UserFromContext(r.Context()); u != nil {
		createdBy = u.ID
	}
	id := generateCUID()
	_, err = h.db.ExecContext(r.Context(),
		`INSERT INTO crew_file_grants (id, workspace_id, crew_id, user_id, storage_key, level, created_by, expires_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT (crew_id, user_id, storage_key) DO UPDATE SET level = excluded.level, expires_at = excluded.expires_at, created_by = excluded.created_by`,
		id, ws, crewID, body.UserID, key, level.String(), createdBy, expires)
	if err != nil {
		replyInternalError(w, h.logger, "create crew file grant", err)
		return
	}
	effective := authz.PersonLevel(authz.Principal{Kind: authz.Person, WorkspaceRole: memberRole, Grant: level})
	writeJSON(w, http.StatusCreated, map[string]any{
		"path": key, "user_id": body.UserID, "level": level.String(),
		// What the grant gives once the person's workspace role caps it.
		"effective_level": effective.String(),
	})
}

// DeleteCrewFileGrant serves DELETE /api/v1/crews/{crewId}/files/grants/{grantId}.
func (h *ProxyHandler) DeleteCrewFileGrant(w http.ResponseWriter, r *http.Request) {
	crewID := r.PathValue("crewId")
	var key string
	err := h.db.QueryRowContext(r.Context(),
		`SELECT storage_key FROM crew_file_grants WHERE id = ? AND crew_id = ? AND workspace_id = ?`,
		r.PathValue("grantId"), crewID, WorkspaceIDFromContext(r.Context())).Scan(&key)
	if errors.Is(err, sql.ErrNoRows) {
		replyError(w, http.StatusNotFound, "Grant not found")
		return
	}
	if err != nil {
		replyInternalError(w, h.logger, "find crew file grant", err)
		return
	}
	if _, _, ok := h.fileGrantGateKey(w, r, crewID, key); !ok {
		return
	}
	if _, err := h.db.ExecContext(r.Context(), `DELETE FROM crew_file_grants WHERE id = ?`, r.PathValue("grantId")); err != nil {
		replyInternalError(w, h.logger, "delete crew file grant", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// SharedCrewFiles serves GET /api/v1/crews/{crewId}/files/shared-with-me:
// the items the caller holds a grant on, the entry points of someone who
// reaches the crew through grants alone.
func (h *ProxyHandler) SharedCrewFiles(w http.ResponseWriter, r *http.Request) {
	crewID := r.PathValue("crewId")
	found, err := crewExists(r.Context(), h.db, crewID, WorkspaceIDFromContext(r.Context()))
	if err != nil {
		replyInternalError(w, h.logger, "crew exists check", err)
		return
	}
	if !found {
		replyError(w, http.StatusNotFound, "Crew not found")
		return
	}
	fa, err := loadFileAccess(r, h.db, crewID)
	if err != nil {
		replyInternalError(w, h.logger, "load crew file access", err)
		return
	}
	out := []map[string]any{}
	for _, g := range fa.grants {
		acts, pl, err := fa.actions(g.key, true)
		if err != nil {
			replyInternalError(w, h.logger, "crew file grant actions", err)
			return
		}
		if !containsAction(acts, authz.Read) {
			continue
		}
		names := make([]string, len(acts))
		for i, a := range acts {
			names[i] = string(a)
		}
		name := g.key
		if i := strings.LastIndex(name, "/"); i >= 0 {
			name = name[i+1:]
		}
		out = append(out, map[string]any{
			"id": fileItemID(crewID, g.key), "path": g.key, "name": name,
			"place": string(pl.Kind), "level": g.level.String(), "actions": names,
		})
	}
	writeJSON(w, http.StatusOK, out)
}

// fileGrantGate checks the crew and that the caller may share at path (a
// content-route path, "<crewId>/…" or "shared/…"); an empty path asks about
// the crew as a whole, which only workspace OWNERs and ADMINs and crew
// managers may list.
func (h *ProxyHandler) fileGrantGate(w http.ResponseWriter, r *http.Request, crewID, p string) (*fileAccess, string, bool) {
	if p == "" {
		return h.fileGrantGateKey(w, r, crewID, "")
	}
	clean, ok := normalizeRequestPath(p)
	if !ok {
		replyError(w, http.StatusBadRequest, "Invalid file path")
		return nil, "", false
	}
	return h.fileGrantGateKey(w, r, crewID, contentKey(crewID, clean))
}

func (h *ProxyHandler) fileGrantGateKey(w http.ResponseWriter, r *http.Request, crewID, key string) (*fileAccess, string, bool) {
	found, err := crewExists(r.Context(), h.db, crewID, WorkspaceIDFromContext(r.Context()))
	if err != nil {
		replyInternalError(w, h.logger, "crew exists check", err)
		return nil, "", false
	}
	if !found {
		replyError(w, http.StatusNotFound, "Crew not found")
		return nil, "", false
	}
	fa, ok := requireFileReach(w, r, h.db, crewID)
	if !ok {
		return nil, "", false
	}
	if key == "" {
		if authz.PersonLevel(fa.principal(crewID)) < authz.Manager || fa.grantOnly() {
			replyCode(w, http.StatusForbidden, authz.CodeManagerOnly, "Only a crew manager can do this.")
			return nil, "", false
		}
		return fa, "", true
	}
	if authz.Classify(crewID, key).Kind == authz.Outside {
		replyError(w, http.StatusBadRequest, "Invalid file path")
		return nil, "", false
	}
	if !fa.require(w, authz.Share, key, true) {
		return nil, "", false
	}
	return fa, key, true
}

// escapeLike escapes LIKE wildcards with a backslash.
func escapeLike(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}
