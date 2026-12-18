package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/auth/internaltoken"
	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/runauthority"
)

func (d chatAttachmentDoor) list(t *testing.T, extra string) *httptest.ResponseRecorder {
	t.Helper()
	q := "workspace_id=" + d.queryWS + "&agent_id=" + d.queryAgent + "&run_id=" + d.qRun + extra
	req := httptest.NewRequest(http.MethodGet, "/api/v1/internal/agent-attachments?"+q, nil)
	req.RemoteAddr = "127.0.0.1:1234"
	req.Header.Set("X-Internal-Token", d.internalTok)
	req.Header.Set("X-Crewship-Run-Token", d.runTok)
	rr := httptest.NewRecorder()
	d.host.requireInternal(withHostChatOrigin(http.HandlerFunc(d.door.List))).ServeHTTP(rr, req)
	return rr
}

func decodeChatAttachmentList(t *testing.T, rr *httptest.ResponseRecorder) chatAttachmentListResponse {
	t.Helper()
	if rr.Code != http.StatusOK {
		t.Fatalf("list: %d %s", rr.Code, rr.Body.String())
	}
	var out chatAttachmentListResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// fencedName reports whether a listed name is the given file name inside the
// untrusted fence.
func fencedName(got, want string) bool {
	return strings.HasPrefix(got, "<untrusted") && strings.Contains(got, `source="attachment_filename"`) && strings.Contains(got, "\n"+want+"\n")
}

func chatAttachmentListIDs(l chatAttachmentListResponse) string {
	ids := make([]string, 0, len(l.Attachments))
	for _, a := range l.Attachments {
		ids = append(ids, a.AttachmentID)
	}
	return strings.Join(ids, ",")
}

// A run of a private chat lists every stored file of that chat — the one its
// message carries, an upload made through the Files panel that no message
// names, and a document the agent made — and nothing of any other chat.
func TestInternalChatAttachmentList_PrivateChatListsItsOwnFiles(t *testing.T) {
	issues, ws, crew, lead, user := newInternalIssueHandler(t)
	db := issues.db
	execOrFatal(t, db, `UPDATE workspace_members SET role='MANAGER' WHERE user_id=?`, user)
	door := NewInternalChatAttachmentHandler(db, newTestLogger(), inboxTestMaster, t.TempDir())

	own := seedInboxPrivateRun(t, db, ws, crew, lead, user, "lst-chat-a", "lst-run-a", "look at my plan\n\nI've attached a file to this message. Its full path:\n\n- attachments/lst-chat-a/lst-msg/notes.txt")
	sameAgent := seedInboxPrivateRun(t, db, ws, crew, lead, user, "lst-chat-b", "lst-run-b", "another chat")
	otherAgent := seedInboxPrivateRun(t, db, ws, crew, "agent-worker", user, "lst-chat-c", "lst-run-c", "worker chat")

	seedBlobChatAttachment(t, door, ws, own.chat, "lst-msg", "notes.txt", "NOTES", attachmentStateStored)
	seedBlobChatAttachment(t, door, ws, own.chat, "lst-files", "apartment.dxf", "0\nSECTION", attachmentStateStored)
	seedBlobChatAttachment(t, door, ws, own.chat, "lst-agent", "summary.md", "# Summary", attachmentStateStored)
	execOrFatal(t, db, `UPDATE attachments SET uploaded_by_agent_id=? WHERE id='lst-agent'`, lead)
	execOrFatal(t, db, `UPDATE attachments SET created_at='2026-12-09T00:00:00Z' WHERE id='lst-files'`)
	execOrFatal(t, db, `UPDATE attachments SET created_at='2026-12-10T00:00:00Z' WHERE id='lst-agent'`)
	seedBlobChatAttachment(t, door, ws, own.chat, "lst-pending", "half.txt", "HALF", attachmentStatePending)
	seedBlobChatAttachment(t, door, ws, sameAgent.chat, "lst-b", "secret-b.txt", "B", attachmentStateStored)
	seedBlobChatAttachment(t, door, ws, otherAgent.chat, "lst-c", "secret-c.txt", "C", attachmentStateStored)
	// A legacy output row of the chat (before the blob store) is listed as
	// not readable, with no path: the read door does not serve it.
	execOrFatal(t, db, `INSERT INTO attachments
		(id, workspace_id, owner_type, chat_id, filename, content_type, size_bytes, sha256, storage_key, state, created_at)
		VALUES ('lst-output', ?, 'chat', ?, 'old.txt', 'text/plain', 3, ?, ?, 'stored', '2026-12-08T00:00:00Z')`,
		ws, own.chat, attachmentDigest([]byte("OLD")), crew+"/lead/attachments/"+own.chat+"/lst-output/old.txt")

	ownDoor := newChatAttachmentDoor(own, door)
	rr := ownDoor.list(t, "")
	if !strings.Contains(rr.Header().Get("Cache-Control"), "no-store") {
		t.Errorf("Cache-Control = %q", rr.Header().Get("Cache-Control"))
	}
	got := decodeChatAttachmentList(t, rr)
	if got.Scope != chatAttachmentListScopeChat || got.Total != 4 || chatAttachmentListIDs(got) != "lst-agent,lst-files,lst-output,lst-msg" || got.NextOffset != nil {
		t.Fatalf("own private chat: %+v", got)
	}
	files := got.Attachments[1]
	if !fencedName(files.Name, "apartment.dxf") || files.Size == nil || *files.Size != int64(len("0\nSECTION")) || files.Version != 1 || files.Application != "" ||
		files.CreatedAt != "2026-12-09T00:00:00Z" || files.ModifiedAt != files.CreatedAt || !files.CanRead || files.CanEdit || files.Open {
		t.Fatalf("Files upload row: %+v", files)
	}
	if legacy := got.Attachments[2]; !fencedName(legacy.Name, "old.txt") || legacy.CanRead || legacy.CanEdit {
		t.Fatalf("legacy output row: %+v", legacy)
	}
	if strings.Contains(rr.Body.String(), "SECTION") || strings.Contains(rr.Body.String(), "sha256") || strings.Contains(rr.Body.String(), "/lead/attachments/") {
		t.Fatalf("the list leaked content or digests: %s", rr.Body.String())
	}
	// can_read is exactly what the read door answers.
	for _, a := range got.Attachments {
		if rr := ownDoor.read(t, a.AttachmentID); (rr.Code == http.StatusOK) != a.CanRead {
			t.Fatalf("%s: can_read=%v but the read door answered %d", a.AttachmentID, a.CanRead, rr.Code)
		}
	}

	// The same agent's run of another chat and another agent's run see only
	// their own chats' files.
	if got := decodeChatAttachmentList(t, newChatAttachmentDoor(sameAgent, door).list(t, "")); chatAttachmentListIDs(got) != "lst-b" {
		t.Fatalf("another chat of the same agent: %+v", got)
	}
	if got := decodeChatAttachmentList(t, newChatAttachmentDoor(otherAgent, door).list(t, "")); chatAttachmentListIDs(got) != "lst-c" {
		t.Fatalf("another agent's chat: %+v", got)
	}

	// Keep the run and its files valid while varying one binding at a time.
	injected := ownDoor
	injected.queryWS = ""
	if ids := chatAttachmentListIDs(decodeChatAttachmentList(t, injected.list(t, ""))); ids != chatAttachmentListIDs(got) {
		t.Fatalf("omitted workspace did not use the token binding: %s", ids)
	}
	wrongWS := ownDoor
	wrongWS.queryWS = "other-workspace"
	wrongCrew := ownDoor
	wrongCrew.internalTok = internaltoken.DeriveCrewToken(inboxTestMaster, ws, "other-crew")
	wrongKey := ownDoor
	key := internaltoken.DeriveAgentRunKey(inboxTestMaster, ws, "other-crew")
	wrongKey.runTok = internaltoken.DeriveAgentRunToken(key, ws, lead, own.run)
	for _, tc := range []struct {
		name    string
		request chatAttachmentDoor
		want    int
	}{
		{"workspace mismatch", wrongWS, http.StatusForbidden},
		{"crew mismatch", wrongCrew, http.StatusNotFound},
		{"run signed by another crew", wrongKey, http.StatusNotFound},
	} {
		if rr := tc.request.list(t, ""); rr.Code != tc.want || strings.Contains(rr.Body.String(), "lst-") {
			t.Errorf("%s: %d %s", tc.name, rr.Code, rr.Body.String())
		}
	}

	// A forged run proof lists nothing and says nothing.
	forged := ownDoor
	forged.runTok = newChatAttachmentDoor(sameAgent, door).runTok
	if rr := forged.list(t, ""); rr.Code != http.StatusNotFound || strings.Contains(rr.Body.String(), "lst-") {
		t.Fatalf("another run's token: %d %s", rr.Code, rr.Body.String())
	}
	noProof := ownDoor
	noProof.runTok = ""
	if rr := noProof.list(t, ""); rr.Code != http.StatusNotFound {
		t.Fatalf("no run token: %d", rr.Code)
	}
}

// Pages and the name search: a stable newest-first order, an offset to the
// next page, a case-insensitive search in which LIKE wildcards are literal,
// and bad page parameters refused before anything is looked up.
func TestInternalChatAttachmentList_PagesAndSearch(t *testing.T) {
	issues, ws, crew, lead, user := newInternalIssueHandler(t)
	db := issues.db
	execOrFatal(t, db, `UPDATE workspace_members SET role='MANAGER' WHERE user_id=?`, user)
	door := NewInternalChatAttachmentHandler(db, newTestLogger(), inboxTestMaster, t.TempDir())
	own := seedInboxPrivateRun(t, db, ws, crew, lead, user, "pg-chat", "pg-run", "files")
	for i, name := range []string{"Plan-A.dxf", "plan_b.dxf", "budget.xlsx", "100%.txt", "notes.md", "PLÁN.dxf", "pla\u0301n-nfd.dxf"} {
		id := "pg-" + string(rune('1'+i))
		seedBlobChatAttachment(t, door, ws, own.chat, id, name, "content "+name, attachmentStateStored)
		execOrFatal(t, db, `UPDATE attachments SET created_at=? WHERE id=?`, "2026-12-0"+string(rune('1'+i))+"T00:00:00Z", id)
	}
	d := newChatAttachmentDoor(own, door)

	// Czech names: a non-ASCII query matches in any case, and a name
	// uploaded decomposed (NFD) matches its composed query.
	for _, q := range []string{"plán", "PLÁN", "Plá"} {
		if got := decodeChatAttachmentList(t, d.list(t, "&q="+url.QueryEscape(q))); got.Total != 2 || chatAttachmentListIDs(got) != "pg-7,pg-6" {
			t.Fatalf("search %q: %+v", q, got)
		}
	}
	if got := decodeChatAttachmentList(t, d.list(t, "&q="+url.QueryEscape("plán")+"&limit=1&offset=1")); got.Total != 2 || chatAttachmentListIDs(got) != "pg-6" || got.NextOffset != nil {
		t.Fatalf("paged non-ASCII search: %+v", got)
	}
	if got := decodeChatAttachmentList(t, d.list(t, "&q="+url.QueryEscape("žluťoučký"))); got.Total != 0 || got.Attachments == nil {
		t.Fatalf("non-ASCII miss: %+v", got)
	}
	execOrFatal(t, db, `DELETE FROM attachments WHERE id IN ('pg-6','pg-7')`)

	first := decodeChatAttachmentList(t, d.list(t, "&limit=2"))
	if first.Total != 5 || chatAttachmentListIDs(first) != "pg-5,pg-4" || first.NextOffset == nil || *first.NextOffset != 2 {
		t.Fatalf("first page: %+v", first)
	}
	second := decodeChatAttachmentList(t, d.list(t, "&limit=2&offset=2"))
	if chatAttachmentListIDs(second) != "pg-3,pg-2" || second.NextOffset == nil || *second.NextOffset != 4 {
		t.Fatalf("second page: %+v", second)
	}
	last := decodeChatAttachmentList(t, d.list(t, "&limit=2&offset=4"))
	if chatAttachmentListIDs(last) != "pg-1" || last.NextOffset != nil {
		t.Fatalf("last page: %+v", last)
	}
	past := decodeChatAttachmentList(t, d.list(t, "&offset=50"))
	if len(past.Attachments) != 0 || past.Total != 5 || past.NextOffset != nil {
		t.Fatalf("past the end: %+v", past)
	}

	if got := decodeChatAttachmentList(t, d.list(t, "&q=PLAN")); chatAttachmentListIDs(got) != "pg-2,pg-1" || got.Total != 2 {
		t.Fatalf("case-insensitive search: %+v", got)
	}
	if got := decodeChatAttachmentList(t, d.list(t, "&q=%25")); chatAttachmentListIDs(got) != "pg-4" {
		t.Fatalf("%% must be literal: %+v", got)
	}
	if got := decodeChatAttachmentList(t, d.list(t, "&q=n_b")); got.Total != 1 || chatAttachmentListIDs(got) != "pg-2" {
		t.Fatalf("_ must be literal: %+v", got)
	}
	if got := decodeChatAttachmentList(t, d.list(t, "&q=nothing-like-this")); got.Total != 0 || got.Attachments == nil {
		t.Fatalf("no match must be an empty array: %+v", got)
	}

	for _, bad := range []string{"&limit=0", "&limit=201", "&limit=x", "&offset=-1", "&q=" + strings.Repeat("a", 201)} {
		if rr := d.list(t, bad); rr.Code != http.StatusBadRequest {
			t.Fatalf("%s: %d %s", bad, rr.Code, rr.Body.String())
		}
	}
}

// A group chat keeps today's rule until the group-chat RBAC work: the run
// lists only the files its own trigger message names, never the rest of the
// chat.
func TestInternalChatAttachmentList_GroupChatOnlyTheMessageFiles(t *testing.T) {
	issues, ws, crew, lead, user := newInternalIssueHandler(t)
	db := issues.db
	execOrFatal(t, db, `UPDATE workspace_members SET role='MANAGER' WHERE user_id=?`, user)
	door := NewInternalChatAttachmentHandler(db, newTestLogger(), inboxTestMaster, t.TempDir())
	execOrFatal(t, db, `INSERT INTO chats(id,workspace_id,agent_id,created_by,visibility) VALUES('grp-chat',?,?,?,'group')`, ws, lead, user)
	f := seedInboxRunInChat(t, db, ws, crew, lead, user, "grp-chat", "grp-run",
		"see this\n\nI've attached a file to this message. Its full path:\n\n- attachments/grp-chat/grp-carried/carried.txt")
	seedBlobChatAttachment(t, door, ws, "grp-chat", "grp-carried", "carried.txt", "CARRIED", attachmentStateStored)
	seedBlobChatAttachment(t, door, ws, "grp-chat", "grp-other", "someone-elses.txt", "OTHER", attachmentStateStored)

	// Reading by id in a group chat is unchanged: any file of the chat.
	if rr := newChatAttachmentDoor(f, door).read(t, "grp-other"); rr.Code != http.StatusOK {
		t.Fatalf("group chat read by id changed: %d %s", rr.Code, rr.Body.String())
	}
	rr := newChatAttachmentDoor(f, door).list(t, "")
	got := decodeChatAttachmentList(t, rr)
	if got.Scope != chatAttachmentListScopeMessage || chatAttachmentListIDs(got) != "grp-carried" || got.Total != 1 {
		t.Fatalf("group chat: %+v", got)
	}
	if strings.Contains(rr.Body.String(), "someone-elses") {
		t.Fatalf("a group chat file the message does not name leaked: %s", rr.Body.String())
	}
	// can_read is exactly what the read door answers, in a group chat too.
	for _, a := range got.Attachments {
		if rr := newChatAttachmentDoor(f, door).read(t, a.AttachmentID); (rr.Code == http.StatusOK) != a.CanRead {
			t.Fatalf("%s: can_read=%v but the read door answered %d", a.AttachmentID, a.CanRead, rr.Code)
		}
	}
}

// A run in someone else's private chat — a workspace admin can open it and
// write there — reads and lists only the files the admin uploaded there,
// including the one attached to the trigger message itself; the owner's files
// and the documents the agent made stay out (owner decision 2026-12-17).
// Typing another file's reference into the message admits nothing.
func TestInternalChatAttachmentList_ColleagueInSomeoneElsesPrivateChat(t *testing.T) {
	issues, ws, crew, lead, user := newInternalIssueHandler(t)
	db := issues.db
	execOrFatal(t, db, `UPDATE workspace_members SET role='MANAGER' WHERE user_id=?`, user)
	door := NewInternalChatAttachmentHandler(db, newTestLogger(), inboxTestMaster, t.TempDir())
	admin := "lst-admin"
	execOrFatal(t, db, `INSERT INTO users(id,email,full_name) VALUES(?,?,'Admin')`, admin, admin+"@test.invalid")
	execOrFatal(t, db, `INSERT INTO workspace_members(id,workspace_id,user_id,role,access_mode) VALUES('lst-admin-member',?,?,'ADMIN','trusted')`, ws, admin)
	execOrFatal(t, db, `INSERT INTO chats(id,workspace_id,agent_id,created_by,visibility) VALUES('col-chat',?,?,?,'private')`, ws, lead, user)
	if ok, err := chataudience.CanRead(t.Context(), db, "col-chat", admin); err != nil || !ok {
		t.Fatalf("the admin must see the chat for this to test anything: %v %v", ok, err)
	}
	f := seedInboxRunInChat(t, db, ws, crew, lead, admin, "col-chat", "col-run",
		"what about this one?\n\nI've attached 2 files to this message. The paths are relative to your working directory:\n\n"+
			"- attachments/col-chat/col-mine/admin-upload.txt\n- attachments/col-chat/col-file/owner-private.txt")
	seedBlobChatAttachment(t, door, ws, "col-chat", "col-file", "owner-private.txt", "PRIVATE", attachmentStateStored)
	execOrFatal(t, db, `UPDATE attachments SET uploaded_by_user_id=? WHERE id='col-file'`, user)
	seedBlobChatAttachment(t, door, ws, "col-chat", "col-agent", "agent-made.md", "AGENT DOC", attachmentStateStored)
	execOrFatal(t, db, `UPDATE attachments SET uploaded_by_agent_id=? WHERE id='col-agent'`, lead)
	seedBlobChatAttachment(t, door, ws, "col-chat", "col-mine", "admin-upload.txt", "MINE", attachmentStateStored)
	execOrFatal(t, db, `UPDATE attachments SET uploaded_by_user_id=? WHERE id='col-mine'`, admin)

	d := newChatAttachmentDoor(f, door)
	for name, call := range map[string]func(*testing.T, string) *httptest.ResponseRecorder{"read": d.read, "content": d.content} {
		for _, id := range []string{"col-file", "col-agent"} {
			if rr := call(t, id); rr.Code != http.StatusNotFound || strings.Contains(rr.Body.String(), "PRIVATE") || strings.Contains(rr.Body.String(), "AGENT DOC") {
				t.Fatalf("admin's run %s %s: %d %s", name, id, rr.Code, rr.Body.String())
			}
		}
		if rr := call(t, "col-mine"); rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "MINE") {
			t.Fatalf("admin's run %s of the admin's own upload: %d %s", name, rr.Code, rr.Body.String())
		}
	}
	rr := d.list(t, "")
	got := decodeChatAttachmentList(t, rr)
	if got.Scope != chatAttachmentListScopeSender || chatAttachmentListIDs(got) != "col-mine" || got.Total != 1 || !got.Attachments[0].CanRead {
		t.Fatalf("colleague's run list: %+v", got)
	}
	if strings.Contains(rr.Body.String(), "owner-private") || strings.Contains(rr.Body.String(), "agent-made") {
		t.Fatalf("name leaked: %s", rr.Body.String())
	}
}

