package database

import (
	"bytes"
	"context"
	"database/sql"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/chataudience"
)

const joinedLongAgo = "2026-11-02T08:15:00.123Z"

type groupChats struct {
	*testing.T
	db *sql.DB
}

func (g groupChats) exec(query string, args ...any) {
	g.Helper()
	if _, err := g.db.ExecContext(g.Context(), query, args...); err != nil {
		g.Fatalf("%s: %v", query, err)
	}
}

// rows is the whole answer of a query as text.
func (g groupChats) rows(query string, args ...any) string {
	g.Helper()
	rows, err := g.db.QueryContext(g.Context(), query, args...)
	if err != nil {
		g.Fatalf("%s: %v", query, err)
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		g.Fatal(err)
	}
	var out strings.Builder
	for rows.Next() {
		values, into := make([]sql.NullString, len(columns)), make([]any, len(columns))
		for i := range values {
			into[i] = &values[i]
		}
		if err := rows.Scan(into...); err != nil {
			g.Fatal(err)
		}
		for i, value := range values {
			if i > 0 {
				out.WriteString("|")
			}
			out.WriteString(value.String)
		}
		out.WriteString("\n")
	}
	if err := rows.Err(); err != nil {
		g.Fatal(err)
	}
	return out.String()
}

func (g groupChats) reads(chat, user string) bool {
	g.Helper()
	ok, err := chataudience.CanRead(g.Context(), g.db, chat, user)
	if err != nil {
		g.Fatal(err)
	}
	return ok
}

// chat is a private chat of the author with one message.
func (g groupChats) chat(id string) {
	g.exec(`INSERT INTO chats(id,workspace_id,agent_id,created_by,visibility,title) VALUES(?,'ws','agent','author','private','A title')`, id)
	g.exec(`INSERT INTO conversation_messages(id,session_id,agent_id,role,content,author_user_id,ts) VALUES(?,?,'agent','user','Create it','author','2026-11-01T00:00:00Z')`, "m-"+id, id)
}

// consent is how a chat is marked: its author asked for a private document.
func (g groupChats) consent(chat string) {
	g.exec(`INSERT INTO document_creation_consents(message_id,workspace_id,human_user_id,chat_id,submission_id,created_at) VALUES(?,'ws','author',?,?,'2026-11-01T00:00:00Z')`, "m-"+chat, chat, chat)
}

// addPeople is what adding a colleague did to a chat.
func (g groupChats) addPeople(chat string) {
	g.exec(`INSERT INTO chat_participants(chat_id,user_id,role,joined_at) VALUES(?,'author','owner','2026-11-02T08:15:00.000Z'),(?,'colleague','member',?),(?,'second','owner',?)`, chat, chat, joinedLongAgo, chat, joinedLongAgo)
	g.exec(`UPDATE chats SET visibility='group' WHERE id=?`, chat)
}

const groupChatsState = `SELECT c.id,c.visibility,COALESCE(c.private_artifact_author_user_id,'none'),c.created_by,c.agent_id,c.title,c.updated_at,
 (SELECT group_concat(user_id||' '||role||' '||joined_at) FROM (SELECT * FROM chat_participants p WHERE p.chat_id=c.id ORDER BY user_id)) FROM chats c WHERE c.id LIKE ? ORDER BY c.id`

