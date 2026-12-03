package chatqueue

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// StoredAttachment is a chat attachment row that finished uploading.
type StoredAttachment struct {
	ID          string
	Filename    string
	RelPath     string
	ContentType string
	Size        int64
}

// AttachmentLookup answers which of the attachment paths named in a turn are
// real, finished uploads of THIS chat (B8). Only those reach a CLI as a
// native file argument; a path typed by hand, or one of another chat, stays
// plain text in the message.
type AttachmentLookup struct {
	db *sql.DB
}

// NewAttachmentLookup wraps db.
func NewAttachmentLookup(db *sql.DB) *AttachmentLookup { return &AttachmentLookup{db: db} }

// maxLookup bounds one turn's lookup; the composer never names more.
const maxLookup = 100

// StoredChatAttachments returns the stored attachments of chatID whose
// storage key is crewID/agentSlug/<relPath>, in the order of relPaths.
// Unknown paths are skipped.
func (l *AttachmentLookup) StoredChatAttachments(ctx context.Context, workspaceID, chatID, crewID, agentSlug string, relPaths []string) ([]StoredAttachment, error) {
	if l == nil || l.db == nil || chatID == "" || crewID == "" || agentSlug == "" {
		return nil, nil
	}
	var out []StoredAttachment
	for i, rel := range relPaths {
		if i >= maxLookup {
			break
		}
		if !strings.HasPrefix(rel, "attachments/"+chatID+"/") || strings.Contains(rel, "..") {
			continue
		}
		var a StoredAttachment
		var contentType sql.NullString
		err := l.db.QueryRowContext(ctx, `SELECT id, filename, COALESCE(content_type, ''), size_bytes FROM attachments
			WHERE chat_id = ? AND storage_key = ? AND state = 'stored' AND (? = '' OR workspace_id = ?)
			LIMIT 1`, chatID, crewID+"/"+agentSlug+"/"+rel, workspaceID, workspaceID).Scan(&a.ID, &a.Filename, &contentType, &a.Size)
		if err == sql.ErrNoRows {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("look up chat attachment: %w", err)
		}
		a.RelPath = rel
		a.ContentType = contentType.String
		out = append(out, a)
	}
	return out, nil
}
