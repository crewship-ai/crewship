package api

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/mooring"
	"github.com/crewship-ai/crewship/internal/pages"
	"github.com/crewship-ai/crewship/internal/tsformat"
	"github.com/crewship-ai/crewship/internal/ws"
)

// A chat's file opened in its Craft application
// (POST /api/v1/agents/{agentId}/chats/{chatId}/attachments/{attachmentId}/document).
//
// Clicking a file attached in a chat opens it in Sheet, Word, PDF, CAD or FigCraft as a
// document that belongs to the chat (owner decision 2026-12-16). The server
// makes one Page per attachment, owned by the person who started the chat,
// records it in chat_attachment_documents ("preparing"), reads the stored file
// itself, checks it against the attachment's digest and publishes it as
// version 1 through the unchanged initialize path, named to the chat
// (X-Craft-Chat): the Page is private to that person when the chat is private,
// referenced by the chat and kept with the chat's agent, exactly like a Sheet
// opened from the composer. The Artifacts library leaves it out until "Share
// as artifact" (…/document/share) sets shared_at.
//
// The same attachment always answers with the same document. Only the chat's
// audience reaches the route (anyone else gets the chat's 404), and only the
// person who started the chat may make the document, as for every Sheet a chat
// references.

// chatAttachmentApplication names the Craft application that opens a chat
// file, or "" when none does. A Word file is converted by the Word engine
// first (craft_native_word_import.go).
func chatAttachmentApplication(filename string) string {
	return craftapps.ChatFileApplication(filename)
}

type chatAttachmentDocumentResponse struct {
	PageID      string `json:"page_id"`
	Slug        string `json:"slug"`
	Application string `json:"application"`
	State       string `json:"state"`
	Shared      bool   `json:"shared"`
}

// chatAttachmentPublication names the document the server is publishing from
// a chat file; held by initializeFrom so only this route may initialize it.
type chatAttachmentPublication struct {
	pageID, workspaceID string
}

var (
	errChatAttachmentDocumentBusy = errors.New("chat attachment document is being made")
	// errChatAttachmentSourceGone: when version 1 was about to be stored, the
	// chat's file was gone or changed.
	errChatAttachmentSourceGone = errors.New("the chat's file is gone or changed")
)

// craftAppLabel is the name people see for an application id.
func craftAppLabel(id string) string {
	if app, ok := craftapps.Lookup(id); ok {
		return app.Label
	}
	return id
}

