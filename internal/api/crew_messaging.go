package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/safepath"
)

// CrewMessagingHandler handles cross-crew messaging and file sharing.
// All requests come from sidecar (internal auth via X-Internal-Token).
type CrewMessagingHandler struct {
	db          *sql.DB
	storagePath string // base path for crew file storage
	logger      *slog.Logger
}

// NewCrewMessagingHandler creates a CrewMessagingHandler with the given database, storage path, and logger.
func NewCrewMessagingHandler(db *sql.DB, storagePath string, logger *slog.Logger) *CrewMessagingHandler {
	return &CrewMessagingHandler{db: db, storagePath: storagePath, logger: logger}
}

// --- Messages ---

type sendMessageRequest struct {
	FromCrewID  string          `json:"from_crew_id"`
	ToCrewID    string          `json:"to_crew_id"`
	FromAgentID string          `json:"from_agent_id"`
	WorkspaceID string          `json:"workspace_id"`
	Content     string          `json:"content"`
	Metadata    json.RawMessage `json:"metadata,omitempty"`
}

type messageResponse struct {
	ID          string           `json:"id"`
	FromCrewID  string           `json:"from_crew_id"`
	ToCrewID    string           `json:"to_crew_id"`
	FromAgentID string           `json:"from_agent_id,omitempty"`
	Content     string           `json:"content"`
	Metadata    *json.RawMessage `json:"metadata,omitempty"`
	DeliveredAt *string          `json:"delivered_at,omitempty"`
	CreatedAt   string           `json:"created_at"`
}

