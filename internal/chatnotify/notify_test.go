package chatnotify

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/chatbridge"
	"github.com/crewship-ai/crewship/internal/inbox"
	"github.com/crewship-ai/crewship/internal/testutil"
	_ "modernc.org/sqlite"
)

func quietLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func newNotifyTestDB(t *testing.T) *sql.DB {
	t.Helper()
	db := testutil.MigratedSQLDB(t)
	seed := []string{
		`INSERT INTO workspaces (id, name, slug) VALUES ('ws1', 'W', 'w')`,
		`INSERT INTO users (id, email, full_name) VALUES ('u1', 'u1@x.io', 'U One')`,
		`INSERT INTO users (id, email, full_name) VALUES ('u2', 'u2@x.io', 'U Two')`,
		`INSERT INTO workspace_members (id, workspace_id, user_id, role) VALUES ('m1', 'ws1', 'u1', 'MEMBER'), ('m2', 'ws1', 'u2', 'MEMBER')`,
		`INSERT INTO crews (id, workspace_id, name, slug) VALUES ('cr1', 'ws1', 'C', 'c')`,
		`INSERT INTO agents (id, workspace_id, crew_id, name, slug, agent_role) VALUES ('ag1', 'ws1', 'cr1', 'Atlas', 'atlas', 'AGENT')`,
		`INSERT INTO chats (id, agent_id, workspace_id, created_by, title, status) VALUES ('c1', 'ag1', 'ws1', 'u1', 'Deploy help', 'ACTIVE')`,
	}
	for _, q := range seed {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("seed %q: %v", q, err)
		}
	}
	return db
}

// fakeHub scripts the "is the user watching the session channel" answer
// and records inbox.updated broadcasts.
type fakeHub struct {
	subscribed map[string]bool // key: channel + "|" + userID
	broadcasts []string        // channels that got inbox.updated, with what it says
}

func (f *fakeHub) IsUserSubscribed(channel, userID string) bool {
	return f.subscribed[channel+"|"+userID]
}

func (f *fakeHub) BroadcastChannel(prefix, id, eventType string, payload any) {
	if eventType == "inbox.updated" {
		f.broadcasts = append(f.broadcasts, fmt.Sprint(prefix, ":", id, " ", payload))
	}
}

func baseNotification() chatbridge.ReplyNotification {
	return chatbridge.ReplyNotification{
		ChatID:       "c1",
		WorkspaceID:  "ws1",
		AgentID:      "ag1",
		AgentSlug:    "atlas",
		Visibility:   "private",
		AuthorUserID: "u1",
		ReplyText:    "Deploy finished — 3 services green.",
	}
}

func TestNotify_CreatorGetsInboxItemWhenNotWatching(t *testing.T) {
	db := newNotifyTestDB(t)
	hub := &fakeHub{subscribed: map[string]bool{}}
	n := New(db, hub, quietLogger())

	rn := baseNotification()
	rn.RepliedAt = mustTime(t, "2026-07-02T10:00:00.123Z")
	n.NotifyAssistantReply(context.Background(), rn)

	var target, title, body, state, payload string
	err := db.QueryRow(`SELECT target_user_id, title, body_md, state, payload_json
		FROM inbox_items WHERE kind='message' AND source_id='chat_reply_c1_u1'`).
		Scan(&target, &title, &body, &state, &payload)
	if err != nil {
		t.Fatalf("read inbox row: %v", err)
	}
	if target != "u1" || state != "unread" {
		t.Errorf("target=%q state=%q, want u1/unread", target, state)
	}
	if !strings.Contains(title, "Atlas") {
		t.Errorf("title %q should carry the agent name", title)
	}
	if !strings.Contains(body, "Deploy finished") {
		t.Errorf("body %q should carry the reply preview", body)
	}
	if !strings.Contains(payload, `"chat_url":"/chat/atlas?session=c1"`) {
		t.Errorf("payload %q missing deep link", payload)
	}
	if !strings.Contains(payload, `"replied_at":"2026-07-02T10:00:00.123Z"`) {
		t.Errorf("payload %q must carry exact reply persist timestamp", payload)
	}
	if len(hub.broadcasts) != 1 || hub.broadcasts[0] != "user:u1 map[source:chat_reply]" {
		t.Errorf("broadcasts = %v, want one to the recipient without the chat", hub.broadcasts)
	}
}

