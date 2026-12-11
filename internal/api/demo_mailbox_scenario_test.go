package api

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/crewship-ai/crewship/cmd/crewship/seeddata"
	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/chatqueue"
)

func TestDemoChatMailboxScenario(t *testing.T) {
	f := newInstanceFixture(t)
	var err error
	f.r, err = NewRouter(f.db, "this-is-a-32-char-test-secret-pad", newTestLogger(), func(r *Router) { r.demoWorkspace = "ws-old" })
	if err != nil {
		t.Fatal(err)
	}
	path := demoScenarioPath + "?workspace_id=ws-old"
	body := `{"key":"chat_mailbox","version":1}`
	post := func() map[string]string {
		t.Helper()
		w := f.do(f.boss, http.MethodPost, path, body)
		wantCode(t, w, http.StatusOK, "chat_mailbox")
		var out map[string]string
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	if got := post(); got["status"] != "MISSING" {
		t.Fatalf("without the demo agent and people: %v", got)
	}
	mustExec(t, f.db, `INSERT INTO crews (id, workspace_id, name, slug) VALUES ('c-eng', 'ws-old', 'Engineering', 'engineering')`)
	mustExec(t, f.db, `INSERT INTO agents (id, workspace_id, crew_id, name, slug) VALUES ('ag-alex', 'ws-old', 'c-eng', 'Alex', 'alex')`)
	// The people under their unsuffixed catalogue addresses are not the
	// team-chat seed's people in this workspace.
	for _, key := range demoMailboxPeople {
		seedInstanceUser(t, f.db, "plain-"+key, key+".team-demo@crewship.invalid", "ws-old", "MEMBER")
	}
	if got := post(); got["status"] != "MISSING" {
		t.Fatalf("with unsuffixed people only: %v", got)
	}
	// The team-chat seed provisions them with the workspace's suffix.
	for _, key := range demoMailboxPeople {
		seedInstanceUser(t, f.db, key, seeddata.TeamChatEmail("ws-old", key), "ws-old", "MEMBER")
	}

	first := post()
	if first["status"] != "CREATED" || first["id"] == "" {
		t.Fatalf("first run: %v", first)
	}
	if again := post(); again["status"] != "EXISTING" || again["id"] != first["id"] {
		t.Fatalf("second run is not idempotent: %v", again)
	}

	ctx := context.Background()
	q := chatqueue.NewStore(f.db)
	rows, err := f.db.Query(`SELECT id, created_by, visibility FROM chats WHERE agent_id = 'ag-alex' ORDER BY created_at`)
	if err != nil {
		t.Fatal(err)
	}
	type chat struct{ id, owner, visibility string }
	var chats []chat
	for rows.Next() {
		var c chat
		if err := rows.Scan(&c.id, &c.owner, &c.visibility); err != nil {
			t.Fatal(err)
		}
		chats = append(chats, c)
	}
	rows.Close()
	if len(chats) != 4 {
		t.Fatalf("want 4 demo chats, got %d", len(chats))
	}
	owners := map[string]bool{}
	for _, c := range chats {
		owners[c.owner] = true
	}
	if len(owners) != 4 {
		t.Fatalf("chats must belong to different people: %v", chats)
	}

	// Two direct chats and the group chat wait for the agent; the chat held
	// for a credential is not in the mailbox.
	mailbox, err := q.MailboxChats(ctx, "ag-alex", 10)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{chats[0].id: true, chats[1].id: true, first["id"]: true}
	for _, id := range mailbox {
		delete(want, id)
	}
	if len(mailbox) != 3 || len(want) != 0 {
		t.Fatalf("mailbox chats = %v, chats = %v", mailbox, chats)
	}

	// The third chat is held behind a credential wait.
	held, err := q.HeldByCredentialWait(ctx, chats[2].id)
	if err != nil || !held {
		t.Fatalf("credential chat not held: %v %v", held, err)
	}
	if items, _ := q.List(ctx, chats[2].id); len(items) != 1 || items[0].State != chatqueue.StateQueued {
		t.Fatalf("credential chat queue: %+v", items)
	}

	// The group chat holds queued messages from two members.
	group := chats[3]
	if group.id != first["id"] || group.visibility != "group" || group.owner != "boss" {
		t.Fatalf("group chat: %+v", group)
	}
	items, err := q.List(ctx, group.id)
	if err != nil {
		t.Fatal(err)
	}
	authors := map[string]bool{}
	for _, it := range items {
		authors[it.UserID] = true
	}
	if len(items) != 2 || len(authors) != 2 {
		t.Fatalf("group queue: %+v", items)
	}
	var participants int
	if err := f.db.QueryRow(`SELECT COUNT(*) FROM chat_participants WHERE chat_id = ?`, group.id).Scan(&participants); err != nil || participants != 3 {
		t.Fatalf("group participants = %d (%v)", participants, err)
	}

	var total int
	if err := f.db.QueryRow(`SELECT COUNT(*) FROM chat_queued_messages`).Scan(&total); err != nil || total != 6 {
		t.Fatalf("queued rows after two runs = %d (%v)", total, err)
	}

	// Every row carries its sender's authority, as a real send records it,
	// and that authority still holds when the queue resumes it; otherwise
	// the mailbox pauses the rows (authority_required) and the credential
	// sweep drops the wait.
	resumes := func(authority, user, chatID string) {
		t.Helper()
		var r chataudience.Receipt
		if err := json.Unmarshal([]byte(authority), &r); err != nil || r.UserID != user || r.ChatID != chatID {
			t.Fatalf("authority %q of %s in %s", authority, user, chatID)
		}
		again, err := chataudience.CaptureTrusted(ctx, f.db, chatID, user, &r)
		if err != nil || again == nil || *again != r {
			t.Fatalf("authority of %s in %s does not hold: %+v %v", user, chatID, again, err)
		}
	}
	for _, c := range chats {
		items, err := q.List(ctx, c.id)
		if err != nil {
			t.Fatal(err)
		}
		for _, it := range items {
			if it.State != chatqueue.StateQueued || it.NotRunReason != "" {
				t.Fatalf("item %s: %+v", it.ID, it)
			}
			resumes(it.Authority, it.UserID, c.id)
		}
	}
	waits, err := q.ChatWaits(ctx, chats[2].id)
	if err != nil || len(waits) != 1 {
		t.Fatalf("credential waits = %+v (%v)", waits, err)
	}
	resumes(waits[0].Authority, waits[0].UserID, chats[2].id)

	// Rows an earlier version of the scenario wrote without authority (and
	// that the mailbox then paused) are repaired by the next run.
	mustExec(t, f.db, `UPDATE chat_queued_messages SET authority = '', state = 'paused', not_run_reason = 'authority_required'`)
	mustExec(t, f.db, `UPDATE chat_credential_waits SET authority = ''`)
	if again := post(); again["status"] != "EXISTING" {
		t.Fatalf("repair run: %v", again)
	}
	var unauthorised int
	if err := f.db.QueryRow(`SELECT (SELECT COUNT(*) FROM chat_queued_messages WHERE authority = '' OR state <> 'queued' OR not_run_reason <> '')
		+ (SELECT COUNT(*) FROM chat_credential_waits WHERE authority = '' OR state <> 'waiting')`).Scan(&unauthorised); err != nil || unauthorised != 0 {
		t.Fatalf("rows left without authority after a repair run = %d (%v)", unauthorised, err)
	}
	if err := f.db.QueryRow(`SELECT COUNT(*) FROM chat_queued_messages`).Scan(&total); err != nil || total != 6 {
		t.Fatalf("queued rows after the repair run = %d (%v)", total, err)
	}

	// Once the queued messages ran (saved as transcript messages), a re-run
	// does not queue them again: each was accepted once under its client
	// message id (safe retry).
	rows, err = f.db.Query(`SELECT chat_id, id FROM chat_queued_messages`)
	if err != nil {
		t.Fatal(err)
	}
	var ran [][2]string
	for rows.Next() {
		var chat, id string
		if err := rows.Scan(&chat, &id); err != nil {
			t.Fatal(err)
		}
		ran = append(ran, [2]string{chat, id})
	}
	rows.Close()
	for _, r := range ran {
		if err := q.DeleteSaved(ctx, r[0], r[1], "msg-"+r[1]); err != nil {
			t.Fatal(err)
		}
	}
	if again := post(); again["status"] != "EXISTING" {
		t.Fatalf("run after the queue ran: %v", again)
	}
	if err := f.db.QueryRow(`SELECT COUNT(*) FROM chat_queued_messages`).Scan(&total); err != nil || total != 0 {
		t.Fatalf("a re-run queued %d messages that already ran (%v)", total, err)
	}
}
