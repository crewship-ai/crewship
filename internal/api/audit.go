package api

import (
	"database/sql"
	"log/slog"
	"math"
	"net/http"
	"strconv"
)

// AuditHandler provides endpoints for querying the workspace audit log.
type AuditHandler struct {
	db     *sql.DB
	logger *slog.Logger
}

// NewAuditHandler creates an AuditHandler with the given database and logger.
func NewAuditHandler(db *sql.DB, logger *slog.Logger) *AuditHandler {
	return &AuditHandler{db: db, logger: logger}
}

type auditResponse struct {
	ID          string  `json:"id"`
	WorkspaceID string  `json:"workspace_id"`
	UserID      *string `json:"user_id"`
	Action      string  `json:"action"`
	EntityType  string  `json:"entity_type"`
	EntityID    *string `json:"entity_id"`
	Metadata    *string `json:"metadata"`
	IPAddress   *string `json:"ip_address"`
	UserAgent   *string `json:"user_agent"`
	CreatedAt   string  `json:"created_at"`
	UserEmail   *string `json:"user_email,omitempty"`
	UserName    *string `json:"user_name,omitempty"`
	// EntityName is the display name of the row's target, resolved per
	// entity_type because entity_id is polymorphic. Null when the target has
	// no name to give (a backup path, a hard-deleted row) — the reader falls
	// back to the id, which is still better than a wrong name.
	EntityName *string `json:"entity_name,omitempty"`
}

// auditEntityNameExpr resolves the name of whatever a row points at.
//
// entity_id is polymorphic — one column addressing agents, crews,
// credentials, members, workspaces and a few things that are not rows at all
// (a backup path, an encryption-key version) — so this is a CASE over the
// type rather than a join. Deliberately NOT filtered on deleted_at: "who
// deleted Riley" is asked after Riley is gone, and a blank name there is the
// one place the log has to keep speaking.
//
// UPPER() because the existing call sites disagree on casing: the agent
// handlers write "AGENT", the backup and connector ones write lower-case. A
// lookup that depends on which caller happened to run is not a lookup.
const auditEntityNameExpr = `
	CASE UPPER(a.entity_type)
		WHEN 'AGENT'      THEN (SELECT name  FROM agents      WHERE id = a.entity_id)
		WHEN 'CREW'       THEN (SELECT name  FROM crews       WHERE id = a.entity_id)
		WHEN 'CREDENTIAL' THEN (SELECT name  FROM credentials WHERE id = a.entity_id)
		WHEN 'WORKSPACE'  THEN (SELECT name  FROM workspaces  WHERE id = a.entity_id)
		WHEN 'WORKSPACEMEMBER' THEN (SELECT email FROM users  WHERE id = a.entity_id)
		WHEN 'USER'       THEN (SELECT email FROM users       WHERE id = a.entity_id)
	END AS entity_name`

// auditMetadataExpr is a row's metadata. The row of a document made from
// another one says so only to who would see the rows of that other one: a
// private one belongs to its owner and the workspace OWNER, and of one that is
// gone nobody can tell. Its two arguments are both the reader.
const auditMetadataExpr = `
	CASE WHEN json_valid(a.metadata) THEN
		CASE WHEN json_extract(a.metadata,'$.made_from_page_id') IS NULL OR EXISTS(SELECT 1 FROM pages s
			WHERE s.id=json_extract(a.metadata,'$.made_from_page_id') AND s.workspace_id=a.workspace_id AND (s.private_audience=0 OR s.owner_user_id=?
				OR EXISTS(SELECT 1 FROM workspace_members am WHERE am.workspace_id=s.workspace_id AND am.user_id=? AND am.role='OWNER')))
		THEN a.metadata
		ELSE json_remove(a.metadata,'$.made_from_page_id','$.made_from_version','$.made_from_check') END
	ELSE a.metadata END`

type auditListResponse struct {
	Data       []auditResponse `json:"data"`
	Pagination pagination      `json:"pagination"`
}