// SendMessage handles POST /api/v1/internal/crew-messages
func (h *CrewMessagingHandler) SendMessage(w http.ResponseWriter, r *http.Request) {
	var req sendMessageRequest
	// /api/v1/internal/* bypasses the global BodyCap, so bound the body here.
	// Content may legitimately be up to 1 MiB (checked below); cap the whole
	// body at 2 MiB so a valid near-1 MiB message plus metadata still decodes
	// and hits the friendly "content too large" path rather than a raw cutoff.
	r.Body = http.MaxBytesReader(w, r.Body, 2<<20)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		replyError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	if req.FromCrewID == "" || req.ToCrewID == "" || req.Content == "" || req.WorkspaceID == "" {
		replyError(w, http.StatusBadRequest, "from_crew_id, to_crew_id, workspace_id, and content are required")
		return
	}

	if len(req.Content) > 1<<20 { // 1MB max message size
		replyError(w, http.StatusBadRequest, "content too large (max 1MB)")
		return
	}

	// PR-F24 R-2: a bound token may only message between crews of its
	// own workspace.
	if !h.assertBoundCrewWorkspace(w, r, req.FromCrewID, req.ToCrewID) {
		return
	}

	// #1186: a crew-bound (crwv1) token may only send AS its own crew —
	// from_crew_id is the sender attribution, so a compromised crew-A
	// sidecar must not impersonate sibling crew B (whose connections it
	// would then message through). to_crew_id is the recipient and stays
	// legitimately foreign; the workspace-membership check above covers it.
	if !assertBoundCrewWorkspaceDB(w, r, h.db, h.logger, &req.FromCrewID) {
		return
	}

	// Verify the from_crew actually belongs to the claimed workspace.
	actualWSID := h.resolveWorkspaceID(r.Context(), req.FromCrewID)
	if actualWSID == "" || actualWSID != req.WorkspaceID {
		replyError(w, http.StatusForbidden, "crew does not belong to the specified workspace")
		return
	}

	// Validate connection exists and direction permits this message.
	allowed, err := h.canCommunicate(r, req.FromCrewID, req.ToCrewID)
	if err != nil {
		h.logger.Error("check crew connection", "error", err)
		replyError(w, http.StatusInternalServerError, "internal error")
		return
	}
	if !allowed {
		replyError(w, http.StatusForbidden, "no active connection from source to target crew")
		return
	}

	id := generateCUID()
	now := time.Now().UTC().Format(time.RFC3339)

	var metadataStr *string
	if req.Metadata != nil {
		s := string(req.Metadata)
		metadataStr = &s
	}

	_, err = h.db.ExecContext(r.Context(), `
		INSERT INTO crew_messages (id, workspace_id, from_crew_id, to_crew_id, from_agent_id, content, metadata, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		id, req.WorkspaceID, req.FromCrewID, req.ToCrewID, req.FromAgentID, req.Content, metadataStr, now)
	if err != nil {
		h.logger.Error("insert crew message", "error", err)
		replyError(w, http.StatusInternalServerError, "failed to store message")
		return
	}

	// Audit log
	h.logAudit(r, req.WorkspaceID, "message_sent", req.FromCrewID, req.ToCrewID, req.FromAgentID, map[string]string{
		"message_id":     id,
		"content_length": strconv.Itoa(len(req.Content)),
	})

	writeJSON(w, http.StatusCreated, messageResponse{
		ID:          id,
		FromCrewID:  req.FromCrewID,
		ToCrewID:    req.ToCrewID,
		FromAgentID: req.FromAgentID,
		Content:     req.Content,
		Metadata:    ptrRawJSON(req.Metadata),
		CreatedAt:   now,
	})
}

// ListMessages handles GET /api/v1/internal/crew-messages
// Query params: crew_id (required), direction=incoming|outgoing|all, limit, since
func (h *CrewMessagingHandler) ListMessages(w http.ResponseWriter, r *http.Request) {
	crewID := r.URL.Query().Get("crew_id")
	if crewID == "" {
		replyError(w, http.StatusBadRequest, "crew_id is required")
		return
	}

	direction := r.URL.Query().Get("direction")
	if direction == "" {
		direction = "incoming"
	}

	limit := 50
	if l := r.URL.Query().Get("limit"); l != "" {
		fmt.Sscanf(l, "%d", &limit)
	}
	if limit < 1 || limit > 200 {
		limit = 50
	}

	since := r.URL.Query().Get("since")             // RFC3339 timestamp
	peerCrewID := r.URL.Query().Get("peer_crew_id") // optional: filter to specific peer

	// PR-F24 R-2: a bound token may only list mailboxes of crews in its
	// own workspace (the peer filter included).
	if !h.assertBoundCrewWorkspace(w, r, crewID, peerCrewID) {
		return
	}
	// A crew reads its own mailbox only.
	if !assertBoundCrewWorkspaceDB(w, r, h.db, h.logger, &crewID) {
		return
	}

	var query string
	var args []interface{}

	cols := `id, workspace_id, from_crew_id, to_crew_id, from_agent_id, content, metadata, delivered_at, created_at`

	switch direction {
	case "outgoing":
		query = `SELECT ` + cols + ` FROM crew_messages WHERE from_crew_id = ?`
		args = []interface{}{crewID}
	case "all":
		query = `SELECT ` + cols + ` FROM crew_messages WHERE (from_crew_id = ? OR to_crew_id = ?)`
		args = []interface{}{crewID, crewID}
	default: // "incoming"
		query = `SELECT ` + cols + ` FROM crew_messages WHERE to_crew_id = ?`
		args = []interface{}{crewID}
	}

	// Filter to a specific peer crew (scopes messages to one connection).
	if peerCrewID != "" {
		query += " AND (from_crew_id = ? OR to_crew_id = ?)"
		args = append(args, peerCrewID, peerCrewID)
	}

	if since != "" {
		query += " AND created_at > ?"
		args = append(args, since)
	}

	query += " ORDER BY created_at DESC LIMIT ?"
	args = append(args, limit)

	rows, err := h.db.QueryContext(r.Context(), query, args...)
	if err != nil {
		h.logger.Error("list crew messages", "error", err)
		replyError(w, http.StatusInternalServerError, "internal error")
		return
	}
	defer rows.Close()

	var messages []messageResponse
	for rows.Next() {
		var m messageResponse
		var wsID string
		var metadata, deliveredAt, fromAgent sql.NullString
		if err := rows.Scan(&m.ID, &wsID, &m.FromCrewID, &m.ToCrewID, &fromAgent, &m.Content, &metadata, &deliveredAt, &m.CreatedAt); err != nil {
			h.logger.Error("scan crew message", "error", err)
			continue
		}
		if fromAgent.Valid {
			m.FromAgentID = fromAgent.String
		}
		if metadata.Valid {
			raw := json.RawMessage(metadata.String)
			m.Metadata = &raw
		}
		if deliveredAt.Valid {
			m.DeliveredAt = &deliveredAt.String
		}
		messages = append(messages, m)
	}
	if messages == nil {
		messages = []messageResponse{}
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{"data": messages})
}

// --- Files ---

// ReadFile handles GET /api/v1/internal/crew-files/{crewId}
// Query params: path (required), requester_crew_id (required)
func (h *CrewMessagingHandler) ReadFile(w http.ResponseWriter, r *http.Request) {
	targetCrewID := r.PathValue("crewId")
	filePath := r.URL.Query().Get("path")
	requesterCrewID := r.URL.Query().Get("requester_crew_id")

	if targetCrewID == "" || filePath == "" || requesterCrewID == "" {
		replyError(w, http.StatusBadRequest, "crewId, path, and requester_crew_id are required")
		return
	}

	// PR-F24 R-2: a bound token may only touch shared files of crews in
	// its own workspace.
	if !h.assertBoundCrewWorkspace(w, r, requesterCrewID, targetCrewID) {
		return
	}
	// The requester is an identity, not a free choice of which peer's grants
	// to use. The target remains legitimately foreign for cross-crew sharing.
	if !assertBoundCrewWorkspaceDB(w, r, h.db, h.logger, &requesterCrewID) {
		return
	}

	// Validate the directed shared-file permission.
	allowed, err := h.canAccessSharedFiles(r, requesterCrewID, targetCrewID, false)
	if err != nil {
		h.logger.Error("check crew connection for file read", "error", err)
		replyError(w, http.StatusInternalServerError, "internal error")
		return
	}
	if !allowed {
		replyError(w, http.StatusForbidden, h.sharedFilesRefusal(r.Context(), requesterCrewID, targetCrewID, false))
		return
	}

	// Resolve workspace_id for audit logging.
	workspaceID := h.resolveWorkspaceID(r.Context(), targetCrewID)

	// Validate and resolve path within crew shared directory.
	target, pathErr := h.resolveCrewSharedPath(targetCrewID, filePath, false)
	defer target.Close()
	if pathErr != "" {
		status := http.StatusBadRequest
		switch pathErr {
		case "file not found":
			status = http.StatusNotFound
		case "internal error":
			status = http.StatusInternalServerError
		}
		writeJSON(w, status, map[string]string{"error": pathErr})
		return
	}

	info, err := target.root.Stat(target.rel)
	if err != nil {
		if os.IsNotExist(err) {
			replyError(w, http.StatusNotFound, "file not found")
			return
		}
		h.logger.Error("stat crew file", "error", err)
		replyError(w, http.StatusInternalServerError, "internal error")
		return
	}

	if info.IsDir() {
		// List directory contents (through the Root, so the listing cannot
		// be redirected between the check above and the open here).
		d, err := target.root.Open(target.rel)
		if err != nil {
			h.logger.Error("read crew directory", "error", err)
			replyError(w, http.StatusInternalServerError, "internal error")
			return
		}
		entries, err := d.ReadDir(-1)
		d.Close()
		if err != nil {
			h.logger.Error("read crew directory", "error", err)
			replyError(w, http.StatusInternalServerError, "internal error")
			return
		}
		type fileEntry struct {
			Name  string `json:"name"`
			IsDir bool   `json:"is_dir"`
			Size  int64  `json:"size"`
		}
		var files []fileEntry
		for _, e := range entries {
			fi, _ := e.Info()
			size := int64(0)
			if fi != nil {
				size = fi.Size()
			}
			files = append(files, fileEntry{Name: e.Name(), IsDir: e.IsDir(), Size: size})
		}
		if files == nil {
			files = []fileEntry{}
		}

		h.logAudit(r, workspaceID, "file_list", requesterCrewID, targetCrewID, "", map[string]string{"path": filePath})
		writeJSON(w, http.StatusOK, map[string]interface{}{"entries": files})
		return
	}

	// The entry can change after the Stat above, so the size and the type are
	// taken from the opened file, and the read stops at the limit even when
	// the file grows meanwhile.
	const maxCrewFileBytes = 10 << 20
	file, info, err := safepath.OpenRegularFile(target.root, target.rel)
	if errors.Is(err, safepath.ErrNotRegular) {
		replyError(w, http.StatusBadRequest, "not a regular file")
		return
	}
	var data []byte
	if err == nil {
		defer file.Close()
		if info.Size() <= maxCrewFileBytes {
			data, err = io.ReadAll(io.LimitReader(file, maxCrewFileBytes+1))
		}
		if err == nil && (info.Size() > maxCrewFileBytes || len(data) > maxCrewFileBytes) {
			replyError(w, http.StatusBadRequest, "file too large (max 10MB)")
			return
		}
	}
	if err != nil {
		h.logger.Error("read crew file", "error", err)
		replyError(w, http.StatusInternalServerError, "internal error")
		return
	}

	h.logAudit(r, workspaceID, "file_read", requesterCrewID, targetCrewID, "", map[string]string{
		"path": filePath,
		"size": strconv.Itoa(len(data)),
	})

	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("X-File-Name", filepath.Base(target.abs))
	w.Header().Set("X-File-Size", strconv.Itoa(len(data)))
	w.Write(data)
}

// WriteFile handles POST /api/v1/internal/crew-files/{crewId}
// Body: multipart form with "file" field and "requester_crew_id", "path" fields.
func (h *CrewMessagingHandler) WriteFile(w http.ResponseWriter, r *http.Request) {
	targetCrewID := r.PathValue("crewId")

	// Limit upload to 10MB
	r.Body = http.MaxBytesReader(w, r.Body, 10<<20)

	if err := r.ParseMultipartForm(10 << 20); err != nil {
		replyError(w, http.StatusBadRequest, "invalid multipart form or file too large (max 10MB)")
		return
	}

	requesterCrewID := r.FormValue("requester_crew_id")
	destPath := r.FormValue("path")

	if targetCrewID == "" || requesterCrewID == "" || destPath == "" {
		replyError(w, http.StatusBadRequest, "crewId, requester_crew_id, and path are required")
		return
	}
	// Validate the unjoined destination. Joining first erased ../../ and
	// allowed a delivery to overwrite a project outside incoming/<sender>.
	cleanDest, validDest := normalizeRequestPath(destPath)
	if !validDest || cleanDest == "." {
		replyError(w, http.StatusBadRequest, "invalid delivery path")
		return
	}
	destPath = cleanDest

	// PR-F24 R-2: a bound token may only touch shared files of crews in
	// its own workspace.
	if !h.assertBoundCrewWorkspace(w, r, requesterCrewID, targetCrewID) {
		return
	}
	// The requester is an identity, not a free choice of which peer's grants
	// to use. The target remains legitimately foreign for cross-crew sharing.
	if !assertBoundCrewWorkspaceDB(w, r, h.db, h.logger, &requesterCrewID) {
		return
	}

	// Validate connection: requester must be able to write to target.
	// For unidirectional connections, only the source can write.
	allowed, err := h.canAccessSharedFiles(r, requesterCrewID, targetCrewID, true)
	if err != nil {
		h.logger.Error("check crew connection for file write", "error", err)
		replyError(w, http.StatusInternalServerError, "internal error")
		return
	}
	if !allowed {
		replyError(w, http.StatusForbidden, h.sharedFilesRefusal(r.Context(), requesterCrewID, targetCrewID, true))
		return
	}

	// Resolve workspace_id for audit logging.
	writeWorkspaceID := h.resolveWorkspaceID(r.Context(), targetCrewID)

	file, header, err := r.FormFile("file")
	if err != nil {
		replyError(w, http.StatusBadRequest, "file field is required")
		return
	}
	defer file.Close()

	// A crew that has never run has no shared folder yet. The link allows
	// the delivery, so create the folder the crew's first start would
	// create, instead of refusing with "file not found".
	if err := h.ensureCrewSharedDir(targetCrewID); err != nil {
		h.logger.Error("create crew shared dir for delivery", "crew_id", targetCrewID, "error", err)
		replyError(w, http.StatusInternalServerError, "internal error")
		return
	}

	// Validate and resolve destination within crew shared directory. The
	// folder is named after the sending crew's slug, so the receiving crew
	// can tell who delivered it.
	incomingSubPath := filepath.Join("incoming", h.incomingFolderName(r.Context(), requesterCrewID), destPath)
	target, pathErr := h.resolveCrewSharedPath(targetCrewID, incomingSubPath, true)
	defer target.Close()
	if pathErr != "" {
		status := http.StatusBadRequest
		if pathErr == "internal error" {
			status = http.StatusInternalServerError
		}
		writeJSON(w, status, map[string]string{"error": pathErr})
		return
	}
	dst, err := target.root.Create(target.rel)
	if err != nil {
		h.logger.Error("create file", "error", err)
		replyError(w, http.StatusInternalServerError, "internal error")
		return
	}
	defer dst.Close()

	written, err := io.Copy(dst, file)
	if err != nil {
		h.logger.Error("write file", "error", err)
		replyError(w, http.StatusInternalServerError, "write failed")
		return
	}

	// Chown to agent user (1001:1001) so container can read it. Best-effort:
	// a non-root host can't chown (the container-side init fixes ownership),
	// and Windows has no host chown at all — skip there instead of warning
	// on every upload.
	//
	// Chown the open descriptor, not the name: dst is still open here, so
	// fchown(2) cannot be redirected by anything swapped in at that path
	// after Create returned. A name-based chown through the Root would be
	// confined to this crew's shared dir, but confined to the wrong file is
	// still the wrong file.
	if runtime.GOOS != "windows" {
		if err := dst.Chown(1001, 1001); err != nil {
			h.logger.Warn("chown uploaded file failed", "path", target.abs, "error", err)
		}
	}

	h.logAudit(r, writeWorkspaceID, "file_written", requesterCrewID, targetCrewID, provenCallerFromContext(r.Context()).AgentID, map[string]string{
		"path":          destPath,
		"original_name": header.Filename,
		"size":          strconv.FormatInt(written, 10),
	})

	writeJSON(w, http.StatusCreated, map[string]interface{}{
		"path":    destPath,
		"size":    written,
		"crew_id": targetCrewID,
	})
}

// --- Helpers ---

// assertBoundCrewWorkspace enforces the PR-F24 workspace binding on the
// cross-crew messaging surface (R-2). When the request authenticated
// with a workspace-bound X-Internal-Token, every caller-supplied crew
// ID must resolve (via the crews table) to that bound workspace — a
// captured ws-A token must not read or send messages, or touch shared
// files, for crews of a foreign workspace, even when those crews hold
// an active crew_connections row between themselves. Master-token
// callers (loopback, no binding in context) keep current behavior.
//
// Unknown crew IDs are rejected with the same 403 so the check is not
// an existence oracle. Returns false after writing the response —
// caller must return immediately.
func (h *CrewMessagingHandler) assertBoundCrewWorkspace(w http.ResponseWriter, r *http.Request, crewIDs ...string) bool {
	bound := InternalTokenWorkspaceFromContext(r.Context())
	if bound == "" {
		return true
	}
	for _, crewID := range crewIDs {
		if crewID == "" {
			continue
		}
		var wsID string
		err := h.db.QueryRowContext(r.Context(),
			`SELECT workspace_id FROM crews WHERE id = ?`, crewID).Scan(&wsID)
		if err != nil || wsID != bound {
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				h.logger.Error("resolve crew workspace for token binding", "crew_id", crewID, "error", err)
			}
			replyError(w, http.StatusForbidden,
				"crew does not belong to the workspace bound to the internal token")
			return false
		}
	}
	return true
}

// canCommunicate checks if fromCrewID is allowed to send to toCrewID.
func (h *CrewMessagingHandler) canCommunicate(r *http.Request, fromCrewID, toCrewID string) (bool, error) {
	var exists bool
	err := h.db.QueryRowContext(r.Context(), `
		SELECT 1 FROM crew_connections
		WHERE status = 'active' AND (
			(from_crew_id = ? AND to_crew_id = ?)
			OR (from_crew_id = ? AND to_crew_id = ? AND direction = 'bidirectional')
		)`, fromCrewID, toCrewID, toCrewID, fromCrewID).Scan(&exists)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func (h *CrewMessagingHandler) resolveWorkspaceID(ctx context.Context, crewID string) string {
	if crewID == "" {
		return ""
	}
	var wsID string
	if err := h.db.QueryRowContext(ctx, "SELECT workspace_id FROM crews WHERE id = ?", crewID).Scan(&wsID); err != nil {
		h.logger.Error("resolve workspace_id for crew", "crew_id", crewID, "error", err)
	}
	return wsID
}

func (h *CrewMessagingHandler) logAudit(r *http.Request, workspaceID, action, fromCrewID, toCrewID, agentID string, details map[string]string) {
	if workspaceID == "" {
		workspaceID = h.resolveWorkspaceID(r.Context(), fromCrewID)
	}
	detailsJSON, _ := json.Marshal(details)
	_, err := h.db.ExecContext(r.Context(), `
		INSERT INTO crew_audit_log (id, workspace_id, action, from_crew_id, to_crew_id, agent_id, details, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		generateCUID(), workspaceID, action, fromCrewID, toCrewID, agentID, string(detailsJSON), time.Now().UTC().Format(time.RFC3339))
	if err != nil {
		h.logger.Warn("failed to log crew audit", "action", action, "error", err)
	}
}

func ptrRawJSON(data json.RawMessage) *json.RawMessage {
	if data == nil {
		return nil
	}
	return &data
}

// crewSharedTarget is a resolved crew-shared file operation: an *os.Root
// anchored at the crew's shared directory plus the root-relative path to
// operate on. Callers do every filesystem call through root (root.Stat,
// root.Open, root.Create, …) so containment is enforced by the kernel walk
// rather than by a string comparison that ran earlier. abs is retained for
// logging and for deriving the download filename — never for an open.
//
// Close is nil-safe so a caller can `defer target.Close()` immediately after
// the call, before checking the error string.
type crewSharedTarget struct {
	root *os.Root
	rel  string
	abs  string
}

func (t *crewSharedTarget) Close() {
	if t != nil && t.root != nil {
		_ = t.root.Close()
	}
}

// deepestExisting walks up from p until it finds a path that exists (Lstat,
// so a dangling or escaping symlink counts as existing), stopping at stopAt.
// It lets the containment check below run against a real path even when the
// destination directory has not been created yet — the case where a plain
// EvalSymlinks(absDir) fails and would otherwise skip the check entirely.
func deepestExisting(p, stopAt string) string {
	for {
		if _, err := os.Lstat(p); err == nil {
			return p
		}
		parent := filepath.Dir(p)
		if parent == p || len(parent) < len(stopAt) {
			return stopAt
		}
		p = parent
	}
}

// resolveCrewSharedPath validates and resolves a user-supplied path within a
// crew's shared directory. When mkdirForWrite is true the destination
// directory is created and the file may not exist yet; otherwise the full
// path must already exist. Returns a *crewSharedTarget the caller must Close,
// or an error string suitable for the client ("file not found" → 404,
// "internal error" → 500, anything else → 400).
//
// Two layers, deliberately:
//
//   - The lexical checks and filepath.EvalSymlinks containment are the
//     DIAGNOSIS. They produce the error strings and HTTP statuses callers
//     assert on, and they are scoped to THIS crew's shared directory — a
//     symlink that stays inside the storage tree but points at another crew
//     is still refused.
//   - The *os.Root is the ENFORCEMENT. It validates every component as it
//     walks (one openat per component) and refuses any symlink leaving the
//     root. This is what closes the create path: a destination leaf that does
//     not exist yet cannot be symlink-resolved at all, so EvalSymlinks could
//     never see a link planted there — and os.Create followed it. Agent
//     containers own /crew/shared at uid 1001 on a shared bind-mount, so
//     planting that link is inside the threat model. Same fix shape as
//     PR #1569 used for internal/provider/localfs.
//
// The crew id is validated first and separately, through
// safepath.ValidateComponent: it arrives from the request path and every
// containment check here is relative to the crew directory, so an id of
// "../.." would make the crew directory the check's own base and pass
// trivially. A crew id is one path element, nothing else.
func (h *CrewMessagingHandler) resolveCrewSharedPath(crewID, subPath string, mkdirForWrite bool) (*crewSharedTarget, string) {
	if _, err := safepath.ValidateComponent(crewID); err != nil {
		return nil, "invalid crew id"
	}

	cleanPath := filepath.Clean(subPath)
	if strings.Contains(cleanPath, "..") {
		return nil, "invalid path"
	}

	crewSharedDir := filepath.Join(h.storagePath, "crews", crewID, "shared")
	absPath := filepath.Join(crewSharedDir, cleanPath)
	rel, relErr := filepath.Rel(crewSharedDir, absPath)
	if relErr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return nil, "path traversal not allowed"
	}

	realSharedDir, err := filepath.EvalSymlinks(crewSharedDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, "file not found"
		}
		h.logger.Error("eval symlinks for shared dir", "error", err)
		return nil, "internal error"
	}

	inside := func(p string) bool {
		return p == realSharedDir || strings.HasPrefix(p, realSharedDir+string(filepath.Separator))
	}

	// An *os.Root refuses an ABSOLUTE symlink outright — the walk sees a
	// leading "/" and reports "path escapes from parent" with no way to know
	// the target is in-tree. So once EvalSymlinks has proved a component
	// in-tree, rel is re-anchored on the RESOLVED path and the Root walks
	// real components only. Without this, an absolute symlink inside the
	// crew's own shared dir — legal before this change, and not an escape —
	// turns a read or an upload into a 500. Same re-derivation
	// localfs.resolve does (PR #1569).
	if mkdirForWrite {
		// Check BEFORE creating anything. The old order ran MkdirAll on the
		// unresolved destination first, which happily created directories on
		// the far side of a planted symlink and only then refused the write.
		probe := deepestExisting(filepath.Dir(absPath), crewSharedDir)
		realDir, derr := filepath.EvalSymlinks(probe)
		if derr != nil {
			h.logger.Error("eval symlinks for dir", "error", derr)
			return nil, "internal error"
		}
		if !inside(realDir) {
			return nil, "path traversal not allowed"
		}
		// probe is a lexical ancestor of absPath, so suffix carries no "..";
		// realDir is inside realSharedDir, so the join stays root-relative.
		// The components under probe do not exist yet — the Root creates and
		// validates them, and still refuses anything raced into place.
		if probeRel, rerr := filepath.Rel(realSharedDir, realDir); rerr == nil {
			if suffix, serr := filepath.Rel(probe, absPath); serr == nil {
				rel = filepath.Join(probeRel, suffix)
			}
		}
	} else {
		realAbsPath, aerr := filepath.EvalSymlinks(absPath)
		if aerr != nil {
			if os.IsNotExist(aerr) {
				return nil, "file not found"
			}
			h.logger.Error("eval symlinks for path", "error", aerr)
			return nil, "internal error"
		}
		if !inside(realAbsPath) {
			return nil, "path traversal not allowed"
		}
		if resolvedRel, rerr := filepath.Rel(realSharedDir, realAbsPath); rerr == nil {
			rel = resolvedRel
		}
	}

	root, err := os.OpenRoot(crewSharedDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, "file not found"
		}
		h.logger.Error("open crew shared root", "error", err)
		return nil, "internal error"
	}
	target := &crewSharedTarget{root: root, rel: rel, abs: absPath}

	if mkdirForWrite {
		if err := root.MkdirAll(filepath.Dir(rel), 0755); err != nil {
			target.Close()
			h.logger.Error("create dir for crew shared path", "error", err)
			return nil, "internal error"
		}
		// Refuse a symlink sitting on the destination leaf. The Root already
		// blocks one that leaves the shared tree, but a link that stays
		// inside it is still a redirect this call must not follow silently
		// (an upload aimed at another crew's file, or at CREW.md). Same
		// stance as localfs.Write's "refuse symlink target".
		if st, serr := root.Lstat(rel); serr == nil {
			if st.Mode()&os.ModeSymlink != 0 {
				target.Close()
				return nil, "refuse symlink target"
			}
			if !st.Mode().IsRegular() {
				target.Close()
				return nil, "unsupported file type"
			}
		}
	}
	return target, ""
}