func TestPrivateArtifactGroupChatsUpgrade(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "chats.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	silent := slog.New(slog.DiscardHandler)
	if err := MigrateBefore(t.Context(), db.DB, silent, "private_artifact_group_chats"); err != nil {
		t.Fatal(err)
	}
	g := groupChats{t, db.DB}
	g.exec(`INSERT INTO workspaces(id,name,slug) VALUES('ws','Workspace','ws')`)
	g.exec(`INSERT INTO agents(id,workspace_id,name,slug) VALUES('agent','ws','Agent','agent'),('other-agent','ws','Other','other')`)
	for user, role := range map[string]string{"author": "MEMBER", "owner": "OWNER", "admin": "ADMIN", "colleague": "MEMBER", "second": "MEMBER"} {
		g.exec(`INSERT INTO users(id,email) VALUES(?,?)`, user, user+"@example.test")
		g.exec(`INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES(?,'ws',?,?)`, "wm-"+user, user, role)
	}

	// Chats the upgrade has to repair.
	repaired := []string{"locked-app", "locked-created", "locked-document", "locked-only-author"}
	g.chat("locked-document")
	g.consent("locked-document")
	g.addPeople("locked-document")
	g.chat("locked-app") // marked without any row that says why
	g.exec(`UPDATE chats SET private_artifact_author_user_id='author' WHERE id='locked-app'`)
	g.addPeople("locked-app")
	created := func(chat, agent string) {
		g.exec(`INSERT INTO pages(id,workspace_id,slug,name,owner_user_id,spec_json) VALUES(?,'ws',?,'Page','author','{}')`, "p-"+chat, "p-"+chat)
		g.exec(`INSERT INTO documents(workspace_id,page_id,schema_version,snapshot,projection) VALUES('ws',?,3,x'00','{}')`, "p-"+chat)
		g.exec(`INSERT INTO document_creations(page_id,workspace_id,run_id,agent_id,human_user_id,source_chat_id,submission_id,mutation_id,request_digest,created_at) VALUES(?,'ws',?,?,'author',?,'s','m',?,'2026-11-01T00:00:00Z')`,
			"p-"+chat, "run-"+chat, agent, chat, strings.Repeat("a", 64))
	}
	g.chat("locked-created")
	g.consent("locked-created")
	created("locked-created", "agent")
	g.addPeople("locked-created")
	g.chat("locked-only-author")
	g.consent("locked-only-author")
	g.exec(`INSERT INTO chat_participants(chat_id,user_id,role,joined_at) VALUES('locked-only-author','author','owner',?)`, joinedLongAgo)
	g.exec(`UPDATE chats SET visibility='group' WHERE id='locked-only-author'`)

	// Chats of which the origin does not add up, each for one reason.
	unclear := map[string]string{
		"unclear-agent":          `UPDATE conversation_messages SET agent_id='other-agent' WHERE session_id=?`,
		"unclear-role":           `UPDATE conversation_messages SET role='assistant' WHERE session_id=?`,
		"unclear-message-author": `UPDATE conversation_messages SET author_user_id='colleague' WHERE session_id=?`,
		"unclear-message-chat":   `UPDATE conversation_messages SET session_id='ordinary-private' WHERE session_id=?`,
		"unclear-chat-author":    `UPDATE chats SET created_by='colleague' WHERE id=?`,
		"unclear-chat-agent":     `UPDATE chats SET agent_id='other-agent' WHERE id=?`,
	}
	g.chat("ordinary-private")
	for chat, change := range unclear {
		g.chat(chat)
		g.consent(chat)
		g.addPeople(chat)
		g.exec(change, chat)
	}
	g.chat("unclear-created")
	g.consent("unclear-created")
	created("unclear-created", "other-agent")
	g.addPeople("unclear-created")
	unclear["unclear-created"] = ""
	// A consent never changes, so the one that does not match is a second one.
	g.chat("unclear-consent")
	g.consent("unclear-consent")
	g.exec(`INSERT INTO conversation_messages(id,session_id,agent_id,role,content,author_user_id,ts) VALUES('m2-unclear-consent','unclear-consent','agent','user','Create it','colleague','2026-11-01T00:01:00Z')`)
	g.exec(`INSERT INTO document_creation_consents(message_id,workspace_id,human_user_id,chat_id,submission_id,created_at) VALUES('m2-unclear-consent','ws','colleague','unclear-consent','second','2026-11-01T00:01:00Z')`)
	g.addPeople("unclear-consent")
	unclear["unclear-consent"] = ""
	g.chat("unclear-marked-as-group") // marked while it was a group: the mark names nobody
	g.addPeople("unclear-marked-as-group")
	g.consent("unclear-marked-as-group")
	unclear["unclear-marked-as-group"] = ""

	// Chats that are none of its business.
	g.chat("ordinary-group")
	g.addPeople("ordinary-group")
	g.chat("artifact-private")
	g.consent("artifact-private")

	for _, chat := range repaired {
		for _, user := range []string{"author", "owner", "colleague"} {
			if g.reads(chat, user) {
				t.Fatalf("%s reads %s before the upgrade, so this proves nothing", user, chat)
			}
		}
	}
	// The chosen chats are those the rule for reading lets through once they are
	// private, and no others.
	for _, chat := range append(strings.Fields(g.rows(`SELECT id FROM chats WHERE id LIKE 'unclear-%'`)), repaired...) {
		tx, err := db.BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(`UPDATE chats SET visibility='private' WHERE id=?`, chat); err != nil {
			t.Fatal(err)
		}
		_, invalid := chataudience.ResolvePrivateArtifactContext(t.Context(), tx, "ws", chat)
		_ = tx.Rollback()
		if (invalid == nil) != strings.HasPrefix(chat, "locked-") {
			t.Errorf("%s: the rule for reading says %v", chat, invalid)
		}
	}
	messages := g.rows(`SELECT * FROM conversation_messages ORDER BY id`)
	others := map[string]string{}
	for _, kind := range []string{"unclear-%", "ordinary-%", "artifact-%"} {
		others[kind] = g.rows(groupChatsState, kind)
	}

	var log bytes.Buffer
	if err := Migrate(t.Context(), db.DB, slog.New(slog.NewTextHandler(&log, nil))); err != nil {
		t.Fatal(err)
	}

	for _, chat := range repaired {
		want := chat + "|private|author|author|agent|A title|"
		state := g.rows(groupChatsState, chat)
		if !strings.HasPrefix(state, want) || strings.Contains(state, "colleague") || strings.Contains(state, "second") || !strings.Contains(state, "author owner") {
			t.Errorf("after the upgrade: %s", state)
		}
		for user, reads := range map[string]bool{"author": true, "owner": true, "admin": false, "colleague": false, "second": false} {
			if g.reads(chat, user) != reads {
				t.Errorf("%s reads %s: %v, want %v", user, chat, !reads, reads)
			}
		}
	}
	for kind, before := range others {
		if after := g.rows(groupChatsState, kind); after != before {
			t.Errorf("the upgrade changed chats it must leave alone:\n%s\nbefore:\n%s", after, before)
		}
	}
	for chat := range unclear {
		for _, user := range []string{"author", "owner", "colleague"} {
			if g.reads(chat, user) {
				t.Errorf("%s reads %s", user, chat)
			}
		}
	}
	if !g.reads("ordinary-group", "colleague") || !g.reads("artifact-private", "author") {
		t.Error("the upgrade took away a chat people could read")
	}
	if after := g.rows(`SELECT * FROM conversation_messages ORDER BY id`); after != messages {
		t.Error("the upgrade changed messages")
	}
	line := ""
	for _, one := range strings.Split(log.String(), "\n") {
		if strings.Contains(one, "made_private_again") {
			line = one
		}
	}
	if !strings.Contains(line, "made_private_again=4") || !strings.Contains(line, "left_closed=9") {
		t.Errorf("the log does not say how many: %q", line)
	}
	for _, private := range []string{"locked", "unclear", "A title", "Create it", "author", "colleague"} {
		if strings.Contains(line, private) {
			t.Errorf("the log names %q: %s", private, line)
		}
	}

	// The record says exactly what was changed.
	const record = `SELECT chat_id,workspace_id,author_user_id,agent_id,previous_visibility,removed_count,source FROM private_artifact_chat_repairs ORDER BY chat_id`
	const people = `SELECT chat_id,user_id,role,joined_at FROM private_artifact_chat_repair_people ORDER BY chat_id,user_id`
	wantRecord, wantPeople := "", ""
	for _, chat := range repaired {
		removed := "2"
		if chat == "locked-only-author" {
			removed = "0"
		} else {
			wantPeople += chat + "|colleague|member|" + joinedLongAgo + "\n" + chat + "|second|owner|" + joinedLongAgo + "\n"
		}
		wantRecord += chat + "|ws|author|agent|group|" + removed + "|upgrade\n"
	}
	if got := g.rows(record); got != wantRecord {
		t.Errorf("record:\n%swant:\n%s", got, wantRecord)
	}
	if got := g.rows(people); got != wantPeople {
		t.Errorf("people of the record:\n%swant:\n%s", got, wantPeople)
	}
	if got := g.rows(repairRuns); got != "upgrade|4|9|4\n" {
		t.Errorf("summary: %s", got)
	}
	for _, change := range []string{
		`UPDATE private_artifact_chat_repairs SET removed_count=0`, `UPDATE private_artifact_chat_repairs SET source='import'`,
		`UPDATE private_artifact_chat_repairs SET repair_id=lower(hex(randomblob(16)))`, `UPDATE private_artifact_chat_repair_people SET role='owner'`,
		`UPDATE private_artifact_chat_repair_runs SET repaired_count=0`, `DELETE FROM private_artifact_chat_repair_runs`,
	} {
		if _, err := db.Exec(change); err == nil || (!strings.Contains(err.Error(), "does not change") && !strings.Contains(err.Error(), "is permanent")) {
			t.Errorf("%s: %v", change, err)
		}
	}

	// A second start and a second run find nothing to do.
	everything := func() string {
		return g.rows(groupChatsState, "%") + g.rows(`SELECT * FROM private_artifact_chat_repairs ORDER BY chat_id`) + g.rows(people)
	}
	before := everything()
	if err := Migrate(t.Context(), db.DB, silent); err != nil {
		t.Fatal(err)
	}
	if got := g.rows(repairRuns); got != "upgrade|4|9|4\n" {
		t.Errorf("another start added a summary: %s", got)
	}
	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if n, closed, err := repairPrivateArtifactGroupChats(t.Context(), tx, "import", ""); err != nil || n != 0 || closed != 9 {
		t.Errorf("the second run repaired %d chats and left %d: %v", n, closed, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if after := everything(); after != before {
		t.Errorf("the second run changed something:\n%s\nbefore:\n%s", after, before)
	}

	// Nothing personal is left behind, and the count still says how many it was.
	g.exec(`DELETE FROM users WHERE id='second'`)
	if got := g.rows(`SELECT count(*) FROM private_artifact_chat_repair_people WHERE user_id='second'`) + g.rows(`SELECT DISTINCT removed_count FROM private_artifact_chat_repairs WHERE chat_id<>'locked-only-author'`); got != "0\n2\n" {
		t.Errorf("after the person was deleted: %s", got)
	}
	g.exec(`DELETE FROM chats WHERE id='locked-app'`)
	if got := g.rows(`SELECT (SELECT count(*) FROM private_artifact_chat_repairs WHERE chat_id='locked-app')+(SELECT count(*) FROM private_artifact_chat_repair_people WHERE chat_id='locked-app')`); got != "0\n" {
		t.Errorf("after the chat was deleted: %s", got)
	}
	g.exec(`DELETE FROM workspaces WHERE id='ws'`)
	if got := g.rows(`SELECT (SELECT count(*) FROM private_artifact_chat_repairs)+(SELECT count(*) FROM private_artifact_chat_repair_people)`); got != "0\n" {
		t.Errorf("after the workspace was deleted: %s", got)
	}
	g.exec(`DELETE FROM users`)
	if got := g.rows(repairRuns); got != "import|0|9|0\nupgrade|4|9|0\n" {
		t.Errorf("the summaries after everybody was deleted: %s", got)
	}
}

// repairRuns is what each run says, and how many of its chats are still recorded.
const repairRuns = `SELECT source,repaired_count,left_closed_count,(SELECT count(*) FROM private_artifact_chat_repairs c WHERE c.repair_id=r.repair_id)
 FROM private_artifact_chat_repair_runs r WHERE length(repair_id)=32 AND migration_version=(SELECT version FROM _migrations WHERE name='private_artifact_group_chats') ORDER BY source`

func beforeGroupChatsRepair(t *testing.T) (groupChats, func() error) {
	t.Helper()
	db, err := Open(filepath.Join(t.TempDir(), "chats.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	silent := slog.New(slog.DiscardHandler)
	if err := MigrateBefore(t.Context(), db.DB, silent, "private_artifact_group_chats"); err != nil {
		t.Fatal(err)
	}
	g := groupChats{t, db.DB}
	g.exec(`INSERT INTO workspaces(id,name,slug) VALUES('ws','Workspace','ws')`)
	g.exec(`INSERT INTO agents(id,workspace_id,name,slug) VALUES('agent','ws','Agent','agent')`)
	for _, user := range []string{"author", "colleague", "second"} {
		g.exec(`INSERT INTO users(id,email) VALUES(?,?)`, user, user+"@example.test")
	}
	return g, func() error { return Migrate(t.Context(), db.DB, silent) }
}

// Nothing to repair is an answer too, not a missing record.
func TestPrivateArtifactGroupChatsUpgrade_NothingToRepair(t *testing.T) {
	g, upgrade := beforeGroupChatsRepair(t)
	g.chat("ordinary")
	g.addPeople("ordinary")
	if err := upgrade(); err != nil {
		t.Fatal(err)
	}
	if got := g.rows(repairRuns); got != "upgrade|0|0|0\n" {
		t.Errorf("summary: %s", got)
	}
}

// Somebody without an account any more is taken out and counted, but cannot be
// listed. The count then differs from the list.
func TestPrivateArtifactGroupChatsUpgrade_PersonWithoutAccount(t *testing.T) {
	g, upgrade := beforeGroupChatsRepair(t)
	g.chat("locked")
	g.consent("locked")
	g.addPeople("locked")
	conn, err := g.db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{`PRAGMA foreign_keys=OFF`, `INSERT INTO chat_participants(chat_id,user_id,role) VALUES('locked','gone','member')`, `PRAGMA foreign_keys=ON`} {
		if _, err := conn.ExecContext(t.Context(), q); err != nil {
			t.Fatal(err)
		}
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	if err := upgrade(); err != nil {
		t.Fatal(err)
	}
	if got := g.rows(`SELECT removed_count,(SELECT group_concat(user_id) FROM (SELECT user_id FROM private_artifact_chat_repair_people ORDER BY user_id)),
		(SELECT group_concat(user_id) FROM chat_participants) FROM private_artifact_chat_repairs`); got != "3|colleague,second|author\n" {
		t.Errorf("record: %s", got)
	}
}

// The chats and their record change together or not at all.
func TestPrivateArtifactGroupChatsUpgrade_AllOrNothing(t *testing.T) {
	g, upgrade := beforeGroupChatsRepair(t)
	g.chat("locked")
	g.consent("locked")
	g.addPeople("locked")
	before := g.rows(groupChatsState, "%")
	g.exec(`CREATE TRIGGER stop_the_repair BEFORE UPDATE OF visibility ON chats BEGIN SELECT RAISE(ABORT,'stopped by the test'); END`)
	if err := upgrade(); err == nil || !strings.Contains(err.Error(), "stopped by the test") {
		t.Fatalf("the upgrade was not stopped: %v", err)
	}
	if after := g.rows(groupChatsState, "%"); after != before {
		t.Errorf("a stopped upgrade changed chats:\n%s\nbefore:\n%s", after, before)
	}
	if got := g.rows(`SELECT count(*) FROM sqlite_master WHERE name LIKE 'private_artifact_chat_repair%'`); got != "0\n" {
		t.Errorf("a stopped upgrade left a record: %s", got)
	}
	g.exec(`DROP TRIGGER stop_the_repair`)
	if err := upgrade(); err != nil {
		t.Fatal(err)
	}
	if got := g.rows(repairRuns); got != "upgrade|1|0|1\n" {
		t.Errorf("summary after the next start: %s", got)
	}
}

// The record grants nothing. Only the repair writes it, erasure clears it and
// backup knows that it stays. Anybody else who names it has to be added here.
func TestPrivateArtifactChatRepairRecordIsNotReadForAccess(t *testing.T) {
	allowed := map[string]bool{
		"internal/database/migrate_private_artifact_group_chats.go": true,
		"internal/api/admin_gdpr_erase_identity.go":                 true,
		"internal/backup/intent.go":                                 true,
		// Going back to a snapshot keeps the repair, when the record is exact.
		"internal/database/restore_snapshot_chats.go":     true,
		"internal/database/restore_snapshot_integrity.go": true,
		"internal/database/restore_snapshot_tables.go":    true,
	}
	root := filepath.Join("..", "..")
	found := 0
	for _, top := range []string{"internal", "cmd"} {
		err := filepath.WalkDir(filepath.Join(root, top), func(path string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() || strings.HasSuffix(path, "_test.go") || (!strings.HasSuffix(path, ".go") && !strings.HasSuffix(path, ".sql")) {
				return err
			}
			body, err := os.ReadFile(path)
			if err != nil || !bytes.Contains(body, []byte("private_artifact_chat_repair")) {
				return err
			}
			name, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			found++
			if !allowed[filepath.ToSlash(name)] {
				t.Errorf("%s reads the record of repaired chats", name)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if found != len(allowed) {
		t.Errorf("found %d files, want %d", found, len(allowed))
	}
}

// A restore repairs only the chats it brought, by the same strict choice.
func TestRestoreReplay_PrivateArtifactGroupChats(t *testing.T) {
	db := openMigratedTestDB(t)
	g := groupChats{t, db.DB}
	g.exec(`INSERT INTO workspaces(id,name,slug) VALUES('ws','Workspace','ws')`)
	g.exec(`INSERT INTO agents(id,workspace_id,name,slug) VALUES('agent','ws','Agent','agent')`)
	for _, user := range []string{"author", "colleague", "second"} {
		g.exec(`INSERT INTO users(id,email) VALUES(?,?)`, user, user+"@example.test")
		g.exec(`INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES(?,'ws',?,'MEMBER')`, "wm-"+user, user)
	}
	for _, chat := range []string{"brought", "here-before", "unclear"} {
		g.chat(chat)
		g.exec(`UPDATE chats SET private_artifact_author_user_id=? WHERE id=?`, map[bool]string{true: "", false: "author"}[chat == "unclear"], chat)
		g.addPeople(chat)
	}
	run := func(workspaces ...string) {
		t.Helper()
		scope := NewRestoreReplayScope(workspaces, []int{privateArtifactGroupChatsVersion})
		if _, tracked := scope.Inserted["chats"]; !tracked {
			t.Fatal("the restore does not keep the chats it inserts")
		}
		for _, chat := range []string{"brought", "unclear"} {
			var row int64
			if err := db.QueryRow(`SELECT rowid FROM chats WHERE id=?`, chat).Scan(&row); err != nil {
				t.Fatal(err)
			}
			scope.Inserted["chats"] = append(scope.Inserted["chats"], row)
		}
		tx, err := db.BeginTx(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback() }()
		if err := RestoreReplayFor(privateArtifactGroupChatsVersion)(t.Context(), tx, scope); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	const visible = `SELECT id,visibility FROM chats ORDER BY id`
	run("another-workspace")
	if got := g.rows(visible); got != "brought|group\nhere-before|group\nunclear|group\n" {
		t.Fatalf("another workspace was restored: %s", got)
	}
	// The database was made with the upgrade in it, which found nothing then.
	for _, imports := range []string{"import|1|1|1\n", "import|0|1|0\nimport|1|1|1\n"} {
		run("ws")
		if got := g.rows(visible); got != "brought|private\nhere-before|group\nunclear|group\n" {
			t.Fatalf("after the restore: %s", got)
		}
		if got := g.rows(`SELECT chat_id,removed_count,source FROM private_artifact_chat_repairs`); got != "brought|2|import\n" {
			t.Fatalf("record: %s", got)
		}
		if got := g.rows(repairRuns + `,repaired_count,left_closed_count`); got != "import|0|0|0\n"+imports+"upgrade|0|0|0\n" {
			t.Fatalf("summaries: %s", got)
		}
	}
	if !g.reads("brought", "author") || g.reads("brought", "colleague") {
		t.Error("the restored chat is not readable by its author only")
	}
}
