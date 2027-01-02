package backup_test

import (
	"database/sql"
	"testing"

	"github.com/crewship-ai/crewship/internal/backup"
	"github.com/crewship-ai/crewship/internal/runauthority"
)

func questionHolds(t *testing.T, db *sql.DB) (n int) {
	t.Helper()
	// A hold counts only where an execution origin of its chat leads to it.
	if err := db.QueryRow(`SELECT COUNT(*) FROM page_question_holds h JOIN pages p ON p.id=h.page_id AND p.workspace_id=h.workspace_id
		JOIN execution_origins o ON o.workspace_id=h.workspace_id AND o.chat_id=h.chat_id AND o.trigger_message_id=h.message_id
		JOIN chats c ON c.id=h.chat_id WHERE h.source='open_document'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// Work that came from a question about a page is still known as such after a
// restore, whether the message was kept or deleted.
func TestPageQuestionsSurviveBackupAndRestore(t *testing.T) {
	for _, deleted := range []bool{false, true} {
		source := openMigratedDB(t)
		workspace := seedExecutionOriginHistory(t, source)
		for _, q := range []string{
			`INSERT INTO pages(id,workspace_id,slug,name,owner_user_id,spec_json) VALUES('asked-page','ws_e2e_1','asked','Asked','u_admin','{}')`,
			`INSERT INTO conversation_messages(id,session_id,agent_id,role,content,ts,author_user_id) VALUES
				('historical-trigger','history-chat','a_alice','user','why?','2026-10-13T10:00:00Z','u_admin'),
				('no-work-from-it','history-chat','a_alice','user','why?','2026-10-13T10:00:00Z','u_admin')`,
			`INSERT INTO craft_agent_message_documents(message_id,workspace_id,chat_id,human_user_id,page_id,source,created_at) VALUES
				('historical-trigger','ws_e2e_1','history-chat','u_admin','asked-page','open_document','2026-10-13T10:00:00Z'),
				('no-work-from-it','ws_e2e_1','history-chat','u_admin','asked-page','open_document','2026-10-13T10:00:00Z')`,
		} {
			if _, err := source.Exec(q); err != nil {
				t.Fatal(err)
			}
		}
		if deleted {
			if _, err := source.Exec(`DELETE FROM conversation_messages WHERE id='historical-trigger'`); err != nil {
				t.Fatal(err)
			}
		}
		dump, err := backup.DumpWorkspace(t.Context(), source, workspace)
		if err != nil {
			t.Fatal(err)
		}
		if n := len(dump.Tables["page_question_holds"]); n != 1 {
			t.Fatalf("deleted %v: %d questions in the dump, want 1", deleted, n)
		}
		if _, carried := dump.Tables["craft_agent_message_documents"]; carried {
			t.Error("the message's document is in the dump")
		}
		target := openMigratedDB(t)
		if err := backup.RestoreDump(t.Context(), target, dump); err != nil {
			t.Fatal(err)
		}
		if n := questionHolds(t, target); n != 1 {
			t.Errorf("deleted %v: %d questions after the restore, want 1", deleted, n)
		}

		// A bundle made before questions were in it restores, and says nothing.
		delete(dump.Tables, "page_question_holds")
		older := openMigratedDB(t)
		if err := backup.RestoreDump(t.Context(), older, dump); err != nil {
			t.Fatal(err)
		}
		if n := questionHolds(t, older); n != 0 {
			t.Errorf("%d questions made up", n)
		}
	}
}

// In a copy of the workspace a run still names the question its recipe was
// saved from, under the copy's own ids.
func TestPageQuestionsFollowAForkedWorkspace(t *testing.T) {
	db := openMigratedDB(t)
	workspace := seedExecutionOriginHistory(t, db)
	for _, q := range []string{
		`INSERT INTO pages(id,workspace_id,slug,name,owner_user_id,spec_json) VALUES('asked-page','ws_e2e_1','asked','Asked','u_admin','{}')`,
		`INSERT INTO page_question_holds(message_id,workspace_id,chat_id,page_id,source) VALUES('historical-trigger','ws_e2e_1','history-chat','asked-page','open_document')`,
		`INSERT INTO execution_origins(id,workspace_id,root_run_id,chat_id,trigger_message_id,human_authority,created_at) VALUES('other-root','ws_e2e_1','other-run','history-chat','other-trigger','{}','2026-10-13T10:00:00Z')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if id, err := runauthority.KeepPageQuestions(t.Context(), db, "other-root", workspace, "execution-root"); err != nil || id == "other-root" {
		t.Fatalf("the run does not name the question: %q %v", id, err)
	}
	dump, err := backup.DumpWorkspace(t.Context(), db, workspace)
	if err != nil {
		t.Fatal(err)
	}
	if err := backup.RemapIDs(t.Context(), db, dump); err != nil {
		t.Fatal(err)
	}
	dump.Tables["workspaces"][0]["slug"] = "question-fork"
	if err := backup.RestoreDump(t.Context(), db, dump); err != nil {
		t.Fatal(err)
	}
	var asked int
	if err := db.QueryRow(`SELECT COUNT(*) FROM execution_origins o`+runauthority.OriginSourcesJoinSQL+`
		JOIN page_question_holds h ON h.message_id=q.trigger_message_id AND h.workspace_id=q.workspace_id AND h.chat_id=q.chat_id
		JOIN pages p ON p.id=h.page_id AND p.workspace_id=h.workspace_id
		WHERE o.workspace_id=? AND o.trigger_message_id='other-trigger'`, dump.Tables["workspaces"][0]["id"]).Scan(&asked); err != nil || asked != 1 {
		t.Fatalf("%d questions in the copy, want 1: %v", asked, err)
	}
}
