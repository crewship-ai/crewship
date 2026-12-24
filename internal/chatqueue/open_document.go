package chatqueue

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path"
	"strings"
)

// OpenDocumentRequest is what a client says about the chat document the
// person has open beside the chat when they send a message (P1b). Every field
// is a claim the server checks; none of it is ever trusted or stored as sent.
type OpenDocumentRequest struct {
	// AttachmentID names the chat attachment the document is. PageID names
	// the chat's Craft document of it (a Sheet open in the side panel knows
	// only its page). At least one is set.
	AttachmentID string
	PageID       string
	// Version is the version the person sees; 0 means the latest.
	Version int64
	// Editing reports that the person's editor is in editing mode. A hint for
	// the agent, never a permission.
	Editing bool
}

// Views an open document is reported with.
const (
	OpenDocumentEditing = "editing"
	OpenDocumentViewing = "viewing"
)

// OpenDocument is the server-verified document open beside the chat, as it
// is saved on the person's message and told to that message's run. It grants
// nothing: the agent reads it through the read door like any chat file, and a
// change still needs the person's "Allow agent edits" for that document.
type OpenDocument struct {
	// AttachmentID is empty for a Craft document that is no file of the chat.
	AttachmentID string `json:"attachment_id,omitempty"`
	PageID       string `json:"page_id,omitempty"`
	// Name is the file's name as uploaded: untrusted text.
	Name string `json:"name"`
	// Format is the file's extension (xlsx, docx, dxf, pdf, …), lower case.
	Format string `json:"format,omitempty"`
	// Version is the version the person had open; LatestVersion the latest
	// saved one when the message was sent.
	Version       int64  `json:"version"`
	LatestVersion int64  `json:"latest_version"`
	View          string `json:"view"`
}

// ErrOpenDocumentUnavailable is the one refusal for an open_document claim: a
// file of another chat, one the person cannot read here, a group chat, a
// version that does not exist and a malformed id all read the same.
var ErrOpenDocumentUnavailable = errors.New("open document unavailable")