// A private chat no person created (a mission chat; only trusted workspace
// admins see it) is shared: any run whose person can write there reads the
// chat's files, like a group chat, and lists the files its message names.
func TestInternalChatAttachmentList_SharedChatWithoutCreator(t *testing.T) {
	issues, ws, crew, lead, user := newInternalIssueHandler(t)
	db := issues.db
	execOrFatal(t, db, `UPDATE workspace_members SET role='ADMIN', access_mode='trusted' WHERE user_id=?`, user)
	door := NewInternalChatAttachmentHandler(db, newTestLogger(), inboxTestMaster, t.TempDir())
	execOrFatal(t, db, `INSERT INTO chats(id,workspace_id,agent_id,created_by,visibility,mode) VALUES('msn-chat',?,?,NULL,'private','MISSION')`, ws, lead)
	if ok, err := chataudience.CanRead(t.Context(), db, "msn-chat", user); err != nil || !ok {
		t.Fatalf("the admin must see the mission chat for this to test anything: %v %v", ok, err)
	}
	f := seedInboxRunInChat(t, db, ws, crew, lead, user, "msn-chat", "msn-run",
		"see this\n\nI've attached a file to this message. Its full path:\n\n- attachments/msn-chat/msn-carried/carried.txt")
	seedBlobChatAttachment(t, door, ws, "msn-chat", "msn-carried", "carried.txt", "CARRIED", attachmentStateStored)
	seedBlobChatAttachment(t, door, ws, "msn-chat", "msn-other", "brief.txt", "BRIEF", attachmentStateStored)

	d := newChatAttachmentDoor(f, door)
	for _, id := range []string{"msn-carried", "msn-other"} {
		if rr := d.read(t, id); rr.Code != http.StatusOK {
			t.Fatalf("shared chat read %s: %d %s", id, rr.Code, rr.Body.String())
		}
	}
	got := decodeChatAttachmentList(t, d.list(t, ""))
	if got.Scope != chatAttachmentListScopeMessage || chatAttachmentListIDs(got) != "msn-carried" {
		t.Fatalf("shared chat list: %+v", got)
	}
}

