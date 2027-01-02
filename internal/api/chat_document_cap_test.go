package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/pages"
)

// fillHiddenDocuments brings the workspace to n documents opened from chats
// whose chat is gone: they stay hidden from the library and keep counting.
func (g *crewDocRig) fillHiddenDocuments(t *testing.T, n int) {
	t.Helper()
	for i := g.count(t, `SELECT count(*) FROM pages WHERE workspace_id=? AND chat_document_hidden=1`, g.f.wsID); i < n; i++ {
		id := fmt.Sprintf("hidden-%d", i)
		mustExec(t, g.f.db, `INSERT INTO pages(id,workspace_id,slug,name,owner_user_id,spec_json,created_at,updated_at,chat_document_hidden) VALUES(?,?,?,'Hidden',?,'{}','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z',1)`, id, g.f.wsID, id, g.f.userID)
	}
}

func (g *crewDocRig) wantChatDocumentsLimit(t *testing.T, w *httptest.ResponseRecorder, limit int) {
	t.Helper()
	var got struct {
		Error  string         `json:"error"`
		Code   string         `json:"code"`
		Detail map[string]int `json:"detail"`
	}
	if w.Code != http.StatusUnprocessableEntity || json.Unmarshal(w.Body.Bytes(), &got) != nil || got.Code != "chat_documents_limit" {
		t.Fatalf("want 422 chat_documents_limit, got %d %s", w.Code, w.Body)
	}
	if got.Detail["chat_documents_limit"] != limit || !strings.Contains(got.Error, fmt.Sprintf("limit of %d documents opened from chats", limit)) {
		t.Fatalf("refusal %+v", got)
	}
	// Most of them are private to other people: their number is not told.
	if len(got.Detail) != 1 || strings.Contains(w.Body.String(), strconv.Itoa(g.count(t, `SELECT count(*) FROM pages WHERE workspace_id=? AND chat_document_hidden=1`, g.f.wsID))) {
		t.Fatalf("the refusal tells how many documents there are: %s", w.Body)
	}
}

// A library full of pages does not stop a chat's files from opening, and the
// documents opened from chats take no room from the library.
func TestChatDocumentsAreOutsideThePageCap(t *testing.T) {
	g := newCrewDocRig(t)
	h := g.d.human.pages
	setPageCap(t, h, 10)
	fillPages(t, h, g.f.wsID, g.f.userID, 9)
	g.fillHiddenDocuments(t, 40)
	if err := pages.CheckCap(t.Context(), g.f.db, g.f.wsID); err != nil {
		t.Fatalf("documents opened from chats took the room of a page: %v", err)
	}
	mustExec(t, g.f.db, `INSERT INTO pages(id,workspace_id,slug,name,owner_user_id,spec_json,created_at,updated_at) VALUES('last',?,'last','Last',?,'{}','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z')`, g.f.wsID, g.f.userID)
	if _, ok := pagesLimitFrom(pages.CheckCap(t.Context(), g.f.db, g.f.wsID)); !ok {
		t.Fatal("the library is not full")
	}
	g.openChatDocPage(t)
}

// Their own cap is ten times the page cap, the default one included. A
// document that is already made still opens at the cap.
func TestChatDocumentCapStopsALoop(t *testing.T) {
	for _, limit := range []int{pages.DefaultMaxPagesPerWorkspace, 10} {
		t.Run(fmt.Sprintf("page_limit_%d", limit), func(t *testing.T) {
			g := newCrewDocRig(t)
			setPageCap(t, g.d.human.pages, limit)
			g.fillHiddenDocuments(t, 10*limit-1)
			g.openChatDocPage(t)
			g.chatAttachment(t, "one-more", "More.xlsx", g.file)
			// Over the cap, as after lowering it, so that the count and the limit differ.
			g.fillHiddenDocuments(t, 10*limit+7)
			g.wantChatDocumentsLimit(t, g.openInChat(g.upload, "one-more"), 10*limit)
			if n := g.count(t, `SELECT count(*) FROM chat_attachment_documents WHERE attachment_id='one-more'`); n != 0 {
				t.Fatalf("made: %d", n)
			}
			if w := g.openInChat(g.upload, "att-doc"); w.Code != http.StatusOK {
				t.Fatalf("open again: %d %s", w.Code, w.Body)
			}
		})
	}
}

// Shared as an artifact, the document counts as a page: refused when the
// library is full, with nothing changed, and allowed once there is room.
func TestSharingAChatDocumentNeedsRoomForAPage(t *testing.T) {
	g := newCrewDocRig(t)
	h := g.d.human.pages
	setPageCap(t, h, 10)
	page := g.openChatDocPage(t)
	fillPages(t, h, g.f.wsID, g.f.userID, 11) // ten pages and the hidden document
	wantCapRefusal(t, g.shareFromChat(g.upload, "att-doc"), 10)
	if g.count(t, `SELECT count(*) FROM chat_attachment_documents WHERE page_id=? AND shared_at IS NULL`, page) != 1 || g.libraryLists(t, page) {
		t.Fatal("the refused share changed the document")
	}
	mustExec(t, g.f.db, `DELETE FROM pages WHERE id='fill-5'`)
	if w := g.shareFromChat(g.upload, "att-doc"); w.Code != http.StatusOK {
		t.Fatalf("share: %d %s", w.Code, w.Body)
	}
	if _, ok := pagesLimitFrom(pages.CheckCap(t.Context(), g.f.db, g.f.wsID)); !ok {
		t.Fatal("the shared document does not count as a page")
	}
	// Shared already: nothing more is needed.
	if w := g.shareFromChat(g.upload, "att-doc"); w.Code != http.StatusOK {
		t.Fatalf("share again: %d %s", w.Code, w.Body)
	}
}
