package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"

	"github.com/crewship-ai/crewship/internal/craftapps"
)

// A chat file opened in its Craft application is saved as versions of the
// chat's document (chat_attachment_document.go), never over the upload. Once
// the document has a version newer than version 1 (the server's publication
// of the upload), that version is the file: the person's download and the
// agent's read both hand out it, in the file's own format, and say so. The
// upload stays available on request (?version=original).
//
// Nothing here decides who may read: every caller has already applied its own
// audience rule (the chat's audience for a person, chatAttachmentRunAudience
// for a run) to the attachment row, and the document is looked up by that
// row's id, chat and workspace only.

// Where the bytes a chat attachment read hands out come from.
const (
	chatAttachmentSourceUpload   = "upload"
	chatAttachmentSourceDocument = "document"
)

// Headers naming the source and, for a document, its version on both
// download doors.
const (
	chatAttachmentSourceHeader  = "X-Crewship-Attachment-Source"
	chatAttachmentVersionHeader = "X-Crewship-Attachment-Version"
	chatAttachmentWarningHeader = "X-Crewship-Attachment-Warning"
)

// errChatAttachmentExport: the latest saved version is the application's own
// model and could not be written as the file (Word → .docx). Callers fail
// with it; they never fall back to the upload without saying so.
var errChatAttachmentExport = errors.New("the saved document could not be written as a file")

// chatDocumentExporter writes a Craft application's native model as its file.
type chatDocumentExporter func(ctx context.Context, application string, native []byte) ([]byte, error)

// chatAttachmentCurrent is the latest saved version of a chat file.
type chatAttachmentCurrent struct {
	version     int64
	application string
	content     []byte
}

// Word exports its saved model as DOCX even when the upload was a legacy DOC.
func chatWordExportName(name string) string {
	if ext := filepath.Ext(name); strings.EqualFold(ext, ".doc") {
		return strings.TrimSuffix(name, ext) + ".docx"
	}
	return name
}

func (c *chatAttachmentCurrent) fileMetadata(name, mediaType string) (string, string) {
	if c.application == craftapps.Word {
		return chatWordExportName(name), documentDOCXMediaType
	}
	return name, mediaType
}

// chatAttachmentWantsOriginal reads the version a download asks for: none (or
// "latest") is the latest saved version, "original" the upload. ok=false: the
// request asked for something else and has been answered with a 400.
func chatAttachmentWantsOriginal(w http.ResponseWriter, r *http.Request) (original, ok bool) {
	q := r.URL.Query()
	if !q.Has("version") {
		return false, true
	}
	switch v := q["version"]; {
	case len(v) == 1 && v[0] == "original":
		return true, true
	case len(v) == 1 && (v[0] == "latest" || v[0] == ""):
		return false, true
	}
	replyError(w, http.StatusBadRequest, "version must be latest or original")
	return false, false
}

// loadChatAttachmentCurrent returns the latest saved version of the chat
// attachment's Craft document when it is newer than version 1, or nil when
// the upload is still the file. A version kept as the application's native
// model (Word) is exported with export; any failure there is
// errChatAttachmentExport.
func loadChatAttachmentCurrent(ctx context.Context, db *sql.DB, workspaceID, chatID, attachmentID string, export chatDocumentExporter) (*chatAttachmentCurrent, error) {
	var pageID, application string
	var manifestRaw []byte
	var out chatAttachmentCurrent
	err := db.QueryRowContext(ctx, `SELECT d.page_id, d.application, v.version, v.manifest_json
		FROM chat_attachment_documents d
		JOIN artifact_version_heads h ON h.workspace_id = d.workspace_id AND h.page_id = d.page_id AND h.latest_version > 1
		JOIN artifact_versions v ON v.workspace_id = h.workspace_id AND v.page_id = h.page_id AND v.version = h.latest_version
		WHERE d.attachment_id = ? AND d.chat_id = ? AND d.workspace_id = ? AND d.state = 'ready'`,
		attachmentID, chatID, workspaceID).Scan(&pageID, &application, &out.version, &manifestRaw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	out.application = application
	var manifest struct {
		EntryPoint string `json:"entry_point"`
		Files      map[string]struct {
			Hash string `json:"hash"`
		} `json:"files"`
	}
	if err = json.Unmarshal(manifestRaw, &manifest); err != nil {
		return nil, fmt.Errorf("chat attachment document manifest: %w", err)
	}
	entry, found := manifest.Files[manifest.EntryPoint]
	if !found || len(manifest.Files) != 1 {
		return nil, fmt.Errorf("chat attachment document version %d has no single entry file", out.version)
	}
	if err = db.QueryRowContext(ctx, `SELECT content FROM artifact_version_blobs WHERE workspace_id = ? AND page_id = ? AND hash = ?`,
		workspaceID, pageID, entry.Hash).Scan(&out.content); err != nil {
		return nil, fmt.Errorf("chat attachment document blob: %w", err)
	}
	if manifest.EntryPoint != "document.json" {
		// A workbook Sheet, a PDF, a drawing or a design: the version is the file.
		return &out, nil
	}
	if export == nil {
		return nil, errChatAttachmentExport
	}
	file, err := export(ctx, application, out.content)
	if err != nil || len(file) == 0 {
		return nil, fmt.Errorf("%w: %w", errChatAttachmentExport, err)
	}
	out.content = file
	return &out, nil
}

// chatDocumentExport writes a chat file's native document as its file: Word's
// model as .docx through the Word engine. Every other application stores the
// file itself and never reaches here.
func (d *craftNativeDocumentsHTTP) chatDocumentExport(ctx context.Context, application string, native []byte) ([]byte, error) {
	if d == nil || application != craftapps.Word {
		return nil, errChatAttachmentExport
	}
	return d.exportWordFile(ctx, native)
}

// chatDocumentExport is the exporter the chat attachment doors use; the Craft
// documents are wired after those doors, so it is looked up per call.
func (r *Router) chatDocumentExport(ctx context.Context, application string, native []byte) ([]byte, error) {
	if r.craftNativeDocuments == nil {
		return nil, errChatAttachmentExport
	}
	return r.craftNativeDocuments.chatDocumentExport(ctx, application, native)
}

// replyChatAttachmentExportFailed says the saved version could not be written
// as the file, and how to get the upload instead.
func replyChatAttachmentExportFailed(w http.ResponseWriter) {
	replyCode(w, http.StatusBadGateway, "export_failed", "The saved document could not be exported as a file. The original upload is still available with ?version=original.")
}