func TestNotify_SkipsUserWatchingTheSession(t *testing.T) {
	db := newNotifyTestDB(t)
	hub := &fakeHub{subscribed: map[string]bool{"session:c1|u1": true}}
	n := New(db, hub, quietLogger())

	n.NotifyAssistantReply(context.Background(), baseNotification())

	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM inbox_items`).Scan(&count); err != nil {
		t.Fatalf("count: %v", err)
	}
	if count != 0 {
		t.Errorf("inbox rows = %d, want 0 (user is watching live)", count)
	}
	if len(hub.broadcasts) != 0 {
		t.Errorf("broadcasts = %v, want none", hub.broadcasts)
	}
}

func TestNotify_GroupChatNotifiesParticipantsExceptAuthor(t *testing.T) {
	db := newNotifyTestDB(t)
	if _, err := db.Exec(`UPDATE chats SET visibility='group' WHERE id='c1'`); err != nil {
		t.Fatalf("set group: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO chat_participants (chat_id, user_id, role) VALUES ('c1','u2','member')`); err != nil {
		t.Fatalf("seed participant: %v", err)
	}
	hub := &fakeHub{subscribed: map[string]bool{}}
	n := New(db, hub, quietLogger())

	rn := baseNotification()
	rn.Visibility = "group"
	rn.AuthorUserID = "u1" // u1 sent the @mention that triggered the reply
	n.NotifyAssistantReply(context.Background(), rn)

	rows, err := db.Query(`SELECT target_user_id FROM inbox_items WHERE kind='message' ORDER BY target_user_id`)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	defer rows.Close()
	var targets []string
	for rows.Next() {
		var u string
		if err := rows.Scan(&u); err != nil {
			t.Fatalf("scan: %v", err)
		}
		targets = append(targets, u)
	}
	if len(targets) != 1 || targets[0] != "u2" {
		t.Errorf("targets = %v, want [u2] (author u1 excluded in group chat)", targets)
	}
}

func TestNotify_SecondReplyUpdatesExistingItem(t *testing.T) {
	db := newNotifyTestDB(t)
	hub := &fakeHub{subscribed: map[string]bool{}}
	n := New(db, hub, quietLogger())

	n.NotifyAssistantReply(context.Background(), baseNotification())
	rn := baseNotification()
	rn.ReplyText = "Follow-up: logs attached."
	n.NotifyAssistantReply(context.Background(), rn)

	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM inbox_items WHERE kind='message'`).Scan(&count); err != nil {
		t.Fatalf("count: %v", err)
	}
	if count != 1 {
		t.Fatalf("rows = %d, want 1 (dedupe per user+chat)", count)
	}
	var body string
	if err := db.QueryRow(`SELECT body_md FROM inbox_items WHERE source_id='chat_reply_c1_u1'`).Scan(&body); err != nil {
		t.Fatalf("read: %v", err)
	}
	if !strings.Contains(body, "Follow-up") {
		t.Errorf("body %q, want refreshed preview", body)
	}
}

func TestNotify_PreviewTruncatedAndScrubbed(t *testing.T) {
	db := newNotifyTestDB(t)
	hub := &fakeHub{subscribed: map[string]bool{}}
	n := New(db, hub, quietLogger())

	rn := baseNotification()
	rn.ReplyText = "token is ghp_abcdefghijklmnopqrstuvwxyz0123456789 " + strings.Repeat("x", 500)
	n.NotifyAssistantReply(context.Background(), rn)

	var body string
	if err := db.QueryRow(`SELECT body_md FROM inbox_items WHERE source_id='chat_reply_c1_u1'`).Scan(&body); err != nil {
		t.Fatalf("read: %v", err)
	}
	if strings.Contains(body, "ghp_abcdefghijklmnopqrstuvwxyz0123456789") {
		t.Errorf("preview leaked a credential: %q", body)
	}
	if got := len([]rune(body)); got > 140 {
		t.Errorf("preview length = %d runes, want ≤140 (120 + ellipsis headroom)", got)
	}
}

// A recipient whose read cursor already covers the reply timestamp must
// NOT get a bell item — this is the mark-read vs in-flight-notifier race:
// if MarkChatRead commits before the notifier runs, the upsert would
// otherwise resurrect an item the cursor already supersedes.
func TestNotify_SkipsRecipientWithFreshCursor(t *testing.T) {
	db := newNotifyTestDB(t)
	hub := &fakeHub{subscribed: map[string]bool{}}
	n := New(db, hub, quietLogger())

	rn := baseNotification()
	rn.RepliedAt = mustTime(t, "2026-07-02T10:00:00.500Z")
	// Cursor at the exact same millisecond as the reply — >= must absorb
	// the boundary (the mark-read that raced us saw this reply).
	if _, err := db.Exec(`INSERT INTO chat_read_cursors (user_id, chat_id, last_read_at)
		VALUES ('u1', 'c1', '2026-07-02T10:00:00.500Z')`); err != nil {
		t.Fatalf("seed cursor: %v", err)
	}

	n.NotifyAssistantReply(context.Background(), rn)

	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM inbox_items`).Scan(&count); err != nil {
		t.Fatalf("count: %v", err)
	}
	if count != 0 {
		t.Errorf("inbox rows = %d, want 0 (cursor >= reply timestamp)", count)
	}
	if len(hub.broadcasts) != 0 {
		t.Errorf("broadcasts = %v, want none", hub.broadcasts)
	}
}

