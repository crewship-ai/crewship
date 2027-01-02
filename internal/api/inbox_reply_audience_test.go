package api

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/chataudience"
)

// replyRow writes a reply notification as chatnotify writes it. Its key and its
// payload have not changed since the first version.
func replyRow(t *testing.T, db *sql.DB, ws, chat, user string) string {
	t.Helper()
	return replyRowWith(t, db, ws, "chat_reply_"+chat+"_"+user, user, fmt.Sprintf(`{"chat_id":%q}`, chat))
}

func replyRowWith(t *testing.T, db *sql.DB, ws, source, target, payload string) string {
	t.Helper()
	id := fmt.Sprintf("ibx_%s_%s_%d", ws, source, len(payload))
	execOrFatal(t, db, `INSERT INTO inbox_items(id,workspace_id,kind,source_id,target_user_id,title,body_md,state,payload_json,created_at)
		VALUES(?,?,'message',?,NULLIF(?,''),'Atlas replied','PREVIEW','unread',?,'2026-12-20T10:00:00.000Z')`, id, ws, source, target, payload)
	return id
}

// inboxOf is what a person gets from every place that reads the inbox.
type inboxOf struct {
	listed                map[string]bool
	detail                func(id string) int
	badge, total, listNum int
}

func readInbox(t *testing.T, h *InboxHandler, user, ws, role string, page int) inboxOf {
	t.Helper()
	call := func(f http.HandlerFunc, path, id string, out any) int {
		t.Helper()
		req := withWorkspaceUser(httptest.NewRequest("GET", path, nil), user, ws, role)
		req.SetPathValue("id", id)
		rec := httptest.NewRecorder()
		f(rec, req)
		if out != nil {
			if rec.Code != http.StatusOK {
				t.Fatalf("%s: %d %s", path, rec.Code, rec.Body)
			}
			if err := json.Unmarshal(rec.Body.Bytes(), out); err != nil {
				t.Fatal(err)
			}
		}
		return rec.Code
	}
	got := inboxOf{listed: map[string]bool{}, detail: func(id string) int { return call(h.Get, "/api/v1/inbox/"+id, id, nil) }}
	for cursor := ""; ; {
		var list struct {
			Rows []struct {
				ID string `json:"id"`
			} `json:"rows"`
			Unread int    `json:"unread_count"`
			More   bool   `json:"has_more"`
			Next   string `json:"next_cursor"`
		}
		call(h.List, fmt.Sprintf("/api/v1/inbox?limit=%d&cursor=%s", page, url.QueryEscape(cursor)), "", &list)
		for _, row := range list.Rows {
			if got.listed[row.ID] {
				t.Fatalf("%s is on two pages", row.ID)
			}
			got.listed[row.ID] = true
		}
		if list.More && len(list.Rows) != page {
			t.Errorf("%s: a page of %d has %d rows and says there are more", user, page, len(list.Rows))
		}
		got.listNum = list.Unread
		if cursor = list.Next; !list.More {
			break
		}
	}
	var badge struct {
		Unread int `json:"unread_count"`
	}
	call(h.UnreadCount, "/api/v1/inbox/count", "", &badge)
	var counts struct {
		Total int `json:"total"`
	}
	call(h.Counts, "/api/v1/inbox/counts", "", &counts)
	got.badge, got.total = badge.Unread, counts.Total
	return got
}