// When the person's access is revoked mid-run the run's authority is stale:
// the list answers the uniform 404 and names nothing.
func TestInternalChatAttachmentList_RevokedAccessListsNothing(t *testing.T) {
	issues, ws, crew, lead, user := newInternalIssueHandler(t)
	db := issues.db
	execOrFatal(t, db, `UPDATE workspace_members SET role='MANAGER' WHERE user_id=?`, user)
	door := NewInternalChatAttachmentHandler(db, newTestLogger(), inboxTestMaster, t.TempDir())
	own := seedInboxPrivateRun(t, db, ws, crew, lead, user, "rev-chat", "rev-run", "files")
	seedBlobChatAttachment(t, door, ws, own.chat, "rev-file", "plan.dxf", "PLAN", attachmentStateStored)
	d := newChatAttachmentDoor(own, door)
	if got := decodeChatAttachmentList(t, d.list(t, "")); chatAttachmentListIDs(got) != "rev-file" {
		t.Fatalf("before revoke: %+v", got)
	}
	execOrFatal(t, db, `DELETE FROM workspace_members WHERE user_id=? AND workspace_id=?`, user, ws)
	rr := d.list(t, "")
	if rr.Code != http.StatusNotFound || strings.Contains(rr.Body.String(), "plan.dxf") {
		t.Fatalf("after revoke: %d %s", rr.Code, rr.Body.String())
	}
}