// A stale cursor (older than the reply) must still notify — the skip is
// strictly "cursor covers this reply", never "cursor exists".
func TestNotify_NotifiesRecipientWithStaleCursor(t *testing.T) {
	db := newNotifyTestDB(t)
	hub := &fakeHub{subscribed: map[string]bool{}}
	n := New(db, hub, quietLogger())

	rn := baseNotification()
	rn.RepliedAt = mustTime(t, "2026-07-02T10:00:00.500Z")
	if _, err := db.Exec(`INSERT INTO chat_read_cursors (user_id, chat_id, last_read_at)
		VALUES ('u1', 'c1', '2026-07-02T09:59:59.000Z')`); err != nil {
		t.Fatalf("seed cursor: %v", err)
	}

	n.NotifyAssistantReply(context.Background(), rn)

	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM inbox_items WHERE target_user_id='u1'`).Scan(&count); err != nil {
		t.Fatalf("count: %v", err)
	}
	if count != 1 {
		t.Errorf("inbox rows = %d, want 1 (cursor is older than the reply)", count)
	}
}

func mustTime(t *testing.T, iso string) time.Time {
	t.Helper()
	ts, err := time.Parse("2006-01-02T15:04:05.000Z", iso)
	if err != nil {
		t.Fatalf("parse %q: %v", iso, err)
	}
	return ts.UTC()
}

// A system-initiated chat — routine dispatch, scheduler, webhook — is created
// with no user at all: created_by is NULL and nobody joins it as a participant
// (internal/api.InternalHandler.CreateChat, which documents the NULL for
// exactly this class of chat). The recipient set is therefore empty and the
// projection raises nothing, no matter who calls it.
//
// This is pinned rather than assumed because #1835 made routine steps persist
// their assistant reply, and the decision NOT to bell those replies has to be a
// property of the projection rather than of where the call happens to sit —
// internal/pipeline's runner does not use the Bridge today, but "the call is
// somewhere else" is not an invariant. The invariant is: a conversation nobody
// is in has nobody to notify. It stops holding the day system chats get an
// owner, and this test is what says so.
func TestNotify_SystemInitiatedChatRaisesNothing(t *testing.T) {
	db := newNotifyTestDB(t)
	if _, err := db.Exec(`INSERT INTO chats (id, agent_id, workspace_id, created_by, title, status)
		VALUES ('cron1', 'ag1', 'ws1', NULL, 'Pipeline pln_1 · step notify', 'ACTIVE')`); err != nil {
		t.Fatalf("seed system chat: %v", err)
	}
	hub := &fakeHub{subscribed: map[string]bool{}}
	n := New(db, hub, quietLogger())

	rn := baseNotification()
	rn.ChatID = "cron1"
	rn.AuthorUserID = "" // no human triggered this turn
	rn.ReplyText = "Nightly sweep finished — 3 services green."
	n.NotifyAssistantReply(context.Background(), rn)

	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM inbox_items`).Scan(&count); err != nil {
		t.Fatalf("count: %v", err)
	}
	if count != 0 {
		t.Errorf("inbox rows = %d, want 0 (a chat nobody is in has nobody to notify)", count)
	}
	if len(hub.broadcasts) != 0 {
		t.Errorf("broadcasts = %v, want none", hub.broadcasts)
	}
}

