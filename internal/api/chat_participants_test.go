package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/conversation"
	"github.com/crewship-ai/crewship/internal/documents"
)

// chat_participants.go — group-chat membership. Same non-standard tenancy gate
// as reactions (workspace derived from the chat). These tests cover: Add
// promotes the chat to a group and seeds the owner, adding a non-workspace user
// is 400, listing as a non-member is 404, and Remove drops a row.

func setupParticipantsTestBed(t *testing.T) (*ChatParticipantsHandler, string, string, string, string) {
	t.Helper()
	db := setupTestDB(t)
	h := NewChatParticipantsHandler(db, newTestLogger())

	ownerID := seedTestUser(t, h.db)
	wsID := seedTestWorkspace(t, h.db, ownerID)
	seedCrewRow(t, h.db, "crew-p", wsID, "C", "c-part")
	seedAgentRow(t, h.db, "agent-p", wsID, "crew-p", "A", "a-part", "AGENT")

	chatID := "chat-part"
	if _, err := h.db.Exec(`INSERT INTO chats (id, agent_id, workspace_id, created_by, title)
		VALUES (?, 'agent-p', ?, ?, 'p')`, chatID, wsID, ownerID); err != nil {
		t.Fatalf("seed chat: %v", err)
	}

	// A colleague in the SAME workspace — addable as a participant.
	colleagueID := "user-colleague"
	if _, err := h.db.Exec(`INSERT INTO users (id, email, full_name) VALUES (?, 'petr@x.com', 'Petr')`, colleagueID); err != nil {
		t.Fatalf("seed colleague: %v", err)
	}
	if _, err := h.db.Exec(`INSERT INTO workspace_members (id, workspace_id, user_id, role)
		VALUES ('m-colleague', ?, ?, 'MEMBER')`, wsID, colleagueID); err != nil {
		t.Fatalf("seed colleague member: %v", err)
	}

	// An outsider in a different workspace — must get 404 on the chat.
	outsiderID := "user-outsider"
	if _, err := h.db.Exec(`INSERT INTO users (id, email, full_name) VALUES (?, 'out@x.com', 'Out')`, outsiderID); err != nil {
		t.Fatalf("seed outsider: %v", err)
	}

	return h, ownerID, colleagueID, outsiderID, chatID
}

func partReq(method, url, body, userID string) *http.Request {
	req := httptest.NewRequest(method, url, strings.NewReader(body))
	if userID != "" {
		req = req.WithContext(withUser(req.Context(), &AuthUser{ID: userID}))
	}
	return req
}