// ResolveOpenDocument checks a client's open_document claim against the chat
// it was sent in and returns the document as the server knows it.
//
// The claim holds only when all of these do:
//   - the chat is a private chat of agentID started by userID (P1b, like the
//     list door, is private chats only until the group-chat RBAC work);
//   - the attachment is a stored chat attachment of THIS chat that the agent's
//     read door serves (blob storage);
//   - a named page is the chat's ready Craft document of that attachment;
//   - the version exists: 1 for a plain upload, up to the document's latest
//     saved version otherwise.
//
// It reads; it never writes and never records consent.
func (l *AttachmentLookup) ResolveOpenDocument(ctx context.Context, workspaceID, chatID, agentID, userID string, req OpenDocumentRequest) (OpenDocument, error) {
	none := OpenDocument{}
	if l == nil || l.db == nil || workspaceID == "" || chatID == "" || agentID == "" || userID == "" ||
		(req.AttachmentID == "" && req.PageID == "") || req.Version < 0 {
		return none, ErrOpenDocumentUnavailable
	}
	var own int
	if err := l.db.QueryRowContext(ctx, `SELECT count(*) FROM chats
		WHERE id = ? AND workspace_id = ? AND agent_id = ? AND created_by = ? AND visibility = 'private'`,
		chatID, workspaceID, agentID, userID).Scan(&own); err != nil {
		return none, fmt.Errorf("check open document chat: %w", err)
	}
	if own != 1 {
		return none, ErrOpenDocumentUnavailable
	}
	attachmentID := req.AttachmentID
	if attachmentID == "" {
		// Only the page is known: it must be this chat's ready document.
		err := l.db.QueryRowContext(ctx, `SELECT COALESCE(attachment_id, '') FROM chat_attachment_documents
			WHERE page_id = ? AND workspace_id = ? AND chat_id = ? AND state = 'ready'`,
			req.PageID, workspaceID, chatID).Scan(&attachmentID)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && attachmentID == "") {
			return none, ErrOpenDocumentUnavailable
		}
		if err != nil {
			return none, fmt.Errorf("look up open document page: %w", err)
		}
	}
	doc := OpenDocument{AttachmentID: attachmentID, LatestVersion: 1, View: OpenDocumentViewing}
	if req.Editing {
		doc.View = OpenDocumentEditing
	}
	err := l.db.QueryRowContext(ctx, `SELECT filename FROM attachments
		WHERE id = ? AND workspace_id = ? AND chat_id = ? AND owner_type = 'chat' AND state = 'stored' AND storage = 'blob'`,
		attachmentID, workspaceID, chatID).Scan(&doc.Name)
	if errors.Is(err, sql.ErrNoRows) {
		return none, ErrOpenDocumentUnavailable
	}
	if err != nil {
		return none, fmt.Errorf("look up open document attachment: %w", err)
	}
	// A file opened in its Craft application has saved versions; a plain
	// upload (no ready document) is version 1.
	var pageID string
	var latest int64
	err = l.db.QueryRowContext(ctx, `SELECT d.page_id, COALESCE(h.latest_version, 1)
		FROM chat_attachment_documents d
		LEFT JOIN artifact_version_heads h ON h.workspace_id = d.workspace_id AND h.page_id = d.page_id
		WHERE d.attachment_id = ? AND d.workspace_id = ? AND d.chat_id = ? AND d.state = 'ready'`,
		attachmentID, workspaceID, chatID).Scan(&pageID, &latest)
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return none, fmt.Errorf("look up open document version: %w", err)
	default:
		doc.PageID, doc.LatestVersion = pageID, max(latest, 1)
	}
	if req.PageID != "" && req.PageID != doc.PageID {
		return none, ErrOpenDocumentUnavailable
	}
	if doc.Version, err = openVersion(ctx, l.db, workspaceID, doc.PageID, req.Version, doc.LatestVersion); err != nil {
		return none, err
	}
	doc.Format = fileFormat(doc.Name)
	return doc, nil
}

// OpenDocumentQueryer is a transaction or a database.
type OpenDocumentQueryer interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// OpenPageVersion checks the version of an open document known by its page
// alone, like ResolveOpenDocument does: the version the person sees (the
// latest for 0) and the latest saved one.
func OpenPageVersion(ctx context.Context, q OpenDocumentQueryer, workspaceID, pageID string, requested int64) (version, latest int64, err error) {
	err = q.QueryRowContext(ctx, `SELECT latest_version FROM artifact_version_heads WHERE workspace_id = ? AND page_id = ?`, workspaceID, pageID).Scan(&latest)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, 0, fmt.Errorf("look up open document version: %w", err)
	}
	latest = max(latest, 1)
	version, err = openVersion(ctx, q, workspaceID, pageID, requested, latest)
	return version, latest, err
}

func openVersion(ctx context.Context, q OpenDocumentQueryer, workspaceID, pageID string, version, latest int64) (int64, error) {
	if version == 0 {
		return latest, nil
	}
	if version < 0 || version > latest {
		return 0, ErrOpenDocumentUnavailable
	}
	if version > 1 && version < latest {
		var n int
		if err := q.QueryRowContext(ctx, `SELECT count(*) FROM artifact_versions WHERE workspace_id = ? AND page_id = ? AND version = ?`,
			workspaceID, pageID, version).Scan(&n); err != nil {
			return 0, fmt.Errorf("check open document version: %w", err)
		}
		if n == 0 {
			return 0, ErrOpenDocumentUnavailable
		}
	}
	return version, nil
}

// fileFormat is a file name's extension in lower case when it is a plain
// short one (xlsx, docx, dxf, pdf, figcraft), otherwise "".
func fileFormat(name string) string {
	ext := strings.ToLower(strings.TrimPrefix(path.Ext(name), "."))
	if ext == "" || len(ext) > 12 {
		return ""
	}
	for _, c := range ext {
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') {
			return ""
		}
	}
	return ext
}
