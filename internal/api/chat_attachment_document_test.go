package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/retention"

	"github.com/crewship-ai/crewship/internal/artifacts"
)

func (g *crewDocRig) openInChat(ctx context.Context, attachmentID string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/agent-doc/chats/chat-doc/attachments/"+attachmentID+"/document", nil).WithContext(ctx)
	req.SetPathValue("agentId", "agent-doc")
	req.SetPathValue("chatId", "chat-doc")
	req.SetPathValue("attachmentId", attachmentID)
	w := httptest.NewRecorder()
	g.d.chatAttachmentDocument(w, req)
	return w
}

func (g *crewDocRig) shareFromChat(ctx context.Context, attachmentID string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/agent-doc/chats/chat-doc/attachments/"+attachmentID+"/document/share", nil).WithContext(ctx)
	req.SetPathValue("agentId", "agent-doc")
	req.SetPathValue("chatId", "chat-doc")
	req.SetPathValue("attachmentId", attachmentID)
	w := httptest.NewRecorder()
	g.d.chatAttachmentDocumentShare(w, req)
	return w
}

// libraryLists reports whether the Artifacts library lists the page for the chat's person.
func (g *crewDocRig) libraryLists(t *testing.T, pageID string) bool {
	t.Helper()
	req := pagesRequest(t, http.MethodGet, "/api/v1/pages", g.f.wsID, g.f.userID, "MANAGER", "")
	w := httptest.NewRecorder()
	g.d.human.pages.List(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("library: %d %s", w.Code, w.Body)
	}
	var rows []struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &rows); err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if row.ID == pageID {
			return true
		}
	}
	return false
}

func (g *crewDocRig) chatAttachment(t *testing.T, id, filename string, data []byte) {
	t.Helper()
	sum := sha256.Sum256(data)
	mustExec(t, g.f.db, `INSERT INTO attachments (id, workspace_id, owner_type, chat_id, filename, content_type, size_bytes, sha256, storage_key, uploaded_by_user_id, state)
		VALUES (?, ?, 'chat', 'chat-doc', ?, 'application/octet-stream', ?, ?, ?, ?, 'stored')`,
		id, g.f.wsID, filename, len(data), hex.EncodeToString(sum[:]), g.crew+"/alex/attachments/chat-doc/"+id+"/"+filename, g.f.userID)
}