// The inbox shows a reply to those who may read its chat now, and to nobody
// else, in the list, in the detail and in every count.
func TestInboxReplyFollowsItsChat(t *testing.T) {
	db := setupTestDB(t)
	owner := seedTestUser(t, db)
	ws := seedTestWorkspace(t, db, owner)
	h := NewInboxHandler(readerDB(t, db), newTestLogger(), nil)
	execOrFatal(t, db, `INSERT INTO agents(id,workspace_id,name,slug) VALUES('atlas',?,'Atlas','atlas')`, ws)
	roles := map[string]string{owner: "OWNER"}
	for _, p := range [][3]string{
		{"author", "MEMBER", "trusted"}, {"member", "MEMBER", "trusted"}, {"left", "MEMBER", "trusted"}, {"viewer", "VIEWER", "trusted"},
		{"manager", "MANAGER", "trusted"}, {"admin", "ADMIN", "trusted"}, {"guest", "MEMBER", "restricted"}, {"ended", "MEMBER", "restricted"}, {"gone", "MEMBER", ""},
	} {
		execOrFatal(t, db, `INSERT INTO users(id,email) VALUES(?,?)`, p[0], p[0]+"@example.test")
		if roles[p[0]] = p[1]; p[2] != "" {
			execOrFatal(t, db, `INSERT INTO workspace_members(id,workspace_id,user_id,role,access_mode) VALUES(?,?,?,?,?)`, "m-"+p[0], ws, p[0], p[1], p[2])
		}
	}
	for _, m := range []string{"guest", "ended"} {
		execOrFatal(t, db, `INSERT INTO access_grants(id,member_id,resource_kind,agent_id,operation,created_by,created_at) VALUES(?,?,'agent','atlas','chat',?,'2026-12-01T00:00:00Z')`, "g-"+m, "m-"+m, owner)
	}
	execOrFatal(t, db, `INSERT INTO workspaces(id,name,slug) VALUES('ws-other','Other','other')`)
	execOrFatal(t, db, `INSERT INTO agents(id,workspace_id,name,slug) VALUES('other-agent','ws-other','Atlas','atlas')`)
	execOrFatal(t, db, `INSERT INTO chats(id,agent_id,workspace_id,created_by,visibility,private_artifact_author_user_id) VALUES
		('own','atlas',?,'author','private',NULL),('group','atlas',?,'author','group',NULL),('closed','atlas',?,'author','group','author'),
		('visit','atlas',?,'guest','private',NULL),('was','atlas',?,'ended','private',NULL),
		('elsewhere','other-agent','ws-other','author','group',NULL)`, ws, ws, ws, ws, ws)
	for _, chat := range []string{"group", "closed", "elsewhere"} {
		for user := range roles {
			execOrFatal(t, db, `INSERT INTO chat_participants(chat_id,user_id) VALUES(?,?)`, chat, user)
		}
	}

	rows := map[string]map[string]string{}
	for user := range roles {
		rows[user] = map[string]string{}
		for _, chat := range []string{"own", "group", "closed", "visit", "was", "elsewhere", "deleted"} {
			rows[user][chat] = replyRow(t, db, ws, chat, user)
		}
	}
	// Somebody left the chat, and the access of a guest ended.
	before := readInbox(t, h, "left", ws, "MEMBER", 2)
	if !before.listed[rows["left"]["group"]] || before.detail(rows["left"]["group"]) != http.StatusOK {
		t.Error("a participant does not get the reply")
	}
	execOrFatal(t, db, `DELETE FROM chat_participants WHERE user_id='left'`)
	execOrFatal(t, db, `DELETE FROM access_grants WHERE id='g-ended'`)

	shown := map[string]string{}
	for user, role := range roles {
		got := readInbox(t, h, user, ws, role, 1)
		want := 0
		for chat, id := range rows[user] {
			reads, err := chataudience.CanReadInWorkspace(t.Context(), db, chat, user, ws)
			if err != nil {
				t.Fatal(err)
			}
			status := http.StatusNotFound
			if reads {
				want++
				status = http.StatusOK
				shown[user] += chat[:1]
			}
			if got.listed[id] != reads || got.detail(id) != status {
				t.Errorf("%s reads %s = %v, but listed %v, detail %d", user, chat, reads, got.listed[id], got.detail(id))
			}
		}
		if len(got.listed) != want || got.badge != want || got.total != want || got.listNum != want {
			t.Errorf("%s: want %d, listed %d, badge %d, total %d, unread in the list %d", user, want, len(got.listed), got.badge, got.total, got.listNum)
		}
	}
	// The rule itself, so that the comparison above cannot agree on nothing.
	// Opening a chat is no right to it once the access of a guest ended.
	if !strings.Contains(shown["guest"], "v") || strings.Contains(shown["ended"], "w") {
		t.Errorf("guests are shown %q and, after their access ended, %q", shown["guest"], shown["ended"])
	}
	for user, want := range map[string]bool{"author": true, "member": true, "guest": true, "admin": true, owner: true, "left": false, "ended": false, "gone": false} {
		if (shown[user] != "") != want {
			t.Errorf("%s is shown replies of %q", user, shown[user])
		}
	}
}