func TestParticipants_Add_PromotesGroup_AndSeedsOwner(t *testing.T) {
	h, ownerID, colleagueID, _, chatID := setupParticipantsTestBed(t)

	req := partReq("POST", "/api/v1/chats/"+chatID+"/participants", `{"user_id":"`+colleagueID+`"}`, ownerID)
	req.SetPathValue("chatId", chatID)
	rr := httptest.NewRecorder()
	h.Add(rr, req)
	if rr.Code != http.StatusNoContent {
		t.Fatalf("add status = %d body=%s", rr.Code, rr.Body.String())
	}

	// chat is now a group
	var vis string
	if err := h.db.QueryRow(`SELECT visibility FROM chats WHERE id = ?`, chatID).Scan(&vis); err != nil {
		t.Fatalf("read visibility: %v", err)
	}
	if vis != "group" {
		t.Errorf("visibility = %q, want group", vis)
	}

	// List returns owner (seeded) + colleague
	lreq := partReq("GET", "/api/v1/chats/"+chatID+"/participants", "", ownerID)
	lreq.SetPathValue("chatId", chatID)
	lrr := httptest.NewRecorder()
	h.List(lrr, lreq)
	if lrr.Code != http.StatusOK {
		t.Fatalf("list status = %d", lrr.Code)
	}
	var body struct {
		Participants []participantRow `json:"participants"`
	}
	if err := json.Unmarshal(lrr.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(body.Participants) != 2 {
		t.Fatalf("got %d participants, want 2 (owner + colleague): %+v", len(body.Participants), body.Participants)
	}
}

func TestParticipants_Add_NonWorkspaceUser_400(t *testing.T) {
	h, ownerID, _, outsiderID, chatID := setupParticipantsTestBed(t)
	req := partReq("POST", "/api/v1/chats/"+chatID+"/participants", `{"user_id":"`+outsiderID+`"}`, ownerID)
	req.SetPathValue("chatId", chatID)
	rr := httptest.NewRecorder()
	h.Add(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Errorf("add outsider = %d, want 400", rr.Code)
	}
}

func TestParticipants_Add_NonAudienceMemberNotFound_404(t *testing.T) {
	h, _, colleagueID, _, chatID := setupParticipantsTestBed(t)
	// A workspace member outside the private chat's audience must not learn
	// whether it exists, let alone mutate the roster.
	req := partReq("POST", "/api/v1/chats/"+chatID+"/participants", `{"user_id":"`+colleagueID+`"}`, colleagueID)
	req.SetPathValue("chatId", chatID)
	rr := httptest.NewRecorder()
	h.Add(rr, req)
	if rr.Code != http.StatusNotFound {
		t.Errorf("non-audience member add = %d, want 404", rr.Code)
	}
}

func TestParticipants_List_NotMember_404(t *testing.T) {
	h, _, _, outsiderID, chatID := setupParticipantsTestBed(t)
	req := partReq("GET", "/api/v1/chats/"+chatID+"/participants", "", outsiderID)
	req.SetPathValue("chatId", chatID)
	rr := httptest.NewRecorder()
	h.List(rr, req)
	if rr.Code != http.StatusNotFound {
		t.Errorf("outsider list = %d, want 404 (no existence leak)", rr.Code)
	}
}

func TestParticipants_Remove_OwnerRejected(t *testing.T) {
	h, ownerID, colleagueID, _, chatID := setupParticipantsTestBed(t)
	// promote to group (seeds owner participant)
	areq := partReq("POST", "/api/v1/chats/"+chatID+"/participants", `{"user_id":"`+colleagueID+`"}`, ownerID)
	areq.SetPathValue("chatId", chatID)
	h.Add(httptest.NewRecorder(), areq)

	dreq := partReq("DELETE", "/api/v1/chats/"+chatID+"/participants/"+ownerID, "", ownerID)
	dreq.SetPathValue("chatId", chatID)
	dreq.SetPathValue("userId", ownerID)
	drr := httptest.NewRecorder()
	h.Remove(drr, dreq)
	if drr.Code != http.StatusBadRequest {
		t.Errorf("removing owner = %d, want 400", drr.Code)
	}
}

func TestParticipants_Remove(t *testing.T) {
	h, ownerID, colleagueID, _, chatID := setupParticipantsTestBed(t)
	// add then remove
	areq := partReq("POST", "/api/v1/chats/"+chatID+"/participants", `{"user_id":"`+colleagueID+`"}`, ownerID)
	areq.SetPathValue("chatId", chatID)
	h.Add(httptest.NewRecorder(), areq)

	dreq := partReq("DELETE", "/api/v1/chats/"+chatID+"/participants/"+colleagueID, "", ownerID)
	dreq.SetPathValue("chatId", chatID)
	dreq.SetPathValue("userId", colleagueID)
	drr := httptest.NewRecorder()
	h.Remove(drr, dreq)
	if drr.Code != http.StatusNoContent {
		t.Fatalf("remove status = %d", drr.Code)
	}

	var n int
	if err := h.db.QueryRow(`SELECT COUNT(*) FROM chat_participants WHERE chat_id = ? AND user_id = ?`, chatID, colleagueID).Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 0 {
		t.Errorf("colleague still present after remove (%d rows)", n)
	}
}

func addParticipant(h *ChatParticipantsHandler, chatID, userID, by string) *httptest.ResponseRecorder {
	req := partReq("POST", "/api/v1/chats/"+chatID+"/participants", `{"user_id":"`+userID+`"}`, by)
	req.SetPathValue("chatId", chatID)
	rr := httptest.NewRecorder()
	h.Add(rr, req)
	return rr
}

// chatPeople is the visibility of a chat and how many people are on its roster.
func chatPeople(t *testing.T, h *ChatParticipantsHandler, chatID string) (visibility string, people int) {
	t.Helper()
	if err := h.db.QueryRow(`SELECT visibility,(SELECT count(*) FROM chat_participants WHERE chat_id=chats.id) FROM chats WHERE id=?`, chatID).Scan(&visibility, &people); err != nil {
		t.Fatal(err)
	}
	return visibility, people
}

func canReadChat(t *testing.T, h *ChatParticipantsHandler, chatID, userID string) bool {
	t.Helper()
	ok, err := chataudience.CanRead(t.Context(), h.db, chatID, userID)
	if err != nil {
		t.Fatalf("read audience: %v", err)
	}
	return ok
}

// A chat with a private artifact closes for everybody when it becomes a group,
// and nothing opens it again. So nobody can be added, and nothing changes.
func TestParticipants_Add_PrivateArtifactChatStaysReadableByAuthor(t *testing.T) {
	h, ownerID, colleagueID, outsiderID, chatID := setupParticipantsTestBed(t)
	// The outsider joins as the author of the chat, so that the author and the
	// Owner of the workspace are two people.
	authorID := outsiderID
	execOrFatal(t, h.db, `INSERT INTO workspace_members(id,workspace_id,user_id,role) SELECT 'm-author',workspace_id,?,'MEMBER' FROM chats WHERE id=?`, authorID, chatID)
	execOrFatal(t, h.db, `UPDATE chats SET created_by=?,private_artifact_author_user_id=? WHERE id=?`, authorID, authorID, chatID)
	for _, reader := range []string{authorID, ownerID} {
		if !canReadChat(t, h, chatID, reader) {
			t.Fatalf("%s cannot read the chat before the change, so this proves nothing", reader)
		}
	}
	for _, by := range []string{authorID, ownerID} {
		for _, who := range []string{colleagueID, authorID} {
			rr := addParticipant(h, chatID, who, by)
			if rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), privateArtifactChatStaysPrivate) {
				t.Errorf("%s adds %s: %d %s, want 409 with the reason", by, who, rr.Code, rr.Body)
			}
			if visibility, people := chatPeople(t, h, chatID); visibility != "private" || people != 0 {
				t.Fatalf("a refused request changed the chat: visibility %q, %d people", visibility, people)
			}
		}
	}
	for _, reader := range []string{authorID, ownerID} {
		if !canReadChat(t, h, chatID, reader) {
			t.Errorf("%s cannot read the chat any more", reader)
		}
	}
	if canReadChat(t, h, chatID, colleagueID) {
		t.Error("the colleague can read the private chat")
	}
}