// A run without a person behind it (an assignment run naming the chat) gets
// the uniform 404, like the read door.
func TestInternalChatAttachmentList_RunWithoutChatAuthority(t *testing.T) {
	f := inboxChannelFixture(t)
	door := NewInternalChatAttachmentHandler(f.h.db, newTestLogger(), inboxTestMaster, t.TempDir())
	seedBlobChatAttachment(t, door, f.ws, f.chat, "nca-file", "a.txt", "A", attachmentStateStored)
	if rr := newChatAttachmentDoor(f, door).list(t, ""); rr.Code != http.StatusNotFound || strings.Contains(rr.Body.String(), "a.txt") {
		t.Fatalf("assignment run: %d %s", rr.Code, rr.Body.String())
	}
}

// The list scope admits nothing without a person, and nothing for a run that
// only inherits the chat as its origin.
func TestChatAttachmentListScope_FailsClosed(t *testing.T) {
	if cond, args := chatAttachmentListScope(runauthority.Authority{ChatID: "chat", AgentID: "agent"}); cond != "0" || args != nil {
		t.Errorf("no person: %q %v", cond, args)
	}
	person := &chataudience.Receipt{UserID: "user"}
	if cond, args := chatAttachmentListScope(runauthority.Authority{ChatID: "chat", AgentID: "agent", ChatOriginID: "o", HumanAuthority: person}); cond != "0" || args != nil {
		t.Errorf("derived run: %q %v", cond, args)
	}
	if cond, args := chatAttachmentListScope(runauthority.Authority{ChatID: "chat", AgentID: "agent", HumanAuthority: person, TriggerMessageID: "m"}); cond == "0" || len(args) != 2 || args[0] != "m" {
		t.Errorf("chat turn: %q %v", cond, args)
	}
	for _, tc := range []struct{ visibility, createdBy, want string }{
		{"private", "user", chatAttachmentListScopeChat},
		{"private", "someone", chatAttachmentListScopeSender},
		{"private", "", chatAttachmentListScopeMessage},
		{"group", "someone", chatAttachmentListScopeMessage},
		{"", "user", chatAttachmentListScopeNone},
	} {
		if got := chatAttachmentListScopeName(runauthority.Authority{HumanAuthority: person}, tc.visibility, tc.createdBy); got != tc.want {
			t.Errorf("%s/%s: %s, want %s", tc.visibility, tc.createdBy, got, tc.want)
		}
	}
}