func (d *craftNativeDocumentsHTTP) chatAttachmentDocument(w http.ResponseWriter, r *http.Request) {
	m := d.human
	if m == nil || !m.enabled || m.clock == nil || m.pages == nil || d.sharedFiles == nil {
		replyCode(w, http.StatusServiceUnavailable, "app_off", "Documents are not turned on on this server.")
		return
	}
	source, err := craftNativeHuman(r.Context())
	if err != nil {
		craftNativeDocumentError(w, err)
		return
	}
	ws := WorkspaceIDFromContext(r.Context())
	agentID, chatID, attachmentID := r.PathValue("agentId"), r.PathValue("chatId"), r.PathValue("attachmentId")
	// The chat's audience only: anyone else gets the same 404 as for a chat
	// that does not exist, before the attachment is looked at.
	scope, ok := d.sharedFiles.resolveChatScope(w, r, agentID, chatID, ws)
	if !ok {
		return
	}
	db := m.pages.db
	var f crewSharedFileRow
	var ct sql.NullString
	err = db.QueryRowContext(r.Context(), `SELECT filename, content_type, storage, storage_key, sha256, size_bytes FROM attachments
		WHERE id = ? AND chat_id = ? AND workspace_id = ? AND owner_type = ? AND state = ?`,
		attachmentID, chatID, ws, string(attachmentOwnerChat), attachmentStateStored).Scan(&f.filename, &ct, &f.storage, &f.storageKey, &f.digest, &f.size)
	if errors.Is(err, sql.ErrNoRows) || err == nil && f.storage != attachmentStorageBlob && !chatAttachmentKeyInChat(f.storageKey, chatID, scope) {
		replyError(w, http.StatusNotFound, "Attachment not found")
		return
	}
	if err != nil {
		replyInternalError(w, d.sharedFiles.logger, "load chat attachment for document", err)
		return
	}
	f.contentType = ct.String
	application := chatAttachmentApplication(f.filename)
	if application == "" {
		replyCode(w, http.StatusUnprocessableEntity, "unsupported", "No Craft application opens this kind of file.")
		return
	}

	// An existing document, ready or still being made.
	var existing chatAttachmentDocumentResponse
	var stale bool
	err = db.QueryRowContext(r.Context(), `SELECT d.page_id, p.slug, d.application, d.state, d.shared_at IS NOT NULL,
		julianday(d.created_at) < julianday('now', ?)
		FROM chat_attachment_documents d JOIN pages p ON p.id = d.page_id AND p.workspace_id = d.workspace_id
		WHERE d.attachment_id = ? AND d.chat_id = ? AND d.workspace_id = ?`, fmt.Sprintf("-%d seconds", int(crewSharedDocumentStale/time.Second)), attachmentID, chatID, ws).
		Scan(&existing.PageID, &existing.Slug, &existing.Application, &existing.State, &existing.Shared, &stale)
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		replyInternalError(w, d.sharedFiles.logger, "load chat attachment document", err)
		return
	case existing.State == "ready":
		writeJSON(w, http.StatusOK, existing)
		return
	case !stale:
		w.Header().Set("Retry-After", "5")
		replyCode(w, http.StatusConflict, "preparing", "This document is still being prepared. Try again in a moment.")
		return
	}
	// Making it: only the person who started the chat, as for every Sheet a chat references.
	owns, err := craftCallerOwnsChat(r.Context(), db, ws, chatID, source.UserID)
	if err != nil {
		craftNativeInitializeFault(w, "chat_owner", err)
		return
	}
	if !owns {
		replyCode(w, http.StatusForbidden, "chat_owner_only", "Only the person who started this chat can open its files in "+craftAppLabel(application)+".")
		return
	}
	if existing.PageID != "" {
		// Abandoned: the empty Page and its row go, and it is made again below.
		if _, err = db.ExecContext(r.Context(), `DELETE FROM pages WHERE id = ? AND workspace_id = ? AND owner_user_id = ?
			AND NOT EXISTS(SELECT 1 FROM artifact_versions v WHERE v.page_id = pages.id)`, existing.PageID, ws, source.UserID); err != nil {
			replyInternalError(w, d.sharedFiles.logger, "clear abandoned chat attachment document", err)
			return
		}
	}
	// The application must be installed, running and open for new documents.
	profile, running := d.creationProfile(application)
	if !running {
		replyCode(w, http.StatusConflict, "app_off", craftAppLabel(application)+" isn't available on this server.")
		return
	}
	if !m.apps.allows(r.Context(), application, craftapps.OpCreate) || application == craftapps.Sheet && !d.workbookSheets() {
		replyCode(w, http.StatusConflict, "app_off", craftAppLabel(application)+" isn't turned on.")
		return
	}
	if profile.ChatSheetPreviewOnly {
		replyCode(w, http.StatusConflict, "app_off", craftAppLabel(application)+" shows chat files read-only on this server.")
		return
	}

	// The stored bytes, checked against what was recorded at upload.
	limit, ok := f.admitDocument(w, application)
	if !ok {
		return
	}
	defer releaseUpload(limit)
	data, _, err := d.sharedFiles.crewSharedFileBytes(r.Context(), scope.crewID, ws, f, limit)
	if err != nil {
		replyError(w, http.StatusBadGateway, "The file could not be read")
		return
	}
	if sum := sha256.Sum256(data); int64(len(data)) != limit || hex.EncodeToString(sum[:]) != f.digest {
		replyCode(w, http.StatusConflict, "source_changed", "The stored file no longer matches what was attached.")
		return
	}
	// Word keeps its native model: the Word engine converts the file before
	// anything is made, so a file it cannot read leaves no Page behind.
	native := data
	if application == craftapps.Word {
		if native, err = d.convertWordFile(r.Context(), data, f.filename); err != nil {
			if errors.Is(err, mooring.ErrEnginePreparing) {
				craftNativeDocumentError(w, err) // 503: Word's engine is still being prepared
				return
			}
			replyWordImportFailed(w)
			return
		}
	}

	pageID, err := d.createChatAttachmentPage(r.Context(), ws, chatID, attachmentID, f.digest, application, f.filename, source.UserID)
	if errors.Is(err, errCrewSharedCannotCreate) {
		replyCode(w, http.StatusForbidden, "cannot_create", "Your role doesn't allow creating documents.")
		return
	}
	if errors.Is(err, errChatAttachmentDocumentBusy) {
		w.Header().Set("Retry-After", "5")
		replyCode(w, http.StatusConflict, "preparing", "This document is still being prepared. Try again in a moment.")
		return
	}
	if err != nil {
		if limit, ok := pagesLimitFrom(err); ok {
			writePagesLimit(w, limit)
			return
		}
		replyInternalError(w, d.sharedFiles.logger, "create chat attachment document", err)
		return
	}
	init := r.Clone(r.Context())
	init.SetPathValue("slug", "@"+pageID)
	// Named to the chat: private to its person when the chat is, referenced by
	// the chat and kept with its agent, from version 1.
	init.Header.Set("X-Craft-Chat", chatID)
	rec := &statusRecorder{ResponseWriter: w}
	d.initializeFrom(rec, init, &craftNativeImportSource{native: native, application: application, chat: &chatAttachmentPublication{pageID: pageID, workspaceID: ws}})
	if rec.statusOrDefault() != http.StatusCreated {
		_, _ = db.ExecContext(context.WithoutCancel(r.Context()), `DELETE FROM pages WHERE id = ? AND workspace_id = ?
			AND NOT EXISTS(SELECT 1 FROM artifact_versions v WHERE v.page_id = pages.id)`, pageID, ws)
	}
}

