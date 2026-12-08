package api

import (
	"database/sql"
	"errors"
	"net/http"
	"strings"

	"github.com/crewship-ai/crewship/internal/chataudience"
)

// A chat attachment is stored in the agent's folder, at
// <crew>/<agent>/attachments/<chat>/<attachment>/<filename>, so the generic
// agent and crew file routes can name it. Reaching the crew does not make a
// person part of that chat: each such path keeps the rule of its own chat
// (chataudience), exactly as the dedicated attachment route enforces it, for
// listing, download, save and delete.

// chatAttachmentFolderChat returns the chat id an attachment path belongs to.
// It accepts the forms the routes see: a storage key with or without the crew
// prefix, and the container view under /output.
func chatAttachmentFolderChat(crewID, p string) (string, bool) {
	seg := attachmentPathSegments(crewID, p)
	// <agent>/attachments/<chat>[/...]
	if len(seg) >= 3 && seg[0] != "" && isAttachmentsDir(seg[1]) && seg[2] != "" {
		return seg[2], true
	}
	return "", false
}

// attachmentPathSegments splits a path the way the file system the host
// runs on will resolve it: both separators, and the crew and output
// prefixes in any letter case, since macOS and Windows hosts ignore case.
func attachmentPathSegments(crewID, p string) []string {
	p = strings.ReplaceAll(p, "\\", "/")
	p = strings.TrimPrefix(p, "/")
	if len(p) >= len("output/") && strings.EqualFold(p[:len("output/")], "output/") {
		p = p[len("output/"):]
	}
	if crewID != "" && len(p) > len(crewID) && strings.EqualFold(p[:len(crewID)], crewID) && p[len(crewID)] == '/' {
		p = p[len(crewID)+1:]
	} else if strings.EqualFold(p, crewID) {
		p = ""
	}
	p = strings.Trim(p, "/")
	if p == "" {
		return nil
	}
	return strings.Split(p, "/")
}

// isAttachmentsDir: the folder that holds chat attachments, in any case.
func isAttachmentsDir(name string) bool { return strings.EqualFold(name, "attachments") }

// isRunsDir: the folder that holds an agent's run records, in any case.
func isRunsDir(name string) bool { return strings.EqualFold(name, "runs") }

// runRecordFolderRun returns the run id a run-record path belongs to:
// <agent>/runs/<run>[/...].
func runRecordFolderRun(crewID, p string) (string, bool) {
	seg := attachmentPathSegments(crewID, p)
	if len(seg) >= 3 && seg[0] != "" && isRunsDir(seg[1]) && seg[2] != "" {
		return seg[2], true
	}
	return "", false
}

// attachmentGate answers, per chat and once per request, whether the caller
// may see what a chat's attachment folder holds.
type attachmentGate struct {
	r           *http.Request
	db          *sql.DB
	workspaceID string
	userID      string
	seen        map[string]bool
}

func newAttachmentGate(r *http.Request, db *sql.DB) *attachmentGate {
	g := &attachmentGate{r: r, db: db, workspaceID: WorkspaceIDFromContext(r.Context()), seen: map[string]bool{}}
	if u := UserFromContext(r.Context()); u != nil {
		g.userID = u.ID
	}
	return g
}

// allows reports whether the caller may use path. A path outside any chat's
// attachment folder is not this gate's concern. A folder named after a chat
// follows that chat's audience; one named after no chat of this workspace is
// reserved to workspace OWNERs and ADMINs.
//
// Run records follow the same rule through their run: a chat run's records
// (<agent>/runs/<run>/…) have that chat's audience, a run without a chat
// (schedule, pipeline, trigger) is the crew's, and a run folder no run of this
// workspace explains is reserved to workspace OWNERs and ADMINs.
func (g *attachmentGate) allows(crewID, path string) (bool, error) {
	if runID, ok := runRecordFolderRun(crewID, path); ok {
		return g.allowsRun(runID)
	}
	chatID, ok := chatAttachmentFolderChat(crewID, path)
	if !ok {
		return true, nil
	}
	return g.allowsChat(chatID)
}

