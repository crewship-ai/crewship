package api

import (
	"context"
	"database/sql"
	"errors"
	"path"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/chatqueue"
	"github.com/crewship-ai/crewship/internal/craftagent"
	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/runauthority"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

// The Craft document a chat message is about (craft-native KONTRAKT 6b).
//
// A message the person sent with a Craft document open beside the chat
// (open_document, verified by the chat bridge) or, with no editor open, a
// message that names one of the chat's Craft documents by its file name lets
// that message's run READ the document through the Craft agent tools. It
// never lets the run change it: a change needs the person's "Allow agent
// edits" (artifact_message_refs, consent).
//
// Earlier messages do not grant editing rights to a filename-only reference.

// craftMessageDocumentSources are the sources a message document is recorded with.
const (
	craftMessageDocumentOpen  = runauthority.PageQuestionSource
	craftMessageDocumentNamed = "named"
)

// craftMessageDocumentOpenFor reports whether the switch that lets agents in
// a person's own chat use Craft documents is open for this page: the
// workspace flag, or the instance switch with the application's
// craft_agent_tools flag (chatSheetAgentsOpen).
func craftMessageDocumentOpenFor(ctx context.Context, q pageAuthQueryer, agents *craftapps.Policy, workspace, page string) bool {
	if craftAgentModes(ctx, q, agents, workspace) {
		return true
	}
	return chatSheetAgentsOpen(ctx, q, agents, workspace, page)
}

// ownPrivateChatMessage checks the receipt's chat is the person's own private
// chat with the agent and, when message is set, that message is theirs in it.
func ownPrivateChatMessage(ctx context.Context, q pageAuthQueryer, receipt *chataudience.Receipt, message string) bool {
	var n int
	if err := q.QueryRowContext(ctx, `SELECT count(*) FROM chats c WHERE c.id=? AND c.workspace_id=? AND c.created_by=? AND c.agent_id=? AND c.visibility='private'`,
		receipt.ChatID, receipt.WorkspaceID, receipt.UserID, receipt.AgentID).Scan(&n); err != nil || n != 1 {
		return false
	}
	if message == "" {
		return true
	}
	if err := q.QueryRowContext(ctx, `SELECT count(*) FROM conversation_messages m WHERE m.id=? AND m.session_id=? AND m.author_user_id=? AND m.agent_id=? AND m.role='user'`,
		message, receipt.ChatID, receipt.UserID, receipt.AgentID).Scan(&n); err != nil {
		return false
	}
	return n == 1
}

// RecordCraftMessageDocument records the document one human message is about
// (source open_document or named), read only. It runs in the human's own
// message admission after the message is stored. Anything that does not hold
// (another chat, a page the person cannot read as a member, not a native
// Craft document, the switch closed) records nothing and is not an error.
func (h *PageHandler) RecordCraftMessageDocument(ctx context.Context, receipt *chataudience.Receipt, message, page, source string, _ int64) error {
	if receipt == nil || message == "" || !artifactRefID.MatchString(page) || (source != craftMessageDocumentOpen && source != craftMessageDocumentNamed) ||
		InternalTokenWorkspaceFromContext(ctx) != "" || InternalTokenCrewFromContext(ctx) != "" {
		return nil
	}
	ctx = context.WithValue(ctx, ctxWorkspaceID, receipt.WorkspaceID)
	tx, err := h.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	ctx = context.WithValue(ctx, pageAuthReaderKey{}, tx)
	if !ownPrivateChatMessage(ctx, tx, receipt, message) || !craftNativeDocument(ctx, tx, receipt.WorkspaceID, page) ||
		!craftMessageDocumentOpenFor(ctx, tx, h.instanceAgents, receipt.WorkspaceID, page) {
		return nil
	}
	viewer, err := h.delegableViewer(ctx, receipt.WorkspaceID, receipt.UserID)
	if err != nil {
		return err
	}
	if ok, err := h.delegableRead(ctx, receipt.WorkspaceID, page, viewer); err != nil || !ok {
		return err
	}
	// The version is not kept: this message reads the live document. Only a
	// question names one version (pages_ask_in_chat.go).
	if _, err = tx.ExecContext(ctx, `INSERT INTO craft_agent_message_documents(message_id,workspace_id,chat_id,human_user_id,page_id,source,created_at)
 VALUES(?,?,?,?,?,?,?) ON CONFLICT(message_id,workspace_id) DO UPDATE SET version=NULL WHERE page_id=excluded.page_id AND source=excluded.source`,
		message, receipt.WorkspaceID, receipt.ChatID, receipt.UserID, page, source, tsformat.Format(time.Now().UTC())); err != nil {
		return err
	}
	return tx.Commit()
}

// OpenCraftPage verifies a Craft document the person has open beside the chat
// that is no file of the chat. It holds only for their own private chat and
// their own personal document or one they shared with this agent, which is what
// a run may be bound to (attachChatRunDocument). A document made from a file of
// another chat and not shared, one still preparing and everything else read the
// same: unavailable. It writes nothing and never lets the agent change the
// document.
func (h *PageHandler) OpenCraftPage(ctx context.Context, receipt *chataudience.Receipt, req chatqueue.OpenDocumentRequest) (chatqueue.OpenDocument, error) {
	none, unavailable := chatqueue.OpenDocument{}, chatqueue.ErrOpenDocumentUnavailable
	if receipt == nil || req.AttachmentID != "" || !artifactRefID.MatchString(req.PageID) ||
		InternalTokenWorkspaceFromContext(ctx) != "" || InternalTokenCrewFromContext(ctx) != "" {
		return none, unavailable
	}
	ctx = context.WithValue(ctx, ctxWorkspaceID, receipt.WorkspaceID)
	tx, err := h.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return none, err
	}
	defer tx.Rollback()
	ctx = context.WithValue(ctx, pageAuthReaderKey{}, tx)
	if !ownPrivateChatMessage(ctx, tx, receipt, "") || !craftNativeDocument(ctx, tx, receipt.WorkspaceID, req.PageID) ||
		!craftMessageDocumentOpenFor(ctx, tx, h.instanceAgents, receipt.WorkspaceID, req.PageID) {
		return none, unavailable
	}
	shared, err := h.craftSharedDocuments(ctx, receipt.WorkspaceID, receipt.UserID, receipt.AgentID, req.PageID)
	if err != nil {
		return none, err
	}
	var elsewhere int
	if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM chat_attachment_documents WHERE page_id=? AND NOT (workspace_id=? AND (chat_id=? OR ?) AND state='ready')`,
		req.PageID, receipt.WorkspaceID, receipt.ChatID, len(shared) == 1).Scan(&elsewhere); err != nil {
		return none, err
	}
	if elsewhere != 0 {
		return none, unavailable
	}
	viewer, err := h.delegableViewer(ctx, receipt.WorkspaceID, receipt.UserID)
	if err != nil {
		return none, err
	}
	if ok, err := h.delegableRead(ctx, receipt.WorkspaceID, req.PageID, viewer); err != nil {
		return none, err
	} else if !ok {
		return none, unavailable
	}
	rec, err := h.loadPageForRead(withDelegationUser(ctx, receipt.UserID), receipt.WorkspaceID, "@"+req.PageID)
	if errors.Is(err, sql.ErrNoRows) {
		return none, unavailable
	}
	if err != nil {
		return none, err
	}
	if len(shared) == 0 && !craftNativePersonalSpace(rec, receipt.UserID) {
		return none, unavailable
	}
	var app string
	if err = tx.QueryRowContext(ctx, `SELECT application_id FROM craft_native_documents WHERE page_id=? AND workspace_id=?`, rec.ID, receipt.WorkspaceID).Scan(&app); err != nil {
		return none, err
	}
	doc := chatqueue.OpenDocument{PageID: rec.ID, Name: rec.Name, Format: craftAgentFormat(app, rec.Name), View: chatqueue.OpenDocumentViewing}
	if app == craftapps.Sheet {
		doc.Format = "xlsx"
	}
	if req.Editing {
		doc.View = chatqueue.OpenDocumentEditing
	}
	if doc.Version, doc.LatestVersion, err = chatqueue.OpenPageVersion(ctx, tx, receipt.WorkspaceID, rec.ID, req.Version); err != nil {
		return none, err
	}
	return doc, nil
}

// craftNativeDocument: the page is a native Craft document.
func craftNativeDocument(ctx context.Context, q pageAuthQueryer, workspace, page string) bool {
	var n int
	err := q.QueryRowContext(ctx, `SELECT count(*) FROM craft_native_documents d JOIN pages p ON p.id=d.page_id AND p.workspace_id=d.workspace_id AND p.archived_at IS NULL
 WHERE d.workspace_id=? AND d.page_id=?`, workspace, page).Scan(&n)
	return err == nil && n == 1
}

// NamedCraftDocument finds the one Craft document of this chat that a message
// names with no editor open. Only explicit references on this message authorize edits.
func (h *PageHandler) NamedCraftDocument(ctx context.Context, receipt *chataudience.Receipt, content string) (page string, version int64, err error) {
	text := strings.ToLower(content)
	if receipt == nil || strings.TrimSpace(text) == "" || InternalTokenWorkspaceFromContext(ctx) != "" || InternalTokenCrewFromContext(ctx) != "" {
		return "", 0, nil
	}
	ctx = context.WithValue(ctx, ctxWorkspaceID, receipt.WorkspaceID)
	tx, err := h.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return "", 0, err
	}
	defer tx.Rollback()
	ctx = context.WithValue(ctx, pageAuthReaderKey{}, tx)
	if !ownPrivateChatMessage(ctx, tx, receipt, "") {
		return "", 0, nil
	}
	// A chat document's page is named without the extension the person
	// sees on the uploaded file ("sales-2026" for sales-2026.xlsx): both
	// names, and the page name with the file's extension, name it (QA D20).
	rows, err := tx.QueryContext(ctx, `SELECT d.page_id, p.name, COALESCE(a.filename,'') FROM chat_attachment_documents d
 JOIN pages p ON p.id=d.page_id AND p.workspace_id=d.workspace_id AND p.archived_at IS NULL
 LEFT JOIN attachments a ON a.id=d.attachment_id
 WHERE d.chat_id=? AND d.workspace_id=? AND d.state='ready' ORDER BY d.page_id LIMIT 201`, receipt.ChatID, receipt.WorkspaceID)
	if err != nil {
		return "", 0, err
	}
	defer rows.Close()
	var named []string
	for count := 0; rows.Next(); count++ {
		if count >= 200 {
			return "", 0, nil
		}
		var id, title, filename string
		if err := rows.Scan(&id, &title, &filename); err != nil {
			return "", 0, err
		}
		if craftDocumentNamed(text, title, filename) {
			named = append(named, id)
		}
	}
	if err := rows.Err(); err != nil {
		return "", 0, err
	}
	if len(named) != 1 || !craftNativeDocument(ctx, tx, receipt.WorkspaceID, named[0]) || !craftMessageDocumentOpenFor(ctx, tx, h.instanceAgents, receipt.WorkspaceID, named[0]) {
		return "", 0, nil
	}
	page = named[0]
	viewer, err := h.delegableViewer(ctx, receipt.WorkspaceID, receipt.UserID)
	if err != nil {
		return "", 0, err
	}
	if ok, err := h.delegableRead(ctx, receipt.WorkspaceID, page, viewer); err != nil || !ok {
		return "", 0, err
	}
	err = tx.QueryRowContext(ctx, `SELECT latest_version FROM artifact_version_heads WHERE workspace_id=? AND page_id=? AND content_type GLOB '[a-z]*craft'`,
		receipt.WorkspaceID, page).Scan(&version)
	if errors.Is(err, sql.ErrNoRows) {
		return page, 0, nil
	}
	return page, version, err
}

// messageCraftDocument is the document a run's message is about, read only:
// its page when it is still a native Craft document the switch opens.
func messageCraftDocument(ctx context.Context, q pageAuthQueryer, agents *craftapps.Policy, a *artifactRunAuthority) (string, bool) {
	if a == nil || a.MessageID == "" {
		return "", false
	}
	var page string
	if err := q.QueryRowContext(ctx, `SELECT page_id FROM craft_agent_message_documents WHERE message_id=? AND workspace_id=? AND chat_id=? AND human_user_id=?`,
		a.MessageID, a.WorkspaceID, a.ChatID, a.HumanUserID).Scan(&page); err != nil {
		return "", false
	}
	if !craftNativeDocument(ctx, q, a.WorkspaceID, page) || !craftMessageDocumentOpenFor(ctx, q, agents, a.WorkspaceID, page) {
		return "", false
	}
	return page, true
}

// craftQuestionVersion refuses a run whose message asks about one version of
// the document (pages_ask_in_chat.go) once that is no longer the current one:
// the Craft tools read only the current document.
func craftQuestionVersion(ctx context.Context, q pageAuthQueryer, a *artifactRunAuthority, page string) error {
	_, version, err := messageAsksAbout(ctx, q, a.WorkspaceID, a.ChatID, a.HumanUserID, a.MessageID, page)
	if err != nil || version == 0 {
		return err
	}
	var latest int64
	if err = q.QueryRowContext(ctx, `SELECT latest_version FROM artifact_version_heads WHERE workspace_id=? AND page_id=?`, a.WorkspaceID, page).Scan(&latest); err != nil {
		return err
	}
	if latest != version {
		return craftNativeChatRefusal{CraftSheetReasonQuestionVersion}
	}
	return nil
}

// messageHasCraftDocument is messageCraftDocument for the run start: the
// message (not yet a run) has a recorded document the switch opens.
func messageHasCraftDocument(ctx context.Context, q pageAuthQueryer, agents *craftapps.Policy, workspace, chat, user, message string) bool {
	_, ok := messageCraftDocument(ctx, q, agents, &artifactRunAuthority{WorkspaceID: workspace, ChatID: chat, HumanUserID: user, MessageID: message})
	return ok
}

// RecordCraftConsentOff records that the person sent a message in this chat
// with this document open and "Allow agent edits" off. The marker is retained
// for compatibility with versions that consult historical grants.
// page may be empty when only the attachment is known. ref identifies
// the send (queue item or message id). Nothing that does not hold (another
// chat, an unreadable or non-Craft page) is recorded; it is never an error.
func (h *PageHandler) RecordCraftConsentOff(ctx context.Context, receipt *chataudience.Receipt, ref, page, attachment string) error {
	if receipt == nil || ref == "" || len(ref) > 120 || InternalTokenWorkspaceFromContext(ctx) != "" || InternalTokenCrewFromContext(ctx) != "" {
		return nil
	}
	ctx = context.WithValue(ctx, ctxWorkspaceID, receipt.WorkspaceID)
	tx, err := h.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	ctx = context.WithValue(ctx, pageAuthReaderKey{}, tx)
	if page == "" && artifactRefID.MatchString(attachment) {
		_ = tx.QueryRowContext(ctx, `SELECT page_id FROM chat_attachment_documents WHERE attachment_id=? AND chat_id=? AND workspace_id=?`,
			attachment, receipt.ChatID, receipt.WorkspaceID).Scan(&page)
	}
	if !artifactRefID.MatchString(page) || !ownPrivateChatMessage(ctx, tx, receipt, "") || !craftNativeDocument(ctx, tx, receipt.WorkspaceID, page) {
		return nil
	}
	viewer, err := h.delegableViewer(ctx, receipt.WorkspaceID, receipt.UserID)
	if err != nil {
		return err
	}
	if ok, err := h.delegableRead(ctx, receipt.WorkspaceID, page, viewer); err != nil || !ok {
		return err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO craft_agent_consent_off(ref,workspace_id,chat_id,human_user_id,page_id,created_at)
 VALUES(?,?,?,?,?,?) ON CONFLICT(ref,workspace_id) DO NOTHING`,
		ref, receipt.WorkspaceID, receipt.ChatID, receipt.UserID, page, tsformat.Format(time.Now().UTC())); err != nil {
		return err
	}
	return tx.Commit()
}

