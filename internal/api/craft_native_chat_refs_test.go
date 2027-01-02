package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func (s *chatRunScenario) chatRefs(chat, cursor string, limit string) (int, chatArtifactRefsPage) {
	s.t.Helper()
	var role string
	if err := s.f.rig.db.QueryRow(`SELECT role FROM workspace_members WHERE workspace_id=? AND user_id=?`, s.f.a.WorkspaceID, s.f.a.HumanUserID).Scan(&role); err != nil {
		s.t.Fatal(err)
	}
	router := &Router{db: s.f.rig.db, logger: newTestLogger()}
	url := "/api/v1/chats/" + chat + "/artifact-refs?limit=" + limit
	if cursor != "" {
		url += "&cursor=" + cursor
	}
	req := httptest.NewRequest(http.MethodGet, url, nil).WithContext(context.WithValue(s.human, ctxRole, role))
	req.SetPathValue("chatId", chat)
	w := httptest.NewRecorder()
	router.chatArtifactRefs(s.m.human)(w, req)
	var out chatArtifactRefsPage
	if w.Code == 200 && json.Unmarshal(w.Body.Bytes(), &out) != nil {
		s.t.Fatalf("body %s", w.Body)
	}
	return w.Code, out
}

func (s *chatRunScenario) attachOnly(pages ...string) {
	s.t.Helper()
	if err := s.trySend("Look at this", pages...); !errors.Is(err, errScenarioModel) {
		s.t.Fatalf("the message did not reach a run: %v", err)
	}
}

func refPages(p chatArtifactRefsPage) []string {
	out := []string{}
	for _, r := range p.Refs {
		out = append(out, r.PageID)
	}
	return out
}

func TestChatArtifactRefsListWhatThePersonAttachedAndMaySee(t *testing.T) {
	s := newChatRunScenario(t, true)
	s.seedSheet("sheet-second", s.f.a.HumanUserID)
	s.attachOnly("sheet-own", "sheet-second")

	code, page := s.chatRefs(s.f.a.ChatID, "", "100")
	if code != 200 || len(page.Refs) != 2 || page.Refs[0].PageID != "sheet-own" || page.Refs[0].Slug != "sheet-own" || page.Refs[0].Application != "gridcraft" || page.Refs[0].MessageID == "" || page.NextCursor != "" {
		t.Fatalf("%d %+v", code, page)
	}

	// One at a time: the cursor carries on after the first.
	code, first := s.chatRefs(s.f.a.ChatID, "", "1")
	if code != 200 || len(first.Refs) != 1 || first.NextCursor == "" {
		t.Fatalf("first page %d %+v", code, first)
	}
	code, second := s.chatRefs(s.f.a.ChatID, first.NextCursor, "1")
	if code != 200 || len(second.Refs) != 1 || second.Refs[0].PageID == first.Refs[0].PageID {
		t.Fatalf("second page %d %+v", code, second)
	}

	// A page the person may no longer see is neither listed nor counted.
	other := s.f.rig.adminID
	if other == s.f.a.HumanUserID {
		other = s.f.rig.userID
	}
	mustExec(t, s.f.rig.db, `UPDATE workspace_members SET role='MEMBER' WHERE workspace_id=? AND user_id=?`, s.f.a.WorkspaceID, s.f.a.HumanUserID)
	mustExec(t, s.f.rig.db, `UPDATE pages SET owner_user_id=? WHERE id='sheet-own'`, other)
	code, first = s.chatRefs(s.f.a.ChatID, "", "1")
	if code != 200 || len(first.Refs) != 1 || first.Refs[0].PageID != "sheet-second" || first.NextCursor != "" {
		t.Fatalf("hidden page shows or is counted: %d %+v", code, first)
	}

	// A deleted page is gone with its references.
	mustExec(t, s.f.rig.db, `DELETE FROM pages WHERE id='sheet-second'`)
	if code, page = s.chatRefs(s.f.a.ChatID, "", "100"); code != 200 || len(page.Refs) != 0 {
		t.Fatalf("deleted page: %d %v", code, refPages(page))
	}
}