// ensureCrewSharedDir creates crews/<id>/shared under the storage path when it
// does not exist yet, through an *os.Root so a planted symlink cannot steer
// the creation outside the storage tree. Same mode as the provider's own
// crew directories; the container's init fixes ownership on first start.
func (h *CrewMessagingHandler) ensureCrewSharedDir(crewID string) error {
	if _, err := safepath.ValidateComponent(crewID); err != nil {
		return err
	}
	root, err := os.OpenRoot(h.storagePath)
	if err != nil {
		return err
	}
	defer root.Close()
	return root.MkdirAll(filepath.Join("crews", crewID, "shared"), 0o755)
}

// incomingFolderName is the folder under shared/incoming that holds what a
// crew delivered: its slug, which the receiving crew can read, or its ID when
// the slug is not a single safe path element.
func (h *CrewMessagingHandler) incomingFolderName(ctx context.Context, crewID string) string {
	var slug string
	if err := h.db.QueryRowContext(ctx, `SELECT slug FROM crews WHERE id = ? AND deleted_at IS NULL`, crewID).Scan(&slug); err != nil {
		return crewID
	}
	if clean, err := safepath.ValidateComponent(slug); err != nil || clean != slug || strings.HasPrefix(slug, ".") {
		return crewID
	}
	return slug
}

