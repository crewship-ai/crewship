package chataudience

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/testutil"
)

// A predicate that compares a field which is not there answers NULL, and so
// does every NOT around it: a list then drops the row and a single read fails.
// Every audience therefore answers yes or no for rows that hold nothing, for
// every type of journal entry.
func TestAudiencesAnswerForMissingFields(t *testing.T) {
	db := testutil.MigratedDB(t)
	db.SetMaxOpenConns(1) // the copies below belong to one connection
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.Exec(query, args...); err != nil {
			t.Fatalf("%v\n%s", err, query)
		}
	}
	// Copies without constraints hide the tables, so that any column can be NULL.
	for _, table := range []string{"journal_entries", "chats", "assignments", "peer_conversations", "escalations",
		"execution_origins", "pipeline_runs", "approvals_queue", "inbox_items", "missions", "pending_runs", "pipeline_schedules"} {
		exec(`CREATE TEMP TABLE ` + table + ` AS SELECT * FROM main.` + table + ` WHERE 0`)
		exec(`CREATE INDEX temp.empty_` + table + ` ON ` + table + `(id)`)
	}
	exec(`CREATE INDEX temp.empty_journal_type ON journal_entries(entry_type)`)
	exec(`CREATE INDEX temp.empty_journal_trace ON journal_entries(trace_id)`)

	// A run called from a person's chat, and one whose row holds nothing.
	exec(`INSERT INTO chats(id,workspace_id,created_by,visibility) VALUES('private','w','author','private')`)
	exec(`INSERT INTO chats(id,workspace_id) VALUES('empty','w')`)
	exec(`INSERT INTO chats(id,workspace_id,origin,pipeline_run_id) VALUES('step','w','ROUTINE','called'),('old-step','w','ROUTINE',NULL)`)
	exec(`INSERT INTO execution_origins(id,workspace_id,chat_id) VALUES('origin','w','private'),('no-chat','w',NULL)`)
	exec(`INSERT INTO pipeline_runs(id,workspace_id,triggered_via,triggered_by_id,chat_origin_id) VALUES
		('called','w','call_pipeline','','origin'),('called-empty','w','call_pipeline',NULL,'no-chat'),('empty','w',NULL,NULL,NULL)`)

	n := 0
	id := func() string { n++; return fmt.Sprintf("row-%d", n) }
	payloads := []any{nil, "", "null", "{}", `{"kind":null,"run_id":null,"chat_id":null,"rule":null,"source":null}`,
		`{"error_message":"why","reason":"why","message":"why","question":"why"}`}
	refs := []any{nil, "{}", `{"chat_id":null,"assignment_id":null,"escalation_id":null,"approval_id":null}`, `{"chat_id":"step"}`}
	for _, entryType := range journal.AllEntryTypes {
		for _, payload := range payloads {
			for _, ref := range refs {
				for _, trace := range []any{nil, "called"} {
					exec(`INSERT INTO journal_entries(id,workspace_id,entry_type,actor_type,payload,refs,trace_id) VALUES(?,'w',?,'agent',?,?,?)`,
						id(), string(entryType), payload, ref, trace)
				}
			}
		}
	}
	for _, chat := range []any{nil, "", "private", "empty", "step", "gone"} {
		exec(`INSERT INTO assignments(id,workspace_id,chat_id) VALUES(?,'w',?)`, id(), chat)
		exec(`INSERT INTO peer_conversations(id,workspace_id,chat_id) VALUES(?,'w',?)`, id(), chat)
		for _, run := range []any{nil, "called"} {
			exec(`INSERT INTO escalations(id,workspace_id,type,chat_id,source_run_id) VALUES(?,'w','TEXT',?,?)`, id(), chat, run)
		}
	}
	for _, payload := range payloads {
		exec(`INSERT INTO approvals_queue(id,workspace_id,payload) VALUES(?,'w',?)`, id(), payload)
		for _, kind := range []string{"failed_run", "escalation"} {
			exec(`INSERT INTO inbox_items(id,workspace_id,kind,payload_json) VALUES(?,'w',?,?)`, id(), kind, payload)
		}
	}

	const viewer = "outsider"
	for name, audience := range map[string]struct {
		from, sql string
		args      []any
	}{
		"journal":               {"journal_entries", DecisionJournalReadSQL, DecisionJournalReadArgs(viewer)},
		"journal text":          {"journal_entries", JournalTextReadSQL, JournalTextReadArgs(viewer)},
		"withheld text":         {"journal_entries", JournalTextWithheldSQL, JournalTextWithheldArgs(viewer)},
		"recall":                {"journal_entries", ChatContentRecallSQL("journal_entries"), nil},
		"assignment":            {"assignments a", AssignmentReadSQL("a"), HandedWorkReadArgs(viewer)},
		"open assignment":       {"assignments a", AssignmentOpenSQL("a"), nil},
		"question":              {"peer_conversations p", PeerConversationReadSQL("p"), HandedWorkReadArgs(viewer)},
		"open question":         {"peer_conversations p", PeerConversationOpenSQL("p"), nil},
		"escalation":            {"escalations e", EscalationReadSQL, EscalationReadArgs(viewer)},
		"open escalation":       {"escalations e", EscalationOpenSQL, nil},
		"run":                   {"pipeline_runs listed", RoutineRunReadSQL("listed.id", "listed.workspace_id"), RoutineRunReadArgs(viewer)},
		"chat without a person": {"chats c", openMachineChatSQL, nil},
		"approval":              {"approvals_queue aq", RunApprovalVisibilitySQL, VerifiedRunApprovalReadArgs(viewer)},
		"question in inbox":     {"inbox_items", VerifiedTextInboxReadSQL, VerifiedTextReadArgs(viewer)},
		"failed run in inbox":   {"inbox_items", RunFailureInboxReadSQL, []any{viewer}},
	} {
		var rows, unanswered int
		var first sql.NullString
		if err := db.QueryRow(`SELECT COUNT(*), COUNT(*)-COUNT(answer), MIN(CASE WHEN answer IS NULL THEN id END)
			FROM (SELECT id, (`+audience.sql+`) AS answer FROM `+audience.from+`)`, audience.args...).Scan(&rows, &unanswered, &first); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if rows == 0 || unanswered == 0 {
			if rows == 0 {
				t.Errorf("%s: no rows", name)
			}
			continue
		}
		detail := ""
		if strings.HasPrefix(audience.from, "journal_entries") {
			if err := db.QueryRow(`SELECT entry_type||' payload '||COALESCE(payload,'NULL')||' refs '||COALESCE(refs,'NULL') FROM journal_entries WHERE id=?`, first.String).Scan(&detail); err != nil {
				t.Fatal(err)
			}
		}
		t.Errorf("%s: %d of %d rows get neither yes nor no, first %s %s", name, unanswered, rows, first.String, detail)
	}
}
