package chatnotify

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/database"
)

// A person an upgrade took out of a private chat hears nothing about it.
func TestNotify_NobodyWhoWasTakenOutOfAPrivateChat(t *testing.T) {
	db, err := database.Open(filepath.Join(t.TempDir(), "chats.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := database.MigrateBefore(t.Context(), db.DB, quietLogger(), "private_artifact_group_chats"); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO workspaces (id, name, slug) VALUES ('ws1', 'W', 'w')`,
		`INSERT INTO users (id, email) VALUES ('u1', 'u1@x.io'), ('u2', 'u2@x.io')`,
		`INSERT INTO workspace_members (id, workspace_id, user_id, role) VALUES ('m1', 'ws1', 'u1', 'MEMBER'), ('m2', 'ws1', 'u2', 'MEMBER')`,
		`INSERT INTO agents (id, workspace_id, name, slug) VALUES ('ag1', 'ws1', 'Atlas', 'atlas')`,
		`INSERT INTO chats (id, agent_id, workspace_id, created_by, visibility) VALUES ('c2', 'ag1', 'ws1', 'u1', 'group')`,
		`INSERT INTO chat_participants (chat_id, user_id, role) VALUES ('c2', 'u1', 'owner'), ('c2', 'u2', 'member')`,
		`INSERT INTO chats (id, agent_id, workspace_id, created_by, visibility, private_artifact_author_user_id) VALUES ('c1', 'ag1', 'ws1', 'u1', 'group', 'u1')`,
		`INSERT INTO chat_participants (chat_id, user_id, role) VALUES ('c1', 'u1', 'owner'), ('c1', 'u2', 'member')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	told := func(chat string) string {
		t.Helper()
		if _, err := db.Exec(`DELETE FROM inbox_items`); err != nil {
			t.Fatal(err)
		}
		n := baseNotification()
		n.ChatID = chat
		if err := db.QueryRow(`SELECT visibility FROM chats WHERE id=?`, chat).Scan(&n.Visibility); err != nil {
			t.Fatal(err)
		}
		n.AuthorUserID = "" // nobody is left out for having asked
		New(db.DB, &fakeHub{subscribed: map[string]bool{}}, quietLogger()).NotifyAssistantReply(t.Context(), n)
		rows, err := db.Query(`SELECT target_user_id FROM inbox_items ORDER BY target_user_id`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var users []string
		for rows.Next() {
			var user string
			if err := rows.Scan(&user); err != nil {
				t.Fatal(err)
			}
			users = append(users, user)
		}
		return strings.Join(users, " ")
	}
	// Nobody may read the closed chat, so nobody hears of an answer in it.
	for chat, want := range map[string]string{"c1": "", "c2": "u1 u2"} {
		if got := told(chat); got != want {
			t.Fatalf("before the upgrade told %q about %s, want %q", got, chat, want)
		}
	}
	if err := database.Migrate(t.Context(), db.DB, quietLogger()); err != nil {
		t.Fatal(err)
	}
	for chat, want := range map[string]string{"c1": "u1", "c2": "u1 u2"} {
		if got := told(chat); got != want {
			t.Errorf("after the upgrade told %q about %s, want %q", got, chat, want)
		}
	}
}
