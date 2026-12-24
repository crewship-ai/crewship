package api

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/chatqueue"
)

// whileWriting runs read while another transaction holds the write lock, so a
// read that asks for that lock, or that writes, ends with the context.
func whileWriting(t *testing.T, db *sql.DB, what string, read func(context.Context) error) {
	t.Helper()
	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE workspaces SET name=name`); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := read(ctx); err != nil {
		t.Errorf("%s waits for a writer: %v", what, err)
	}
}

func TestCraftConfirmationIsReadWhileSomebodyWrites(t *testing.T) {
	r := newCraftConfirmRig(t)
	whileWriting(t, r.db, "the question on the card", func(ctx context.Context) error {
		q, err := r.m.craftConfirmation(ctx, r.a.WorkspaceID, r.a.ChatID, r.a.AgentID, r.a.HumanUserID, r.id, time.Now())
		if err == nil && q.view.State != "pending" {
			err = fmt.Errorf("state %s", q.view.State)
		}
		return err
	})
	whileWriting(t, r.db, "the card", func(deadline context.Context) error {
		ctx, cancel := context.WithCancel(r.person(r.a.HumanUserID, r.source))
		defer cancel()
		defer context.AfterFunc(deadline, cancel)()
		req := httptest.NewRequest(http.MethodGet, "/x", nil).WithContext(ctx)
		req.SetPathValue("agentId", r.a.AgentID)
		req.SetPathValue("chatId", r.a.ChatID)
		req.SetPathValue("confirmationId", r.id)
		w := httptest.NewRecorder()
		r.m.confirmation(w, req)
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"pending"`) {
			return fmt.Errorf("%d %s", w.Code, w.Body)
		}
		return nil
	})
}

func TestCraftDocumentBesideTheChatIsReadWhileSomebodyWrites(t *testing.T) {
	r := newChatRunSheetRig(t, true)
	f, db := r.f, r.f.rig.db
	craftMessageWordVersion(t, f, `{"v":1}`)
	mustExec(t, db, `UPDATE pages SET name='Brief.docx' WHERE id='word-own'`)
	whileWriting(t, db, "the open document", func(ctx context.Context) error {
		doc, err := f.pages.OpenCraftPage(ctx, f.receipt, chatqueue.OpenDocumentRequest{PageID: "word-own"})
		if err == nil && doc.PageID != "word-own" {
			err = fmt.Errorf("opened %+v", doc)
		}
		return err
	})
	mustExec(t, db, `INSERT INTO chat_attachment_documents(page_id,workspace_id,chat_id,source_sha256,application,state) VALUES('word-own',?,?,?,'wordcraft','ready')`, f.a.WorkspaceID, f.a.ChatID, strings.Repeat("d", 64))
	whileWriting(t, db, "the named document", func(ctx context.Context) error {
		page, _, err := f.pages.NamedCraftDocument(ctx, f.receipt, "Fix brief.docx")
		if err == nil && page != "word-own" {
			err = fmt.Errorf("named %q", page)
		}
		return err
	})
}