// Nobody is shown a reply whose key and payload do not both name the same chat
// and its recipient.
func TestInboxReplyWithoutItsChat(t *testing.T) {
	db := setupTestDB(t)
	owner := seedTestUser(t, db)
	ws := seedTestWorkspace(t, db, owner)
	h := NewInboxHandler(db, newTestLogger(), nil)
	execOrFatal(t, db, `INSERT INTO agents(id,workspace_id,name,slug) VALUES('atlas',?,'Atlas','atlas')`, ws)
	execOrFatal(t, db, `INSERT INTO chats(id,agent_id,workspace_id,created_by,visibility) VALUES('mine','atlas',?,?,'private'),('second','atlas',?,?,'private')`, ws, owner, ws, owner)
	for _, bad := range [][3]string{
		{"chat_reply_mine_" + owner, owner, `{"chat_id":`},
		{"chat_reply_second_" + owner, owner, `{}`},
		{"chat_reply_second_" + owner + "x", owner, `{"chat_id":"second"}`},
		{"chat_reply_mine_somebody", owner, `{"chat_id":"mine"}`},
		{"chat_reply_mine_nobody", "", `{"chat_id":"mine"}`},
		{"chat_reply_", owner, `{"chat_id":"mine"}`},
	} {
		replyRowWith(t, db, ws, bad[0], bad[1], bad[2])
	}
	other := replyRowWith(t, db, ws, "mention_mine", owner, `{"comment_id":"c"}`)
	got := readInbox(t, h, owner, ws, "OWNER", 2)
	if len(got.listed) != 1 || !got.listed[other] || got.badge != 1 || got.total != 1 {
		t.Errorf("listed %v, badge %d, total %d, want only %s", got.listed, got.badge, got.total, other)
	}
}

// The pages and the counts agree when shown and hidden replies alternate.
func TestInboxReplyPagesAndCounts(t *testing.T) {
	db := setupTestDB(t)
	owner := seedTestUser(t, db)
	ws := seedTestWorkspace(t, db, owner)
	h := NewInboxHandler(db, newTestLogger(), nil)
	execOrFatal(t, db, `INSERT INTO agents(id,workspace_id,name,slug) VALUES('atlas',?,'Atlas','atlas')`, ws)
	execOrFatal(t, db, `INSERT INTO users(id,email) VALUES('member','member@example.test')`)
	execOrFatal(t, db, `INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('m-member',?,'member','MEMBER')`, ws)
	for i := range 25 {
		chat := fmt.Sprintf("chat-%02d", i)
		execOrFatal(t, db, `INSERT INTO chats(id,agent_id,workspace_id,created_by,visibility) VALUES(?,'atlas',?,?,'group')`, chat, ws, owner)
		if i%2 == 0 {
			// Two places in one chat's history must not show its reply twice.
			execOrFatal(t, db, `INSERT INTO chat_participants(chat_id,user_id) VALUES(?,'member'),(?,?)`, chat, chat, owner)
		}
		replyRow(t, db, ws, chat, "member")
	}
	got := readInbox(t, h, "member", ws, "MEMBER", 4)
	if len(got.listed) != 13 || got.badge != 13 || got.total != 13 || got.listNum != 13 {
		t.Errorf("listed %d, badge %d, total %d, unread in the list %d, want 13", len(got.listed), got.badge, got.total, got.listNum)
	}
}

