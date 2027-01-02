package api

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/groupchat"
	"github.com/crewship-ai/crewship/internal/journal"
)

// seedMemberChats gives the departing member a place in a group chat of
// somebody else, a group chat of their own, and a chat of another workspace.
func seedMemberChats(t *testing.T, r *wmRemoveMemberRig) {
	t.Helper()
	execOrFatal(t, r.db, `INSERT INTO workspaces(id,name,slug) VALUES('ws-other','Other','other')`)
	execOrFatal(t, r.db, `INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('m-other','ws-other',?,'MEMBER')`, r.memberUser)
	execOrFatal(t, r.db, `INSERT INTO agents(id,workspace_id,name,slug) VALUES('atlas',?,'Atlas','atlas'),('other-agent','ws-other','Atlas','atlas')`, r.wsID)
	execOrFatal(t, r.db, `INSERT INTO chats(id,agent_id,workspace_id,created_by,visibility) VALUES('theirs','atlas',?,?,'group'),('mine','atlas',?,?,'group'),('elsewhere','other-agent','ws-other',?,'group')`,
		r.wsID, r.ownerID, r.wsID, r.memberUser, r.ownerID)
	execOrFatal(t, r.db, `INSERT INTO chat_participants(chat_id,user_id,role) VALUES('theirs',?,'owner'),('theirs',?,'member'),('mine',?,'owner'),('elsewhere',?,'member')`,
		r.ownerID, r.memberUser, r.memberUser, r.memberUser)
}

// seedMemberConversations gives the member a place in one conversation of each
// kind. "named" ones were opened by the member, the rest by the owner.
func seedMemberConversations(t *testing.T, r *wmRemoveMemberRig) {
	t.Helper()
	for _, c := range []struct {
		id, ws, kind, visibility, by string
		direct, member               int
	}{
		{"channel", r.wsID, "channel", "private", r.ownerID, 0, 1},
		{"group", r.wsID, "group", "public", r.ownerID, 0, 1},
		{"public", r.wsID, "channel", "public", r.ownerID, 0, 1},
		{"direct", r.wsID, "group", "public", r.ownerID, 1, 1},
		{"named-channel", r.wsID, "channel", "private", r.memberUser, 0, 1},
		{"named-group", r.wsID, "group", "public", r.memberUser, 0, 1},
		{"named-cancelled", r.wsID, "channel", "private", r.memberUser, 0, 0},
		{"cancelled", r.wsID, "channel", "private", r.ownerID, 0, 0},
		{"elsewhere", "ws-other", "channel", "private", r.ownerID, 0, 1},
	} {
		execOrFatal(t, r.db, `INSERT INTO workspace_conversations(id,workspace_id,kind,visibility,is_direct,title,created_by,created_at,updated_at) VALUES(?,?,?,?,?,?,?,'2026-12-01T00:00:00Z','2026-12-01T00:00:00Z')`,
			"talk-"+c.id, c.ws, c.kind, c.visibility, c.direct, c.id, c.by)
		execOrFatal(t, r.db, `INSERT INTO workspace_conversation_members(conversation_id,user_id,joined_at,is_member) VALUES(?,?,'2026-12-01T00:00:00Z',?),(?,?,'2026-12-01T00:00:00Z',1)`,
			"talk-"+c.id, r.memberUser, c.member, "talk-"+c.id, r.ownerID)
	}
}

// conversationPlaces lists the conversations somebody is a member of.
func conversationPlaces(t *testing.T, db *sql.DB, user string) string {
	t.Helper()
	var places string
	if err := db.QueryRow(`SELECT COALESCE(group_concat(id),'') FROM (SELECT substr(conversation_id,6) AS id FROM workspace_conversation_members WHERE user_id=? AND is_member=1 ORDER BY 1)`, user).Scan(&places); err != nil {
		t.Fatal(err)
	}
	return places
}

const (
	allConversations  = "channel,direct,elsewhere,group,named-channel,named-group,public"
	leftConversations = "direct,elsewhere,named-channel,named-group,public"
)

func chatPlaces(t *testing.T, db *sql.DB, user string) string {
	t.Helper()
	var places string
	if err := db.QueryRow(`SELECT COALESCE(group_concat(chat_id),'') FROM (SELECT chat_id FROM chat_participants WHERE user_id=? ORDER BY chat_id)`, user).Scan(&places); err != nil {
		t.Fatal(err)
	}
	return places
}