// createChatAttachmentPage makes the empty Page, owned by the person who
// started the chat, with its "preparing" row, in one transaction.
func (d *craftNativeDocumentsHTTP) createChatAttachmentPage(ctx context.Context, ws, chatID, attachmentID, digest, application, filename, owner string) (pageID string, err error) {
	db := d.human.pages.db
	name := strings.TrimSpace(strings.TrimSuffix(filename, filepath.Ext(filename)))
	if name == "" {
		name = filename
	}
	if len([]rune(name)) > 120 {
		name = string([]rune(name)[:120])
	}
	pageID = generateCUID()
	slug := "chat-" + strings.ToLower(pageID)
	spec := pages.Document{APIVersion: pages.DocumentAPIVersion, Kind: pages.DocumentKind, Metadata: pages.Metadata{Slug: slug, Name: name}}
	if err = spec.ValidateEmpty(); err != nil {
		return "", err
	}
	raw, err := json.Marshal(spec)
	if err != nil {
		return "", err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	if err = pages.CheckChatDocumentCap(ctx, tx, ws); err != nil {
		return "", err
	}
	var caps sql.NullString
	var role string
	if err = tx.QueryRowContext(ctx, `SELECT capabilities, role FROM workspace_members WHERE workspace_id = ? AND user_id = ? AND access_mode = 'trusted'`, ws, owner).Scan(&caps, &role); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", errCrewSharedCannotCreate
		}
		return "", err
	}
	if !canRole(role, "create") && !HasCapability(resolveCapabilitiesFromRow(caps, role), CapabilityPageCreate) {
		return "", errCrewSharedCannotCreate
	}
	stamp := tsformat.Format(time.Now())
	if _, err = tx.ExecContext(ctx, `INSERT INTO pages(id,workspace_id,slug,name,owner_user_id,spec_json,created_at,updated_at,private_audience) VALUES(?,?,?,?,?,?,?,?,0)`,
		pageID, ws, slug, name, owner, string(raw), stamp, stamp); err != nil {
		return "", err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO chat_attachment_documents(page_id,workspace_id,chat_id,attachment_id,source_sha256,application,state,created_by,created_at) VALUES(?,?,?,?,?,?,'preparing',?,?)`,
		pageID, ws, chatID, attachmentID, digest, application, owner, stamp); err != nil {
		if isUniqueViolation(err) {
			return "", errChatAttachmentDocumentBusy
		}
		return "", err
	}
	return pageID, tx.Commit()
}

// chatAttachmentInitializeAllowed refuses every initialize of a chat file's
// document except the server's own publication of that file.
func chatAttachmentInitializeAllowed(ctx context.Context, db *sql.DB, workspaceID, pageID string, held *craftNativeImportSource) (bool, error) {
	var made bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM chat_attachment_documents WHERE page_id = ? AND workspace_id = ?)`, pageID, workspaceID).Scan(&made); err != nil || !made {
		return !made, err
	}
	return held != nil && held.chat != nil && held.chat.pageID == pageID && held.chat.workspaceID == workspaceID, nil
}

// chatAttachmentRecord marks the document ready in the transaction that
// stores version 1, and only while the chat's file is still stored with the
// same bytes: no version without its source, no ready document without
// version 1.
func chatAttachmentRecord(inner mooring.NativeRecord, p *chatAttachmentPublication) mooring.NativeRecord {
	return func(ctx context.Context, tx *sql.Tx, r artifacts.VersionReceipt, native []byte) error {
		if err := inner(ctx, tx, r, native); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `UPDATE chat_attachment_documents SET state = 'ready', ready_at = ?
			WHERE page_id = ? AND workspace_id = ? AND state = 'preparing' AND EXISTS (
				SELECT 1 FROM attachments a
				 WHERE a.id = chat_attachment_documents.attachment_id AND a.workspace_id = chat_attachment_documents.workspace_id
				   AND a.chat_id = chat_attachment_documents.chat_id AND a.owner_type = ? AND a.state = ?
				   AND a.sha256 = chat_attachment_documents.source_sha256)`,
			tsformat.Format(time.Now()), p.pageID, p.workspaceID, string(attachmentOwnerChat), attachmentStateStored)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			if err == nil {
				err = errChatAttachmentSourceGone
			}
			return err
		}
		return nil
	}
}