// Every open page asks for the count again and again, so it has to stay cheap
// when an inbox holds many replies. The two counts differ only by the rule.
func TestInboxReplyCountOnALargeInbox(t *testing.T) {
	db := setupTestDB(t)
	owner := seedTestUser(t, db)
	ws := seedTestWorkspace(t, db, owner)
	execOrFatal(t, db, `INSERT INTO agents(id,workspace_id,name,slug) VALUES('atlas',?,'Atlas','atlas')`, ws)
	execOrFatal(t, db, `INSERT INTO users(id,email) VALUES('member','member@example.test')`)
	execOrFatal(t, db, `INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('m-member',?,'member','MEMBER')`, ws)
	const n = `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<20000) `
	execOrFatal(t, db, n+`INSERT INTO chats(id,agent_id,workspace_id,created_by,visibility) SELECT 'c'||i,'atlas',?,?,'group' FROM n`, ws, owner)
	execOrFatal(t, db, n+`INSERT INTO chat_participants(chat_id,user_id) SELECT 'c'||i,'member' FROM n WHERE i%2=0`)
	execOrFatal(t, db, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<50) INSERT INTO agents(id,workspace_id,name,slug) SELECT 'a'||i,?,'Agent '||i,'a'||i FROM n`, ws)
	execOrFatal(t, db, `INSERT INTO access_grants(id,member_id,resource_kind,agent_id,operation,created_by,created_at) SELECT 'g-'||id,'m-member','agent',id,'chat',?,'2026-12-01T00:00:00Z' FROM agents WHERE id='atlas' OR slug LIKE 'a%'`, owner)
	execOrFatal(t, db, n+`INSERT INTO inbox_items(id,workspace_id,kind,source_id,target_user_id,title,state,payload_json) SELECT 'i'||i,?,'message','chat_reply_c'||i||'_member','member','Atlas replied','unread',json_object('chat_id','c'||i) FROM n`, ws)

	visible, args := inboxVisibilityClause("member", "MEMBER")
	without := strings.Replace(visible, chataudience.ReplyInboxReadSQL, `? IS ? AND ? IS ? AND ? IS NOT NULL`, 1)
	if without == visible {
		t.Fatal("the rule is not part of the inbox")
	}
	args = append([]any{"member", ws}, args...)
	for _, c := range []struct {
		name, clause, mode string
		want               int
	}{{"without the rule", without, "trusted", 20000}, {"with the rule", visible, "trusted", 10000}, {"a guest without the rule", without, "restricted", 20000}, {"a guest with the rule", visible, "restricted", 10000}} {
		execOrFatal(t, db, `UPDATE workspace_members SET access_mode=? WHERE id='m-member'`, c.mode)
		best := time.Hour
		for range 5 {
			var got int
			start := time.Now()
			if err := db.QueryRow(inboxUnreadCountSQL(c.clause), args...).Scan(&got); err != nil || got != c.want {
				t.Fatalf("%s: %d %v", c.name, got, err)
			}
			best = min(best, time.Since(start))
		}
		t.Logf("%s: %v for 20000 replies", c.name, best)
	}
	// Only the rule for replies: other rules of the inbox are asked for few items.
	rows, err := db.Query(`EXPLAIN QUERY PLAN SELECT COUNT(*) FROM inbox_items WHERE workspace_id=? AND (`+chataudience.ReplyInboxReadSQL+`)`, append([]any{ws}, chataudience.ReplyInboxReadArgs("member")...)...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	// The view of what guests may use names its own tables like this rule does.
	// It must be read once, not for every item.
	view := map[int]bool{}
	once := map[int]bool{}
	for rows.Next() {
		var id, parent, unused int
		var step string
		if err := rows.Scan(&id, &parent, &unused, &step); err != nil {
			t.Fatal(err)
		}
		once[id] = once[parent] || strings.HasPrefix(step, "LIST SUBQUERY")
		if view[parent] || strings.HasSuffix(step, " live_access_grants") {
			if view[id] = true; !once[id] {
				t.Errorf("reads what guests may use for every item: %s", step)
			}
			continue
		}
		t.Log(step)
		for _, table := range []string{"c", "wm", "p", "g", "s", "d", "m"} {
			if !once[id] && (step == "SCAN "+table || strings.HasPrefix(step, "SCAN "+table+" ")) {
				t.Errorf("reads a whole table for every item: %s", step)
			}
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
}