// mentionsFileName reports whether text (lower case) names the file name
// (lower case) as a whole: not inside a longer name or word ("offer.docx"
// is not named by "counteroffer.docx" or "offer.docx.bak") (review L1).
// craftDocumentNamed: text (lower case) names the chat document by its page
// name, its uploaded file's name, or its page name with that file's
// extension.
func craftDocumentNamed(text, title, filename string) bool {
	title = strings.ToLower(strings.TrimSpace(title))
	filename = strings.ToLower(strings.TrimSpace(filename))
	names := []string{title, filename}
	if ext := path.Ext(filename); ext != "" && title != "" && !strings.HasSuffix(title, ext) {
		names = append(names, title+ext)
	}
	for _, n := range names {
		if len([]rune(n)) >= 3 && mentionsFileName(text, n) {
			return true
		}
	}
	return false
}

func mentionsFileName(text, name string) bool {
	part := func(r rune) bool {
		return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '-' || r == '.' || r == '/' || r == '\\'
	}
	for from := 0; ; {
		i := strings.Index(text[from:], name)
		if i < 0 {
			return false
		}
		start, end := from+i, from+i+len(name)
		before, _ := utf8.DecodeLastRuneInString(text[:start])
		after, _ := utf8.DecodeRuneInString(text[end:])
		// A sentence may end right after the name: "fix offer.docx."
		trailingDot := after == '.' && !part(func() rune { r, _ := utf8.DecodeRuneInString(text[end+1:]); return r }())
		if (start == 0 || !part(before)) && (end == len(text) || !part(after) || trailingDot) {
			return true
		}
		from = start + 1
	}
}

// CraftApplicationOf names the Craft application of a native document in the
// receipt's workspace ("" for a page that is not one). The bridge uses it to
// describe an attached document by what it is, not as a Sheet.
func (h *PageHandler) CraftApplicationOf(ctx context.Context, receipt *chataudience.Receipt, page string) string {
	if receipt == nil || !artifactRefID.MatchString(page) {
		return ""
	}
	var app string
	_ = h.db.QueryRowContext(ctx, `SELECT application_id FROM craft_native_documents WHERE page_id=? AND workspace_id=?`, page, receipt.WorkspaceID).Scan(&app)
	return app
}

// CraftAgentTools reports whether agents have tools for documents of app in
// the receipt's workspace: its craft_agent_tools_<app> flag is on.
func (h *PageHandler) CraftAgentTools(ctx context.Context, receipt *chataudience.Receipt, app string) (bool, error) {
	if receipt == nil {
		return false, errors.New("no receipt")
	}
	return craftagent.DBFlags{DB: h.db}.State(ctx, receipt.WorkspaceID, app)
}