// chatAttachmentDocumentShare puts a chat file's document into the Artifacts
// library ("Share as artifact"). Nothing else ever does. The person who made
// it decides; it then follows the library's own sharing like any Page.
// A Sheet follows the rule of sharing a version (shareChatDocument).
//
// POST /api/v1/agents/{agentId}/chats/{chatId}/attachments/{attachmentId}/document/share
func (d *craftNativeDocumentsHTTP) chatAttachmentDocumentShare(w http.ResponseWriter, r *http.Request) {
	m := d.human
	if m == nil || m.pages == nil || d.sharedFiles == nil {
		replyCode(w, http.StatusServiceUnavailable, "app_off", "Documents are not turned on on this server.")
		return
	}
	source, err := craftNativeHuman(r.Context())
	if err != nil {
		craftNativeDocumentError(w, err)
		return
	}
	ws := WorkspaceIDFromContext(r.Context())
	agentID, chatID, attachmentID := r.PathValue("agentId"), r.PathValue("chatId"), r.PathValue("attachmentId")
	if _, ok := d.sharedFiles.resolveChatScope(w, r, agentID, chatID, ws); !ok {
		return
	}
	db := m.pages.db
	var out chatAttachmentDocumentResponse
	var createdBy string
	err = db.QueryRowContext(r.Context(), `SELECT d.page_id, p.slug, d.application, d.state, COALESCE(d.created_by, '')
		FROM chat_attachment_documents d JOIN pages p ON p.id = d.page_id AND p.workspace_id = d.workspace_id
		WHERE d.attachment_id = ? AND d.chat_id = ? AND d.workspace_id = ? AND d.state = 'ready'`, attachmentID, chatID, ws).
		Scan(&out.PageID, &out.Slug, &out.Application, &out.State, &createdBy)
	if errors.Is(err, sql.ErrNoRows) {
		replyError(w, http.StatusNotFound, "Document not found")
		return
	}
	if err != nil {
		replyInternalError(w, d.sharedFiles.logger, "load chat attachment document", err)
		return
	}
	if createdBy != source.UserID {
		replyCode(w, http.StatusForbidden, "chat_owner_only", "Only the person who opened this file can share it as an artifact.")
		return
	}
	anyway, err := readChatDocumentShare(w, r)
	if err != nil {
		replyError(w, http.StatusBadRequest, "invalid share request")
		return
	}
	if err = d.shareChatDocument(r.Context(), mooring.EditLeaseScope{WorkspaceID: ws, ArtifactID: out.PageID}, out.Application, source.UserID, anyway); err != nil {
		if replyChatSheetShare(w, err) {
			return
		}
		if limit, ok := pagesLimitFrom(err); ok {
			writePagesLimit(w, limit)
			return
		}
		replyInternalError(w, d.sharedFiles.logger, "share chat attachment document", err)
		return
	}
	out.Shared = true
	writeJSON(w, http.StatusOK, out)
}

// chatAttachmentsChangedEvent tells a chat's viewers to read its attachments
// list again: a chat file's document has a new saved version, so its row's
// modified time and size changed. Like the other chat hints it carries no
// identity or content (EntityInvalidation).
const chatAttachmentsChangedEvent = "chat.attachments_changed"

// chatAttachmentVersionPublished is the Craft stores' Published hook: after a
// version of a chat file's document commits — a person's save, an agent's
// edit, a restore — the chat it belongs to gets a chatAttachmentsChangedEvent
// on its session and chat-hints channels. Both channels admit exactly the
// chat's audience at subscribe time and again for every delivered frame
// (ws.DBChannelAuthorizer), so a private chat's hint reaches only its person.
// Version 1 is the server's own publication of the uploaded file and changes
// nothing the list shows. A document no chat file owns publishes nothing.
func chatAttachmentVersionPublished(db *sql.DB, hub *ws.Hub) func(context.Context, artifacts.VersionKey, artifacts.VersionReceipt) {
	if db == nil || hub == nil {
		return nil
	}
	return func(ctx context.Context, k artifacts.VersionKey, r artifacts.VersionReceipt) {
		if r.Version <= 1 {
			return
		}
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer cancel()
		var chatID string
		err := db.QueryRowContext(ctx, `SELECT chat_id FROM chat_attachment_documents
			WHERE page_id = ? AND workspace_id = ? AND state = 'ready' AND attachment_id IS NOT NULL`, k.PageID, k.WorkspaceID).Scan(&chatID)
		if err != nil || chatID == "" {
			return
		}
		_ = broadcastChatHint(ctx, hub, chatID, chatAttachmentsChangedEvent)
	}
}