// Leaving a workspace ends the places in its group chats. Who opened a chat
// stays on record, and other workspaces and people are not concerned.
func TestRemoveMemberLeavesTheGroupChats(t *testing.T) {
	r := wmRemoveMemberSetup(t)
	seedMemberChats(t, r)
	seedMemberConversations(t, r)
	if rec := r.removeReq(t); rec.Code != http.StatusOK {
		t.Fatalf("remove: %d %s", rec.Code, rec.Body)
	}
	if got := chatPlaces(t, r.db, r.memberUser); got != "elsewhere,mine" {
		t.Errorf("places of the departed member: %q", got)
	}
	if got := chatPlaces(t, r.db, r.ownerID); got != "theirs" {
		t.Errorf("places of the owner: %q", got)
	}
	if got := conversationPlaces(t, r.db, r.memberUser); got != leftConversations {
		t.Errorf("conversations of the departed member: %q", got)
	}
	if got := conversationPlaces(t, r.db, r.ownerID); got != "cancelled,channel,direct,elsewhere,group,named-cancelled,named-channel,named-group,public" {
		t.Errorf("conversations of the owner: %q", got)
	}
	var author string
	if err := r.db.QueryRow(`SELECT created_by FROM chats WHERE id='mine'`).Scan(&author); err != nil || author != r.memberUser {
		t.Errorf("author of their chat: %q %v", author, err)
	}
}

// A removal that fails leaves the places too.
func TestFailedRemovalKeepsTheGroupChats(t *testing.T) {
	r := wmRemoveMemberSetup(t)
	seedMemberChats(t, r)
	seedMemberConversations(t, r)
	execOrFatal(t, r.db, `CREATE TRIGGER refuse BEFORE INSERT ON workspace_member_removals BEGIN SELECT RAISE(ABORT,'refused'); END`)
	if rec := r.removeReq(t); rec.Code < 500 {
		t.Fatalf("remove: %d %s", rec.Code, rec.Body)
	}
	if got := chatPlaces(t, r.db, r.memberUser); got != "elsewhere,mine,theirs" {
		t.Errorf("places after a failed removal: %q", got)
	}
	if got := conversationPlaces(t, r.db, r.memberUser); got != allConversations {
		t.Errorf("conversations after a failed removal: %q", got)
	}
}

