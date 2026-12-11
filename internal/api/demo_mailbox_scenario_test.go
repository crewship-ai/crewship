package api

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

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
	for _, email := range demoMailboxPeople {
		seedInstanceUser(t, f.db, email[:4], email, "ws-old", "MEMBER")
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
}
