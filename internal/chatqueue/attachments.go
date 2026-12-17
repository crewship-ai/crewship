package chatqueue

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/crewship-ai/crewship/internal/safepath"
)

// Where a chat attachment's bytes live (attachments.storage).
const (
	// StorageOutput: a file in the agent's output tree, at
	// /output/<slug>/<RelPath> inside the crew container.
	StorageOutput = "output"
	// StorageBlob: the content-addressed blob outside every container mount.
	// A run reads it only through the server, by ID.
	StorageBlob = "blob"
)

// StoredAttachment is a chat attachment row that finished uploading.
type StoredAttachment struct {
	ID          string
	Filename    string
	RelPath     string
	ContentType string
	Size        int64
	// Storage is StorageOutput or StorageBlob.
	Storage string
	// WorkspaceID and SHA256 address the blob of a StorageBlob row.
	WorkspaceID string
	SHA256      string
	// Withheld marks a file the turn names that RunFileAudience does not
	// admit for the run: it is named to the agent as unavailable, never by
	// id or path, and its bytes are not read.
	Withheld bool
}

// AttachmentLookup answers which of the attachment paths named in a turn are
// real, finished uploads of THIS chat (B8). Only those reach a CLI as a
// native file argument; a path typed by hand, or one of another chat, stays
// plain text in the message.
type AttachmentLookup struct {
	db *sql.DB
	// blobRoot is the storage root of the content-addressed attachment tree
	// (<root>/attachments/<workspace>/<sha[:2]>/<sha>). Empty: blob bytes are
	// not read on the host (ReadBlob fails).
	blobRoot string
}

// NewAttachmentLookup wraps db.
func NewAttachmentLookup(db *sql.DB) *AttachmentLookup { return &AttachmentLookup{db: db} }

// WithBlobRoot sets the storage root blob-stored attachments are read from.
func (l *AttachmentLookup) WithBlobRoot(root string) *AttachmentLookup {
	l.blobRoot = root
	return l
}

// maxLookup bounds one turn's lookup; the composer never names more.
const maxLookup = 100

// StoredChatAttachments returns the stored attachments of chatID named by
// relPaths, in the order of relPaths. Unknown paths are skipped.
//
// A path resolves in one of two ways:
//
//   - an output row: its storage key is crewID/agentSlug/<relPath>;
//   - a blob row: the path is the reference attachments/<chatId>/<id>/<file>
//     the upload answered with, and it matches the row with that id, chat and
//     filename. The id comes from the path, but the row must belong to this
//     chat, so a path naming another chat's attachment resolves to nothing.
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
		a, ok, err := l.lookupOutput(ctx, workspaceID, chatID, crewID+"/"+agentSlug+"/"+rel)
		if err == nil && !ok {
			a, ok, err = l.lookupBlob(ctx, workspaceID, chatID, rel)
		}
		if err != nil {
			return nil, fmt.Errorf("look up chat attachment: %w", err)
		}
		if !ok {
			continue
		}
		a.RelPath = rel
		out = append(out, a)
	}
	return out, nil
}