// sharedFilesRefusal explains why a crew may not read or deliver another
// crew's shared files: no link, a one-way link the other way, or a link whose
// file access does not reach that far. Both crews are already proven to be in
// the caller's workspace, so naming them discloses nothing new.
func (h *CrewMessagingHandler) sharedFilesRefusal(ctx context.Context, from, to string, write bool) string {
	var fromName, toName, linkFrom, direction, forward, reverse string
	err := h.db.QueryRowContext(ctx, `SELECT a.name, b.name, cc.from_crew_id, cc.direction, cc.forward_file_access, cc.reverse_file_access
		FROM crew_connections cc
		JOIN crews a ON a.id = ? AND a.deleted_at IS NULL
		JOIN crews b ON b.id = ? AND b.deleted_at IS NULL
		WHERE cc.status = 'active' AND cc.workspace_id = a.workspace_id AND a.workspace_id = b.workspace_id
		  AND ((cc.from_crew_id = ? AND cc.to_crew_id = ?) OR (cc.from_crew_id = ? AND cc.to_crew_id = ?))
		LIMIT 1`, from, to, from, to, to, from).Scan(&fromName, &toName, &linkFrom, &direction, &forward, &reverse)
	action := "read files shared by"
	if write {
		action = "deliver files to"
	}
	if err != nil {
		// The callers already proved both crews are in the caller's
		// workspace; the join repeats that, so a name from another
		// workspace can never reach the message.
		var a, b string
		_ = h.db.QueryRowContext(ctx, `SELECT a.name, b.name FROM crews a
			JOIN crews b ON b.id = ? AND b.workspace_id = a.workspace_id AND b.deleted_at IS NULL
			WHERE a.id = ? AND a.deleted_at IS NULL`, to, from).Scan(&a, &b)
		if a == "" || b == "" {
			return "no active link to the target crew"
		}
		return fmt.Sprintf("%s is not linked to %s, so it cannot %s %s. A workspace admin can link the crews in Settings > Crew links.", a, b, action, b)
	}
	level := forward
	if linkFrom != from {
		if direction != "bidirectional" {
			return fmt.Sprintf("The link between %s and %s is one-way, from %s to %s, so %s cannot %s %s.", fromName, toName, toName, fromName, fromName, action, toName)
		}
		level = reverse
	}
	allows := "work only"
	if level == "read" {
		allows = "viewing files"
	}
	return fmt.Sprintf("The link from %s to %s allows %s, so %s cannot %s %s. A workspace admin can change it to %s in Settings > Crew links, or with `crewship crew file-access`.",
		fromName, toName, allows, fromName, action, toName, map[bool]string{true: "Deliver files", false: "View files"}[write])
}