// A file opened in its Craft application lists that application and its
// latest saved version; a file with no ready document is its upload: no
// application, version 1.
func TestInternalChatAttachmentList_CraftDocumentVersion(t *testing.T) {
	issues, ws, crew, lead, user := newInternalIssueHandler(t)
	db := issues.db
	execOrFatal(t, db, `UPDATE workspace_members SET role='MANAGER' WHERE user_id=?`, user)
	door := NewInternalChatAttachmentHandler(db, newTestLogger(), inboxTestMaster, t.TempDir())
	own := seedInboxPrivateRun(t, db, ws, crew, lead, user, "doc-chat", "doc-run", "files")
	seedBlobChatAttachment(t, door, ws, own.chat, "doc-sheet", "budget.xlsx", "PK", attachmentStateStored)
	seedBlobChatAttachment(t, door, ws, own.chat, "doc-plain", "notes.txt", "N", attachmentStateStored)
	seedBlobChatAttachment(t, door, ws, own.chat, "doc-prep", "draft.docx", "PK", attachmentStateStored)
	for _, p := range []string{"doc-page-sheet", "doc-page-prep"} {
		execOrFatal(t, db, `INSERT INTO pages(id,workspace_id,slug,name,owner_user_id,private_audience,spec_json) VALUES(?,?,?,?,?,1,'{}')`, p, ws, p, p, user)
	}
	execOrFatal(t, db, `INSERT INTO chat_attachment_documents(page_id,workspace_id,chat_id,attachment_id,source_sha256,application,state) VALUES('doc-page-sheet',?,?,'doc-sheet',?,'gridcraft','ready')`, ws, own.chat, strings.Repeat("a", 64))
	execOrFatal(t, db, `INSERT INTO chat_attachment_documents(page_id,workspace_id,chat_id,attachment_id,source_sha256,application,state) VALUES('doc-page-prep',?,?,'doc-prep',?,'wordcraft','preparing')`, ws, own.chat, strings.Repeat("b", 64))
	execOrFatal(t, db, `INSERT INTO artifact_version_heads(workspace_id,page_id,content_type,latest_version) VALUES(?,'doc-page-sheet','gridcraft',3)`, ws)
	execOrFatal(t, db, `INSERT INTO artifact_version_blobs(workspace_id,page_id,hash,content) VALUES(?,'doc-page-sheet','h-sheet',?)`, ws, []byte("PK saved version 3"))
	execOrFatal(t, db, `INSERT INTO artifact_versions(workspace_id,page_id,version,manifest_json,actor,created_at) VALUES(?,'doc-page-sheet',3,'{"entry_point":"budget.xlsx","files":{"budget.xlsx":{"hash":"h-sheet"}}}','user','2026-12-15T10:00:00Z')`, ws)

	got := decodeChatAttachmentList(t, newChatAttachmentDoor(own, door).list(t, ""))
	byID := map[string]chatAttachmentListItem{}
	for _, a := range got.Attachments {
		byID[a.AttachmentID] = a
	}
	if s := byID["doc-sheet"]; s.Application != "gridcraft" || s.Version != 3 || s.ModifiedAt != "2026-12-15T10:00:00Z" || s.CanEdit ||
		s.Size == nil || *s.Size != int64(len("PK saved version 3")) {
		t.Fatalf("saved sheet: %+v", s)
	}
	if p := byID["doc-plain"]; p.Application != "" || p.Version != 1 || p.ModifiedAt != p.CreatedAt || p.Size == nil || *p.Size != 1 {
		t.Fatalf("plain upload: %+v", p)
	}
	if p := byID["doc-prep"]; p.Application != "" || p.Version != 1 {
		t.Fatalf("a document still preparing is not the file yet: %+v", p)
	}
}