// Clicking a workbook attached in the chat makes the chat's Sheet from the
// stored file: private to the person whose private chat it is, referenced by
// the chat, kept with its agent, and the same document every time. The
// Artifacts library leaves it out until it is shared as an artifact.
func TestChatAttachmentDocumentIsTheChatsOwnSheet(t *testing.T) {
	g := newCrewDocRig(t)
	w := g.openInChat(g.upload, "att-doc")
	if w.Code != http.StatusCreated {
		t.Fatalf("open: %d %s", w.Code, w.Body)
	}
	var got craftNativeInitializeResponse
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || got.Version != "1" || got.PageID == "" || !got.ChatRef {
		t.Fatalf("response %+v %v", got, err)
	}
	var owner, state, name, application string
	var private bool
	if err := g.f.db.QueryRow(`SELECT p.owner_user_id, p.private_audience, p.name, d.state, d.application FROM chat_attachment_documents d JOIN pages p ON p.id=d.page_id WHERE d.attachment_id='att-doc' AND d.chat_id='chat-doc'`).
		Scan(&owner, &private, &name, &state, &application); err != nil {
		t.Fatal(err)
	}
	if owner != g.f.userID || !private || state != "ready" || name != "Plán Q1" || application != "gridcraft" {
		t.Fatalf("document: owner=%s private=%v state=%s name=%q app=%s", owner, private, state, name, application)
	}
	v := artifacts.NewVersionStore(g.f.db, artifacts.VersionOptions{Enabled: true, ContentType: "gridcraft"})
	m, err := v.ReadVersion(t.Context(), artifacts.VersionKey{WorkspaceID: g.f.wsID, PageID: got.PageID}, 1, func(context.Context, *sql.Tx) (string, error) { return "user:" + g.f.userID, nil })
	if err != nil || !bytes.Equal(m.Files[m.EntryPoint].Content, g.file) {
		t.Fatalf("version 1 is not the attached file: %v", err)
	}
	if n := g.count(t, `SELECT count(*) FROM artifact_chat_refs WHERE chat_id='chat-doc' AND page_id=?`, got.PageID); n != 1 {
		t.Fatalf("chat reference: %d", n)
	}
	if n := g.count(t, `SELECT count(*) FROM agent_files WHERE agent_id='agent-doc' AND page_id=? AND removed_at IS NULL`, got.PageID); n != 1 {
		t.Fatalf("agent file: %d", n)
	}

	// The same attachment opens the same document.
	again := g.openInChat(g.upload, "att-doc")
	var doc chatAttachmentDocumentResponse
	if again.Code != http.StatusOK || json.Unmarshal(again.Body.Bytes(), &doc) != nil || doc.PageID != got.PageID || doc.State != "ready" || doc.Shared {
		t.Fatalf("asking again: %d %s", again.Code, again.Body)
	}
	if n := g.count(t, `SELECT count(*) FROM chat_attachment_documents WHERE chat_id='chat-doc'`); n != 1 {
		t.Fatalf("documents: %d", n)
	}

	// Not in the Artifacts library while it stays in the chat; listed once shared.
	if g.libraryLists(t, got.PageID) {
		t.Fatal("the library lists a chat's document that was not shared")
	}
	if w := g.shareFromChat(g.upload, "att-doc"); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"shared":true`) {
		t.Fatalf("share: %d %s", w.Code, w.Body)
	}
	if !g.libraryLists(t, got.PageID) {
		t.Fatal("the library leaves out a document shared as an artifact")
	}
}

// Refused because too many documents are being made, an opening leaves nothing
// behind, so the page may ask again: it then makes the file's one document.
func TestChatAttachmentDocumentAskedAgainAfterBusyIsMadeOnce(t *testing.T) {
	g := newCrewDocRig(t)
	for name, busy := range map[string]int{"this person": 2, "the workspace": 4} {
		expiry := time.Now().Add(time.Minute).UTC().Format(time.RFC3339Nano)
		for i := range busy {
			actor := fmt.Sprintf("someone-%d", i)
			if name == "this person" {
				actor = g.f.userID
			}
			mustExec(t, g.f.db, `INSERT INTO artifact_storage_reservations(id,workspace_id,page_id,bytes,created_at,expires_at,actor) VALUES(?,?,NULL,1,?,?,?)`,
				fmt.Sprintf("busy-%d", i), g.f.wsID, expiry, expiry, actor)
		}
		pages := g.count(t, `SELECT count(*) FROM pages`)
		for range 2 {
			w := g.openInChat(g.upload, "att-doc")
			if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") != "5" || !strings.Contains(w.Body.String(), `"code":"artifact_storage_busy"`) {
				t.Fatalf("%s at its limit: %d %q %s", name, w.Code, w.Header().Get("Retry-After"), w.Body)
			}
		}
		if made, left := g.count(t, `SELECT count(*) FROM chat_attachment_documents`), g.count(t, `SELECT count(*) FROM pages`); made != 0 || left != pages {
			t.Fatalf("%s at its limit left %d documents and %d pages, had %d", name, made, left, pages)
		}
		mustExec(t, g.f.db, `DELETE FROM artifact_storage_reservations`)
	}
	if w := g.openInChat(g.upload, "att-doc"); w.Code != http.StatusCreated {
		t.Fatalf("asked again with room: %d %s", w.Code, w.Body)
	}
	if w := g.openInChat(g.upload, "att-doc"); w.Code != http.StatusOK {
		t.Fatalf("asked once more: %d %s", w.Code, w.Body)
	}
	if n := g.count(t, `SELECT count(*) FROM chat_attachment_documents WHERE attachment_id='att-doc'`); n != 1 {
		t.Fatalf("documents: %d", n)
	}
}

// Someone outside the chat's audience gets the chat's 404 and nothing is made;
// only the server may initialize a chat file's document.
func TestChatAttachmentDocumentStaysWithTheChatsAudience(t *testing.T) {
	g := newCrewDocRig(t)
	if w := g.openInChat(g.colleague, "att-doc"); w.Code != http.StatusNotFound {
		t.Fatalf("not in the chat: %d %s", w.Code, w.Body)
	}
	if n := g.count(t, `SELECT count(*) FROM chat_attachment_documents`); n != 0 {
		t.Fatalf("made for a non-member: %d", n)
	}
	w := g.openInChat(g.upload, "att-doc")
	if w.Code != http.StatusCreated {
		t.Fatalf("open: %d %s", w.Code, w.Body)
	}
	var got craftNativeInitializeResponse
	_ = json.Unmarshal(w.Body.Bytes(), &got)
	// A non-member can neither reach the made document through the chat nor share it.
	if w := g.openInChat(g.colleague, "att-doc"); w.Code != http.StatusNotFound {
		t.Fatalf("non-member after it was made: %d %s", w.Code, w.Body)
	}
	if w := g.shareFromChat(g.colleague, "att-doc"); w.Code != http.StatusNotFound {
		t.Fatalf("non-member share: %d %s", w.Code, w.Body)
	}
	// The chat's document is private to the chat's person: a colleague cannot read the Page.
	if _, err := g.d.human.pages.loadPageForRead(withUser(withWorkspace(t.Context(), g.f.wsID, "MEMBER"), &AuthUser{ID: "doc-colleague"}), g.f.wsID, "@"+got.PageID); err == nil {
		t.Fatal("a colleague outside the chat can read its document")
	}
	if ok, err := chatAttachmentInitializeAllowed(t.Context(), g.f.db, g.f.wsID, got.PageID, nil); err != nil || ok {
		t.Fatalf("a plain initialize of a chat file's document: allowed=%v err=%v", ok, err)
	}
}

// Files no Craft application opens and an application that isn't running
// (Word, PDF, CAD) say why, and nothing is made.
func TestChatAttachmentDocumentRefusesWhatCannotOpen(t *testing.T) {
	g := newCrewDocRig(t)
	g.chatAttachment(t, "att-docx", "Notes.docx", []byte("PK\x03\x04docx"))
	g.chatAttachment(t, "att-dxf", "Plan.dxf", []byte("0\nSECTION\n"))
	g.chatAttachment(t, "att-pdf", "Report.pdf", []byte("%PDF-1.7"))
	g.chatAttachment(t, "att-txt", "Notes.txt", []byte("plain notes"))
	for _, c := range []struct {
		id, code string
		status   int
		says     string
	}{
		{"att-docx", "app_off", http.StatusConflict, "Word isn't available on this server."},
		{"att-txt", "unsupported", http.StatusUnprocessableEntity, "No Craft application"},
		{"att-pdf", "app_off", http.StatusConflict, "PDF isn't available on this server."},
		{"att-dxf", "app_off", http.StatusConflict, "CAD isn't available on this server."},
	} {
		w := g.openInChat(g.upload, c.id)
		if w.Code != c.status || !strings.Contains(w.Body.String(), `"code":"`+c.code+`"`) || !strings.Contains(w.Body.String(), c.says) {
			t.Errorf("%s: %d %s", c.id, w.Code, w.Body)
		}
	}
	if n := g.count(t, `SELECT count(*) FROM chat_attachment_documents`); n != 0 {
		t.Fatalf("made: %d", n)
	}
}

func TestChatDocumentCatalogAfterChatRemoval(t *testing.T) {
	for _, path := range []string{"delete", "retention"} {
		t.Run(path, func(t *testing.T) {
			g := newCrewDocRig(t)
			hidden := g.openChatDocPage(t)
			g.chatAttachment(t, "shared-doc", "Shared.xlsx", g.file)
			w := g.openInChat(g.upload, "shared-doc")
			var shared craftNativeInitializeResponse
			if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &shared) != nil {
				t.Fatalf("open: %d %s", w.Code, w.Body)
			}
			if w := g.shareFromChat(g.upload, "shared-doc"); w.Code != http.StatusOK {
				t.Fatalf("share: %d %s", w.Code, w.Body)
			}
			if path == "retention" {
				_, _, err := retention.SweepChats(t.Context(), g.f.db, g.f.wsID, 1, time.Now().Add(72*time.Hour))
				if err != nil {
					t.Fatal(err)
				}
			} else {
				h := &AgentHandler{db: g.f.db, logger: newTestLogger()}
				if rr := deleteChatReq(t, h, g.f.userID, g.f.wsID, "MANAGER", "agent-doc", "chat-doc"); rr.Code != http.StatusNoContent {
					t.Fatalf("delete: %d %s", rr.Code, rr.Body)
				}
			}
			if g.count(t, `SELECT count(*) FROM chats WHERE id='chat-doc'`) != 0 || g.count(t, `SELECT count(*) FROM pages WHERE id IN (?,?) AND private_audience=1`, hidden, shared.PageID) != 2 {
				t.Fatal("chat should be gone and both private pages retained")
			}
			if g.libraryLists(t, hidden) || !g.libraryLists(t, shared.PageID) {
				t.Fatal("chat removal changed catalog visibility")
			}
		})
	}
}
