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
	p = strings.TrimPrefix(p, "/")
	p = strings.TrimPrefix(p, "output/")
	p = strings.TrimPrefix(p, crewID+"/")
	seg := strings.Split(p, "/")
	// <agent>/attachments/<chat>[/...]
	if len(seg) >= 3 && seg[0] != "" && seg[1] == "attachments" && seg[2] != "" {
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
// attachment folder is not this gate's concern. A folder named after no chat
// of this workspace is an ordinary folder; one named after a chat follows that
// chat's audience.
func (g *attachmentGate) allows(crewID, path string) (bool, error) {
	chatID, ok := chatAttachmentFolderChat(crewID, path)
	if !ok {
		return true, nil
	}
	if v, done := g.seen[chatID]; done {
		return v, nil
	}
	var one int
	err := g.db.QueryRowContext(g.r.Context(), `SELECT 1 FROM chats WHERE id = ? AND workspace_id = ?`, chatID, g.workspaceID).Scan(&one)
	var allowed bool
	switch {
	case errors.Is(err, sql.ErrNoRows):
		allowed = true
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
		return files, nil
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