// List returns a paginated list of audit log entries for the workspace.
// GET /api/v1/audit — supports filtering by action, entity_type, entity_id, user_id, and date range.
func (h *AuditHandler) List(w http.ResponseWriter, r *http.Request) {
	workspaceID := WorkspaceIDFromContext(r.Context())
	role := RoleFromContext(r.Context())

	if !canRole(role, "manage") {
		replyError(w, http.StatusForbidden, "Forbidden")
		return
	}

	// Which trail to read. The tables stay separate — the keeper ledger is
	// append-only by design and merging it into a general log would weaken
	// exactly the guarantee it exists for — but an operator asking "what
	// happened here" should not have to know there are four of them.
	source := r.URL.Query().Get("source")
	if source == "" {
		source = auditSourceWorkspace
	}
	if _, ok := auditSourceQueries[source]; !ok {
		writeProblem(w, r, http.StatusBadRequest,
			"source must be one of: workspace, crews, credentials, keeper")
		return
	}

	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	if page < 1 {
		page = 1
	}
	// Upper-clamp page before the (page-1)*limit multiply: an unbounded page
	// can overflow a signed int to a negative offset, confusing pagination.
	const maxPage = 1_000_000
	if page > maxPage {
		page = maxPage
	}
	// Page-based: the ?offset param is ignored; offset derives from ?page.
	limit, _ := parsePagination(r, 50, 100)
	offset := (page - 1) * limit
	if offset < 0 {
		offset = 0
	}

	action := r.URL.Query().Get("action")
	entityType := r.URL.Query().Get("entity_type")
	entityID := r.URL.Query().Get("entity_id")
	userID := r.URL.Query().Get("user_id")
	dateFrom := r.URL.Query().Get("date_from")
	dateTo := r.URL.Query().Get("date_to")
	search := r.URL.Query().Get("search")

	if source != auditSourceWorkspace {
		h.listAlternateSource(w, r, source, workspaceID, page, limit, offset, dateFrom, dateTo)
		return
	}

	// The count query also joins `users` so the `search` filter (which
	// references u.email / u.full_name) can reuse the same clauses without
	// diverging. LEFT JOIN keeps rows where user_id is NULL (system events).
	query := `
		SELECT a.id, a.workspace_id, a.user_id, a.action, a.entity_type, a.entity_id,
			` + auditMetadataExpr + `, a.ip_address, a.user_agent, a.created_at,
			u.email, u.full_name,
			` + auditEntityNameExpr + `
		FROM audit_logs a
		LEFT JOIN users u ON u.id = a.user_id
		WHERE a.workspace_id = ?`
	countQuery := `
		SELECT COUNT(*) FROM audit_logs a
		LEFT JOIN users u ON u.id = a.user_id
		WHERE a.workspace_id = ?`
	actorID := privateAudienceActorID(r.Context())
	args := []interface{}{actorID, actorID, workspaceID}
	countArgs := []interface{}{workspaceID}

	// Private artifact audit rows must not become a catalog for other roles.
	privateFilter := ` AND NOT EXISTS(SELECT 1 FROM pages p WHERE p.id=a.entity_id AND p.workspace_id=a.workspace_id AND p.private_audience=1 AND p.owner_user_id<>? AND NOT EXISTS(SELECT 1 FROM workspace_members am WHERE am.workspace_id=p.workspace_id AND am.user_id=? AND am.role='OWNER'))`
	// The page of an audited deletion or archiving may be gone; the record says
	// it was private.
	privateFilter += ` AND NOT (a.action IN ('` + auditActionWorkspaceAdminArtifactDelete + `','` + auditActionPageArchived + `','` + auditActionPageUnarchived + `') AND json_extract(a.metadata,'$.private_audience')=1 AND json_extract(a.metadata,'$.owner_user_id')<>? AND NOT EXISTS(SELECT 1 FROM workspace_members am WHERE am.workspace_id=a.workspace_id AND am.user_id=? AND am.role='OWNER'))`
	query += privateFilter
	countQuery += privateFilter
	args = append(args, actorID, actorID, actorID, actorID)
	countArgs = append(countArgs, actorID, actorID, actorID, actorID)

	if action != "" {
		query += " AND a.action = ?"
		countQuery += " AND a.action = ?"
		args = append(args, action)
		countArgs = append(countArgs, action)
	}
	if entityType != "" {
		query += " AND a.entity_type = ?"
		countQuery += " AND a.entity_type = ?"
		args = append(args, entityType)
		countArgs = append(countArgs, entityType)
	}
	if entityID != "" {
		query += " AND a.entity_id = ?"
		countQuery += " AND a.entity_id = ?"
		args = append(args, entityID)
		countArgs = append(countArgs, entityID)
	}
	if userID != "" {
		query += " AND a.user_id = ?"
		countQuery += " AND a.user_id = ?"
		args = append(args, userID)
		countArgs = append(countArgs, userID)
	}
	if dateFrom != "" {
		query += " AND a.created_at >= ?"
		countQuery += " AND a.created_at >= ?"
		args = append(args, dateFrom)
		countArgs = append(countArgs, dateFrom)
	}
	if dateTo != "" {
		query += " AND a.created_at <= ?"
		countQuery += " AND a.created_at <= ?"
		args = append(args, dateTo)
		countArgs = append(countArgs, dateTo)
	}
	if search != "" {
		// Case-insensitive LIKE across action, entity_type, and the joined
		// user's email + full name. SQLite LIKE is case-insensitive for ASCII
		// by default, which is fine for these fields.
		pattern := "%" + search + "%"
		clause := " AND (a.action LIKE ? OR a.entity_type LIKE ? OR u.email LIKE ? OR u.full_name LIKE ?)"
		query += clause
		countQuery += clause
		args = append(args, pattern, pattern, pattern, pattern)
		countArgs = append(countArgs, pattern, pattern, pattern, pattern)
	}

	query += " ORDER BY a.created_at DESC LIMIT ? OFFSET ?"
	args = append(args, limit, offset)

	rows, err := h.db.QueryContext(r.Context(), query, args...)
	if err != nil {
		replyInternalError(w, h.logger, "list audit logs", err)
		return
	}
	defer rows.Close()

	var result []auditResponse
	for rows.Next() {
		var a auditResponse
		if err := rows.Scan(&a.ID, &a.WorkspaceID, &a.UserID, &a.Action,
			&a.EntityType, &a.EntityID, &a.Metadata, &a.IPAddress,
			&a.UserAgent, &a.CreatedAt, &a.UserEmail, &a.UserName, &a.EntityName); err != nil {
			replyInternalError(w, h.logger, "scan audit log", err)
			return
		}
		result = append(result, a)
	}
	if err := rows.Err(); err != nil {
		replyInternalError(w, h.logger, "rows iteration (audit logs)", err)
		return
	}
	if result == nil {
		result = []auditResponse{}
	}

	var total int
	if err := h.db.QueryRowContext(r.Context(), countQuery, countArgs...).Scan(&total); err != nil {
		replyInternalError(w, h.logger, "count audit logs", err)
		return
	}

	writeJSON(w, http.StatusOK, auditListResponse{
		Data: result,
		Pagination: pagination{
			Page:       page,
			Limit:      limit,
			Total:      total,
			TotalPages: int(math.Ceil(float64(total) / float64(limit))),
		},
	})
}