// Somebody is added while the author asks for a private document. Whichever
// comes first wins and the other one is refused. The author can read the chat
// after both.
func TestParticipants_Add_AtTheSameTimeAsAPrivateArtifact(t *testing.T) {
	h, authorID, colleagueID, _, _ := setupParticipantsTestBed(t)
	store := conversation.NewStore(t.TempDir(), newTestLogger(), conversation.WithDB(h.db))
	t.Cleanup(store.Close)
	intent := documents.CreationIntent{SubmissionID: "same-time"}

	// round runs both and returns whether each of them succeeded.
	round := func(chatID string, run func(add, ask func())) (added, asked bool) {
		execOrFatal(t, h.db, `INSERT INTO chats(id,agent_id,workspace_id,created_by,title) SELECT ?,agent_id,workspace_id,created_by,'t' FROM chats WHERE id='chat-part'`, chatID)
		receipt, err := chataudience.CaptureTrusted(t.Context(), h.db, chatID, authorID, nil)
		if err != nil || receipt == nil {
			t.Fatalf("receipt: %v %v", receipt, err)
		}
		message := conversation.Message{ID: "message-" + chatID, AgentID: receipt.AgentID, Role: conversation.RoleUser, Content: "Write a document", AuthorUserID: authorID,
			Metadata: map[string]any{documents.CreationMetadataKey: intent}}
		var response *httptest.ResponseRecorder
		var refused error
		run(func() { response = addParticipant(h, chatID, colleagueID, authorID) },
			func() { refused = store.AppendDocumentCreation(t.Context(), chatID, message, intent, receipt) })
		added, asked = response.Code == http.StatusNoContent, refused == nil
		if !added && response.Code != http.StatusConflict {
			t.Errorf("%s: adding answered %d %s", chatID, response.Code, response.Body)
		}
		if added == asked {
			t.Errorf("%s: added %v, private document %v (%v), want exactly one", chatID, added, asked, refused)
		}
		if !canReadChat(t, h, chatID, authorID) {
			t.Errorf("%s: the author cannot read the chat (added %v, private document %v)", chatID, added, asked)
		}
		visibility, people := chatPeople(t, h, chatID)
		if want := map[bool]string{true: "group", false: "private"}[added]; visibility != want || people != map[bool]int{true: 2, false: 0}[added] {
			t.Errorf("%s: visibility %q with %d people, added %v", chatID, visibility, people, added)
		}
		if canReadChat(t, h, chatID, colleagueID) != added {
			t.Errorf("%s: the colleague's access does not match, added %v", chatID, added)
		}
		var sealed bool
		if err := h.db.QueryRow(`SELECT private_artifact_author_user_id IS NOT NULL FROM chats WHERE id=?`, chatID).Scan(&sealed); err != nil || sealed != asked {
			t.Errorf("%s: marked %v, private document %v (%v)", chatID, sealed, asked, err)
		}
		return added, asked
	}

	if added, _ := round("add-first", func(add, ask func()) { add(); ask() }); !added {
		t.Error("nobody could be added to an ordinary chat")
	}
	if _, asked := round("artifact-first", func(add, ask func()) { ask(); add() }); !asked {
		t.Error("the author could not ask for a document in a private chat")
	}
	for n := range 20 {
		round("together-"+string(rune('a'+n)), func(add, ask func()) {
			start := make(chan struct{})
			var both sync.WaitGroup
			for _, do := range []func(){add, ask} {
				both.Add(1)
				go func() { defer both.Done(); <-start; do() }()
			}
			close(start)
			both.Wait()
		})
	}
}