// Somebody removed before that was so still has the old rows. No way back into
// the workspace brings them to life, nor the replies kept in the inbox.
func TestRejoiningDoesNotReturnToTheGroupChats(t *testing.T) {
	for way, rejoin := range map[string]func(*testing.T, *wmRemoveMemberRig) *httptest.ResponseRecorder{
		"added": func(t *testing.T, r *wmRemoveMemberRig) *httptest.ResponseRecorder {
			mustExec(t, r.db, `UPDATE users SET instance_role='ADMIN' WHERE id=?`, r.ownerID)
			rec := httptest.NewRecorder()
			r.h.AddMember(rec, withWorkspaceUser(httptest.NewRequest("POST", "/", strings.NewReader(`{"user_id":"`+r.memberUser+`","role":"MEMBER"}`)), r.ownerID, r.wsID, "OWNER"))
			return rec
		},
		"provisioned": func(t *testing.T, r *wmRemoveMemberRig) *httptest.ResponseRecorder {
			t.Setenv("CREWSHIP_PUBLIC_URL", "https://crewship.example.test")
			rec := httptest.NewRecorder()
			r.h.ProvisionMember(rec, withWorkspaceUser(httptest.NewRequest("POST", "/", strings.NewReader(`{"email":"wm-departing@example.com","role":"MEMBER"}`)), r.ownerID, r.wsID, "OWNER"))
			return rec
		},
		"by the instance administrator": func(t *testing.T, r *wmRemoveMemberRig) *httptest.ResponseRecorder {
			execOrFatal(t, r.db, `UPDATE users SET instance_role='ADMIN' WHERE id=?`, r.ownerID)
			req := httptest.NewRequest("PUT", "/", strings.NewReader(`{"role":"MEMBER"}`))
			req.SetPathValue("workspaceId", r.wsID)
			req.SetPathValue("userId", r.memberUser)
			ctx := withUser(req.Context(), &AuthUser{ID: r.ownerID, Email: "test@example.com"})
			rec := httptest.NewRecorder()
			NewInstanceAdminHandler(r.db, newTestLogger(), nil, r.h.policyJournal, nil).SetMembership(rec, req.WithContext(context.WithValue(ctx, ctxInstanceAdmin, true)))
			return rec
		},
		"invited": func(t *testing.T, r *wmRemoveMemberRig) *httptest.ResponseRecorder {
			seedInvitation(t, r.db, "come-back", r.wsID, r.ownerID, "wm-departing@example.com", "MEMBER", time.Now().Add(time.Hour), nil)
			router, err := NewRouter(r.db, "rejoin-group-chats-test-secret-long", newTestLogger())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(router.Shutdown)
			req := httptest.NewRequest("POST", "/api/v1/auth/invitation/accept", strings.NewReader(`{"token":"tok-come-back"}`))
			req.Header.Set("Authorization", "Bearer "+mintTokenFor(t, r.db, r.memberUser, "rejoin"+strings.Repeat("0", 40)))
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			return rec
		},
	} {
		t.Run(way, func(t *testing.T) {
			r := wmRemoveMemberSetup(t)
			seedMemberChats(t, r)
			seedMemberConversations(t, r)
			// Adding a member writes its audit entry in the same transaction, and
			// signs it with the key of the entry about the removal.
			writer := journal.NewWriter(r.db, newTestLogger(), journal.WriterOptions{FlushInterval: time.Hour})
			t.Cleanup(func() { _ = writer.Close() })
			r.h.policyJournal = writer
			row := replyRow(t, r.db, r.wsID, "theirs", r.memberUser)
			if ok, err := chataudience.CanReadInWorkspace(t.Context(), r.db, "theirs", r.memberUser, r.wsID); err != nil || !ok {
				t.Fatalf("a participant cannot read the chat: %v", err)
			}
			if rec := r.removeReq(t); rec.Code != http.StatusOK {
				t.Fatalf("remove: %d %s", rec.Code, rec.Body)
			}
			// As an earlier version left it.
			execOrFatal(t, r.db, `INSERT OR IGNORE INTO chat_participants(chat_id,user_id,role) VALUES('theirs',?,'member')`, r.memberUser)
			execOrFatal(t, r.db, `INSERT INTO workspace_conversation_members(conversation_id,user_id,joined_at) VALUES('talk-channel',?1,'2026-12-01T00:00:00Z'),('talk-group',?1,'2026-12-01T00:00:00Z')
				ON CONFLICT(conversation_id,user_id) DO UPDATE SET is_member=1`, r.memberUser)

			if rec := rejoin(t, r); rec.Code >= 300 {
				t.Fatalf("rejoin: %d %s", rec.Code, rec.Body)
			}
			var members int
			if err := r.db.QueryRow(`SELECT COUNT(*) FROM workspace_members WHERE workspace_id=? AND user_id=?`, r.wsID, r.memberUser).Scan(&members); err != nil || members != 1 {
				t.Fatalf("not a member again: %d %v", members, err)
			}
			if got := chatPlaces(t, r.db, r.memberUser); got != "elsewhere,mine" {
				t.Errorf("places after coming back: %q", got)
			}
			// Their own conversations stay, but not one whose membership was cancelled.
			if got := conversationPlaces(t, r.db, r.memberUser); got != leftConversations {
				t.Errorf("conversations after coming back: %q", got)
			}
			talks := groupchat.New(r.db)
			for talk, open := range map[string]bool{"channel": false, "group": false, "cancelled": false, "named-cancelled": false, "public": true, "direct": true, "named-channel": true, "named-group": true} {
				if _, err := talks.Get(t.Context(), r.wsID, r.memberUser, "talk-"+talk); (err == nil) != open {
					t.Errorf("opens conversation %s: %v, want %v", talk, err, open)
				}
			}
			if ok, err := chataudience.CanReadInWorkspace(t.Context(), r.db, "theirs", r.memberUser, r.wsID); err != nil || ok {
				t.Errorf("reads the chat again: %v %v", ok, err)
			}
			if got := readInbox(t, NewInboxHandler(r.db, newTestLogger(), nil), r.memberUser, r.wsID, "MEMBER", 5); got.listed[row] {
				t.Error("the kept reply is shown again")
			}
		})
	}
}