func TestChatArtifactRefsSomeoneElsesChatIsMissing(t *testing.T) {
	s := newChatRunScenario(t, true)
	s.attachOnly("sheet-own")
	if code, _ := s.chatRefs("chat-that-does-not-exist", "", "100"); code != 404 {
		t.Fatalf("missing chat: %d", code)
	}
	// The same chat started by someone else, for a MEMBER (an OWNER or ADMIN
	// reads every private chat by the chat rules, and sees what they show).
	other := s.f.rig.adminID
	if other == s.f.a.HumanUserID {
		other = s.f.rig.userID
	}
	mustExec(t, s.f.rig.db, `UPDATE workspace_members SET role='MEMBER' WHERE workspace_id=? AND user_id=?`, s.f.a.WorkspaceID, s.f.a.HumanUserID)
	mustExec(t, s.f.rig.db, `UPDATE chats SET created_by=? WHERE id=?`, other, s.f.a.ChatID)
	if code, _ := s.chatRefs(s.f.a.ChatID, "", "100"); code != 404 {
		t.Fatalf("someone else's chat: %d", code)
	}
	for _, bad := range []string{"0", "101", "x"} {
		if code, _ := s.chatRefs(s.f.a.ChatID, "", bad); code != 400 && code != 404 {
			t.Fatalf("limit %s: %d", bad, code)
		}
	}
}

// A Sheet opened from a file in the chat is listed at once, as an upload; once a message attaches
// it, it is listed once, as that message's.
func TestChatArtifactRefsListASheetOpenedFromAFileInTheChat(t *testing.T) {
	s := newChatRunScenario(t, true)
	s.seedSheet("sheet-upload", s.f.a.HumanUserID)
	mustExec(t, s.f.rig.db, `INSERT INTO artifact_chat_refs(chat_id,page_id,workspace_id,human_user_id,created_at) VALUES(?,?,?,?,?)`,
		s.f.a.ChatID, "sheet-upload", s.f.a.WorkspaceID, s.f.a.HumanUserID, "2026-11-26T10:00:00.000Z")
	code, page := s.chatRefs(s.f.a.ChatID, "", "100")
	if code != 200 || len(page.Refs) != 1 || page.Refs[0].PageID != "sheet-upload" || page.Refs[0].Source != "upload" || page.Refs[0].MessageID != "" || page.Refs[0].Slug != "sheet-upload" {
		t.Fatalf("upload %d %+v", code, page)
	}
	s.attachOnly("sheet-upload")
	code, page = s.chatRefs(s.f.a.ChatID, "", "100")
	if code != 200 || len(page.Refs) != 1 || page.Refs[0].Source != "message" || page.Refs[0].MessageID == "" {
		t.Fatalf("attached %d %+v", code, page)
	}
	// Paging over an upload row carries on after it.
	s.seedSheet("sheet-later", s.f.a.HumanUserID)
	mustExec(t, s.f.rig.db, `INSERT INTO artifact_chat_refs(chat_id,page_id,workspace_id,human_user_id,created_at) VALUES(?,?,?,?,?)`,
		s.f.a.ChatID, "sheet-later", s.f.a.WorkspaceID, s.f.a.HumanUserID, "2026-11-26T09:00:00.000Z")
	code, first := s.chatRefs(s.f.a.ChatID, "", "1")
	if code != 200 || len(first.Refs) != 1 || first.Refs[0].PageID != "sheet-later" || first.NextCursor == "" {
		t.Fatalf("first %d %+v", code, first)
	}
	code, second := s.chatRefs(s.f.a.ChatID, first.NextCursor, "1")
	if code != 200 || len(second.Refs) != 1 || second.Refs[0].PageID != "sheet-upload" {
		t.Fatalf("second %d %+v", code, second)
	}
}