// PrivateChatFileCount is how many files `crewship agent attachment list`
// shows this turn of a private chat a person started: the stored attachments
// of the chat that RunFileAudience admits for the run (a legacy output row is
// listed too, as not readable). In the person's own chat that is every file;
// in someone else's private chat only the files the person uploaded there.
// A group or shared chat, or an instance without a blob store (where the list
// answers scope none), counts 0. internal/api/chat_attachments_list_internal.go
// applies the same rule with the run's live authority. It is a hint for the
// prompt, never an authorization.
func (l *AttachmentLookup) PrivateChatFileCount(ctx context.Context, workspaceID string, r RunFileReader) (int, error) {
	if l == nil || l.db == nil || l.blobRoot == "" || workspaceID == "" || r.PersonID == "" {
		return 0, nil
	}
	audience, audienceArgs := RunFileAudience(r)
	var n int
	err := l.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM attachments a
		JOIN chats c ON c.id = a.chat_id AND c.workspace_id = a.workspace_id
		WHERE a.workspace_id = ? AND a.owner_type = 'chat' AND a.state = 'stored'
		  AND c.visibility = 'private' AND COALESCE(c.created_by, '') <> ''
		  AND `+audience, append([]any{workspaceID}, audienceArgs...)...).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("count chat files: %w", err)
	}
	return n, nil
}

func (l *AttachmentLookup) lookupOutput(ctx context.Context, workspaceID, chatID, key string) (StoredAttachment, bool, error) {
	a := StoredAttachment{Storage: StorageOutput}
	var contentType sql.NullString
	err := l.db.QueryRowContext(ctx, `SELECT id, filename, COALESCE(content_type, ''), size_bytes, workspace_id, sha256 FROM attachments
		WHERE chat_id = ? AND storage_key = ? AND storage = 'output' AND state = 'stored' AND (? = '' OR workspace_id = ?)
		LIMIT 1`, chatID, key, workspaceID, workspaceID).Scan(&a.ID, &a.Filename, &contentType, &a.Size, &a.WorkspaceID, &a.SHA256)
	if errors.Is(err, sql.ErrNoRows) {
		return a, false, nil
	}
	a.ContentType = contentType.String
	return a, err == nil, err
}

func (l *AttachmentLookup) lookupBlob(ctx context.Context, workspaceID, chatID, rel string) (StoredAttachment, bool, error) {
	parts := strings.Split(rel, "/")
	if len(parts) != 4 || parts[2] == "" || parts[3] == "" {
		return StoredAttachment{}, false, nil
	}
	a := StoredAttachment{Storage: StorageBlob}
	var contentType sql.NullString
	err := l.db.QueryRowContext(ctx, `SELECT id, filename, COALESCE(content_type, ''), size_bytes, workspace_id, sha256 FROM attachments
		WHERE id = ? AND chat_id = ? AND filename = ? AND owner_type = 'chat' AND storage = 'blob' AND state = 'stored'
		  AND (? = '' OR workspace_id = ?)`,
		parts[2], chatID, parts[3], workspaceID, workspaceID).Scan(&a.ID, &a.Filename, &contentType, &a.Size, &a.WorkspaceID, &a.SHA256)
	if errors.Is(err, sql.ErrNoRows) {
		return a, false, nil
	}
	a.ContentType = contentType.String
	return a, err == nil, err
}

// ErrBlobUnavailable is returned by ReadBlob when the bytes cannot be read
// within the limit.
var ErrBlobUnavailable = errors.New("attachment blob unavailable")

// ReadBlob returns the bytes of a blob-stored attachment, at most limit bytes.
// It is the host-side read the Claude Code adapter uses for native image and
// PDF blocks, so the bytes never have to exist inside the container. The path
// is derived from (workspace, digest) and checked to stay under the root.
func (l *AttachmentLookup) ReadBlob(a StoredAttachment, limit int64) ([]byte, error) {
	if l == nil || l.blobRoot == "" || a.Storage != StorageBlob || !isDigest(a.SHA256) {
		return nil, ErrBlobUnavailable
	}
	if _, err := safepath.ValidateComponent(a.WorkspaceID); err != nil || a.WorkspaceID == "" {
		return nil, ErrBlobUnavailable
	}
	p, err := safepath.JoinUnder(l.blobRoot, "attachments", a.WorkspaceID, a.SHA256[:2], a.SHA256)
	if err != nil {
		return nil, ErrBlobUnavailable
	}
	f, err := os.Open(p)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrBlobUnavailable, err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > limit {
		return nil, ErrBlobUnavailable
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || int64(len(data)) > limit {
		return nil, ErrBlobUnavailable
	}
	return data, nil
}

func isDigest(s string) bool {
	if len(s) != 64 {
		return false
	}
	for _, c := range s {
		if !strings.ContainsRune("0123456789abcdef", c) {
			return false
		}
	}
	return true
}