func TestInternalChatAttachmentList_SearchSavedWordName(t *testing.T) {
	issues, ws, crew, lead, user := newInternalIssueHandler(t)
	db := issues.db
	execOrFatal(t, db, "UPDATE workspace_members SET role='MANAGER' WHERE user_id=?", user)
	door := NewInternalChatAttachmentHandler(db, newTestLogger(), inboxTestMaster, t.TempDir())
	own := seedInboxPrivateRun(t, db, ws, crew, lead, user, "word-chat", "word-run", "files")
	d := newChatAttachmentDoor(own, door)
	for _, file := range []struct{ id, name string }{{"saved", "Notes.DOC"}, {"unicode", "Plán.doc"}, {"upload", "Unedited.doc"}} {
		seedBlobChatAttachment(t, door, ws, own.chat, file.id, file.name, "word", attachmentStateStored)
		if file.id != "upload" {
			seedChatDocVersions(t, db, ws, own.chat, file.id, user, "wordcraft", "document.json", []byte("original"), []byte("saved"))
		}
	}
	for _, tc := range []struct{ q, id, name string }{{"notes.docx", "saved", "Notes.docx"}, {"PLÁN.DOCX", "unicode", "Plán.docx"}, {"unedited.doc", "upload", "Unedited.doc"}, {"unedited.docx", "", ""}} {
		got := decodeChatAttachmentList(t, d.list(t, "&q="+url.QueryEscape(tc.q)))
		if chatAttachmentListIDs(got) != tc.id || tc.id != "" && (got.Total != 1 || !strings.Contains(got.Attachments[0].Name, tc.name)) {
			t.Errorf("search %q: %+v", tc.q, got)
		}
	}
}