// What an agent made in the chat is listed once its first version is stored, and once only when a
// message attaches it later. A design connected to the chat was not made there.
func TestChatArtifactRefsListWhatAnAgentMadeInTheChat(t *testing.T) {
	s := newChatRunScenario(t, true)
	origin := func(page, message string) {
		s.seedSheet(page, s.f.a.HumanUserID)
		mustExec(t, s.f.rig.db, `INSERT INTO artifact_project_origins(page_id,workspace_id,human_user_id,chat_id,agent_id,message_id,created_at) VALUES(?,?,?,?,?,?,?)`,
			page, s.f.a.WorkspaceID, s.f.a.HumanUserID, s.f.a.ChatID, s.f.a.AgentID, message, "2026-12-23T10:00:00.000Z")
	}
	origin("made-ready", "m1")
	origin("made-preparing", "m1")
	origin("connected", "")
	for page, state := range map[string]string{"made-ready": "ready", "made-preparing": "preparing"} {
		mustExec(t, s.f.rig.db, `INSERT INTO craft_agent_created_documents(page_id,workspace_id,run_id,request_id,params_sha256,application,state,created_at) VALUES(?,?,'run-refs',?,?,'gridcraft',?,?)`,
			page, s.f.a.WorkspaceID, page, strings.Repeat("a", 64), state, "2026-12-23T10:00:00.000Z")
	}
	code, page := s.chatRefs(s.f.a.ChatID, "", "100")
	if code != 200 || len(page.Refs) != 1 || page.Refs[0].PageID != "made-ready" || page.Refs[0].Source != "created" || page.Refs[0].MessageID != "" {
		t.Fatalf("created %d %+v", code, page)
	}
	s.attachOnly("made-ready")
	if code, page = s.chatRefs(s.f.a.ChatID, "", "100"); code != 200 || len(page.Refs) != 1 || page.Refs[0].Source != "message" {
		t.Fatalf("attached %d %+v", code, page)
	}
	// Someone else's private page is not listed, whatever the origin says.
	other := s.f.rig.adminID
	if other == s.f.a.HumanUserID {
		other = s.f.rig.userID
	}
	mustExec(t, s.f.rig.db, `UPDATE workspace_members SET role='MEMBER' WHERE workspace_id=? AND user_id=?`, s.f.a.WorkspaceID, s.f.a.HumanUserID)
	mustExec(t, s.f.rig.db, `UPDATE craft_agent_created_documents SET state='ready' WHERE page_id='made-preparing'`)
	mustExec(t, s.f.rig.db, `UPDATE pages SET owner_user_id=? WHERE id='made-preparing'`, other)
	if code, page = s.chatRefs(s.f.a.ChatID, "", "100"); code != 200 || len(page.Refs) != 1 || page.Refs[0].PageID != "made-ready" {
		t.Fatalf("hidden %d %v", code, refPages(page))
	}
}

// A page attached by several messages is loaded and authorized once per
// request, yet every message's reference is still listed with the page's
// details, and a page the person may not see stays hidden on every row.
func TestChatArtifactRefsRepeatedPageListsEveryMessage(t *testing.T) {
	s := newChatRunScenario(t, true)
	s.attachOnly("sheet-own")
	// A second message of the chat attaching the same Sheet: a copy of the
	// first message under a new id, referenced a moment later.
	tx, err := s.f.rig.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`CREATE TEMP TABLE repeat_msg AS SELECT m.* FROM conversation_messages m JOIN artifact_message_refs r ON r.message_id = m.id WHERE r.page_id = 'sheet-own'`,
		`UPDATE repeat_msg SET id = 'msg-repeat'`,
		`INSERT INTO conversation_messages SELECT * FROM repeat_msg`,
		`INSERT INTO artifact_message_refs (message_id, workspace_id, human_user_id, chat_id, page_id, created_at)
			SELECT 'msg-repeat', workspace_id, human_user_id, chat_id, page_id, strftime('%Y-%m-%dT%H:%M:%fZ', created_at, '+1 second') FROM artifact_message_refs WHERE page_id = 'sheet-own'`,
		`DROP TABLE repeat_msg`,
	} {
		if _, err := tx.Exec(q); err != nil {
			_ = tx.Rollback()
			t.Fatalf("%s: %v", q, err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	code, page := s.chatRefs(s.f.a.ChatID, "", "100")
	if code != 200 || len(page.Refs) != 2 {
		t.Fatalf("%d %+v", code, page)
	}
	for _, r := range page.Refs {
		if r.PageID != "sheet-own" || r.Slug != "sheet-own" || r.Application != "gridcraft" || r.MessageID == "" {
			t.Fatalf("repeated ref %+v", r)
		}
	}
	if page.Refs[0].MessageID == page.Refs[1].MessageID {
		t.Fatalf("one message listed twice: %+v", page.Refs)
	}

	other := s.f.rig.adminID
	if other == s.f.a.HumanUserID {
		other = s.f.rig.userID
	}
	mustExec(t, s.f.rig.db, `UPDATE workspace_members SET role='MEMBER' WHERE workspace_id=? AND user_id=?`, s.f.a.WorkspaceID, s.f.a.HumanUserID)
	mustExec(t, s.f.rig.db, `UPDATE pages SET owner_user_id=? WHERE id='sheet-own'`, other)
	if code, page = s.chatRefs(s.f.a.ChatID, "", "100"); code != 200 || len(page.Refs) != 0 {
		t.Fatalf("hidden repeated page: %d %v", code, refPages(page))
	}
}