func TestNotify_EmptyReplyOrMissingChatIsNoop(t *testing.T) {
	db := newNotifyTestDB(t)
	hub := &fakeHub{subscribed: map[string]bool{}}
	n := New(db, hub, quietLogger())

	rn := baseNotification()
	rn.ReplyText = "   "
	n.NotifyAssistantReply(context.Background(), rn)

	rn = baseNotification()
	rn.ChatID = "nope"
	n.NotifyAssistantReply(context.Background(), rn)

	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM inbox_items`).Scan(&count); err != nil {
		t.Fatalf("count: %v", err)
	}
	if count != 0 {
		t.Errorf("rows = %d, want 0", count)
	}
}

// Being on the list of a chat is no right to read it. The preview is written
// only for those who may, and for nobody when that cannot be checked.
func TestNotify_OnlyThoseWhoMayReadTheChat(t *testing.T) {
	for name, tc := range map[string]struct {
		change string
		want   string
	}{
		"both may read":             {``, "u1,u2"},
		"left the workspace":        {`DELETE FROM workspace_members WHERE user_id='u2'`, "u1"},
		"guest without access":      {`UPDATE workspace_members SET access_mode='restricted' WHERE user_id='u2'`, "u1"},
		"chat closed during a run":  {`UPDATE chats SET visibility='private', private_artifact_author_user_id='u1'`, "u1"},
		"group chat, source of one": {`UPDATE chats SET private_artifact_author_user_id='u1'`, ""},
		"author left the workspace": {`DELETE FROM workspace_members WHERE user_id='u1'`, "u2"},
		"cannot be checked":         {`ALTER TABLE workspace_members RENAME TO unavailable_members`, ""},
	} {
		t.Run(name, func(t *testing.T) {
			db := newNotifyTestDB(t)
			for _, q := range []string{`UPDATE chats SET visibility='group'`, `INSERT INTO chat_participants(chat_id,user_id) VALUES('c1','u2')`, tc.change} {
				if _, err := db.Exec(q); err != nil {
					t.Fatal(err)
				}
			}
			hub := &fakeHub{}
			rn := baseNotification()
			rn.Visibility, rn.AuthorUserID = "group", ""
			New(db, hub, quietLogger()).NotifyAssistantReply(t.Context(), rn)
			var got string
			if err := db.QueryRow(`SELECT COALESCE(group_concat(target_user_id),'') FROM (SELECT target_user_id FROM inbox_items ORDER BY target_user_id)`).Scan(&got); err != nil {
				t.Fatal(err)
			}
			if got != tc.want || len(hub.broadcasts) != len(strings.FieldsFunc(tc.want, func(r rune) bool { return r == ',' })) {
				t.Errorf("notified %q, live %v, want %q", got, hub.broadcasts, tc.want)
			}
		})
	}
}

// Somebody who is taken out of the chat while the notice is being written gets
// none: either they are out first, or the removal waits for the notice.
func TestNotify_RemovedBetweenTheCheckAndTheWrite(t *testing.T) {
	db := newNotifyTestDB(t)
	for _, q := range []string{`UPDATE chats SET visibility='group'`, `INSERT INTO chat_participants(chat_id,user_id) VALUES('c1','u2')`} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	conn, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(t.Context(), `PRAGMA busy_timeout=50`); err != nil {
		t.Fatal(err)
	}
	n := New(db, &fakeHub{}, quietLogger())
	checks, removed := 0, false
	n.afterCheck = func() {
		checks++
		_, err := conn.ExecContext(context.Background(), `DELETE FROM chat_participants WHERE chat_id='c1' AND user_id='u2'`)
		removed = err == nil
		if err != nil && !strings.Contains(err.Error(), "locked") {
			t.Errorf("remove: %v", err)
		}
	}
	rn := baseNotification()
	rn.Visibility, rn.AuthorUserID = "group", "u1"
	n.NotifyAssistantReply(t.Context(), rn)

	var rows int
	if err := db.QueryRow(`SELECT COUNT(*) FROM inbox_items WHERE target_user_id='u2'`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if checks != 1 {
		t.Fatalf("checked %d recipients, want 1", checks)
	}
	if removed && rows != 0 {
		t.Error("somebody already taken out of the chat was sent its text")
	}
	if !removed && rows != 1 {
		t.Errorf("the removal waited, but %d notices were written", rows)
	}
}

type sentItems struct {
	db   *sql.DB
	seen []int
}

func (s *sentItems) NotifyInboxItem(ctx context.Context, item inbox.Item) {
	var stored int
	_ = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM inbox_items WHERE source_id=? AND target_user_id=?`, item.SourceID, item.TargetUserID).Scan(&stored)
	s.seen = append(s.seen, stored)
}

// Nothing leaves the server for a notice that is not stored, and one that is
// stored leaves once.
func TestNotify_SendsOutOnlyWhatIsStored(t *testing.T) {
	db := newNotifyTestDB(t)
	sent := &sentItems{db: db}
	t.Cleanup(inbox.SetExternalNotifierForTesting(sent))
	n := New(db, &fakeHub{}, quietLogger())
	n.NotifyAssistantReply(t.Context(), baseNotification())
	if len(sent.seen) != 1 || sent.seen[0] != 1 {
		t.Fatalf("sent %v, want one stored notice", sent.seen)
	}
	if _, err := db.Exec(`CREATE TRIGGER refuse BEFORE UPDATE ON inbox_items BEGIN SELECT RAISE(ABORT,'refused'); END`); err != nil {
		t.Fatal(err)
	}
	n.NotifyAssistantReply(t.Context(), baseNotification())
	if len(sent.seen) != 1 {
		t.Errorf("sent %v after a write that failed", sent.seen)
	}
}