// allowsRun decides a run's records by the chat the run belonged to.
func (g *attachmentGate) allowsRun(runID string) (bool, error) {
	key := "run:" + runID
	if v, done := g.seen[key]; done {
		return v, nil
	}
	var chatID sql.NullString
	err := g.db.QueryRowContext(g.r.Context(), `SELECT chat_id FROM agent_runs WHERE id = ? AND workspace_id = ?`, runID, g.workspaceID).Scan(&chatID)
	if errors.Is(err, sql.ErrNoRows) {
		// Retention moves old runs to the archive table; they keep their rule.
		err = g.db.QueryRowContext(g.r.Context(), `SELECT chat_id FROM agent_runs_archive WHERE id = ? AND workspace_id = ?`, runID, g.workspaceID).Scan(&chatID)
		if err != nil && strings.Contains(err.Error(), "no such table") {
			err = sql.ErrNoRows
		}
	}
	var allowed bool
	switch {
	case errors.Is(err, sql.ErrNoRows):
		allowed = g.readsEveryChat()
	case err != nil:
		return false, err
	case !chatID.Valid || chatID.String == "":
		allowed = true
	default:
		allowed, err = g.allowsChat(chatID.String)
		if err != nil {
			return false, err
		}
	}
	g.seen[key] = allowed
	return allowed, nil
}

// allowsChat decides by one chat's audience.
func (g *attachmentGate) allowsChat(chatID string) (bool, error) {
	if v, done := g.seen[chatID]; done {
		return v, nil
	}
	var one int
	err := g.db.QueryRowContext(g.r.Context(), `SELECT 1 FROM chats WHERE id = ? AND workspace_id = ?`, chatID, g.workspaceID).Scan(&one)
	var allowed bool
	switch {
	case errors.Is(err, sql.ErrNoRows):
		// No such chat (a deleted chat's leftover bytes, or a folder the agent
		// named "attachments"): nobody's audience is provable, so only those
		// who may read every chat (workspace OWNER/ADMIN) reach it.
		allowed = g.readsEveryChat()
	case err != nil:
		return false, err
	case g.userID == "":
		allowed = false
	default:
		allowed, err = chataudience.CanReadInWorkspace(g.r.Context(), g.db, chatID, g.userID, g.workspaceID)
		if err != nil {
			return false, err
		}
	}
	g.seen[chatID] = allowed
	return allowed, nil
}

// requireAttachmentAccess refuses a single-file operation on another chat's
// attachment with the same answer as a missing file.
func requireAttachmentAccess(w http.ResponseWriter, r *http.Request, db *sql.DB, crewID, path string) bool {
	ok, err := newAttachmentGate(r, db).allows(crewID, path)
	if err != nil {
		replyError(w, http.StatusInternalServerError, "Failed to check file access")
		return false
	}
	if !ok {
		replyError(w, http.StatusNotFound, "File not found")
		return false
	}
	return true
}

// visibleFiles drops listing entries inside the attachment folders of chats
// the caller may not read. Entries are the crewshipd FileInfo objects; one
// without a readable path is dropped rather than guessed at.
func visibleFiles(r *http.Request, db *sql.DB, crewID string, files any) (any, error) {
	list, ok := files.([]any)
	if !ok {
		// An answer of an unexpected shape shows nothing rather than everything.
		return []any{}, nil
	}
	g := newAttachmentGate(r, db)
	out := make([]any, 0, len(list))
	for _, item := range list {
		entry, _ := item.(map[string]any)
		path, _ := entry["path"].(string)
		if entry == nil || path == "" {
			continue
		}
		allowed, err := g.allows(crewID, path)
		if err != nil {
			return nil, err
		}
		if allowed {
			out = append(out, item)
		}
	}
	return out, nil
}

// readsEveryChat: workspace OWNERs and ADMINs are in every chat's audience
// (chataudience trusts them), so no attachment is withheld from them.
func (g *attachmentGate) readsEveryChat() bool {
	role := strings.ToUpper(RoleFromContext(g.r.Context()))
	return role == "OWNER" || role == "ADMIN"
}

// requireAttachmentSafeDelete refuses deleting a folder that may hold chat
// attachments, unless the caller may read every chat. crewshipd removes
// folders recursively, so deleting the crew root, any top-level folder (an
// agent's, including one left behind by a deleted, renamed or moved agent)
// or an attachments folder would take other people's attachments with it.
func requireAttachmentSafeDelete(w http.ResponseWriter, r *http.Request, db *sql.DB, crewID, path string) bool {
	seg := attachmentPathSegments(crewID, path)
	holds := len(seg) <= 1 || len(seg) == 2 && isAttachmentsDir(seg[1])
	if holds && !newAttachmentGate(r, db).readsEveryChat() {
		replyError(w, http.StatusForbidden, "This folder holds chat attachments; only a workspace owner or admin can delete it.")
		return false
	}
	return true
}
