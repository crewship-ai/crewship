package conversation

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/logging"
	"github.com/crewship-ai/crewship/internal/testutil"
)

// versionedTurn writes question → first answer, then supersedes the answer
// the way "Answer again" does, and returns the store and the ids.
func versionedTurn(t *testing.T, s *Store, session string) (question, answer string) {
	t.Helper()
	ctx := context.Background()
	question, answer = "u_"+session, "a_"+session
	for _, m := range []Message{
		{ID: "u_old_" + session, AgentID: "agentA", Role: RoleUser, Content: "earlier question about lighthouses"},
		{ID: "a_old_" + session, AgentID: "agentA", Role: RoleAssistant, Content: "earlier answer about lighthouses"},
		{ID: question, AgentID: "agentA", Role: RoleUser, Content: "what colour is the zeppelin"},
		{ID: answer, AgentID: "agentA", Role: RoleAssistant, RunID: "run_1", Content: "the zeppelin is mauve (first version)"},
	} {
		if err := s.Append(ctx, session, m); err != nil {
			t.Fatalf("append %s: %v", m.ID, err)
		}
	}
	if _, err := s.Supersede(ctx, session, SupersedeRecord{MessageIDs: []string{answer}, Reason: SupersedeAnswerAgain, ByRunID: "run_2", ByMessageID: question}); err != nil {
		t.Fatalf("supersede: %v", err)
	}
	return question, answer
}

func ids(msgs []Message) string {
	out := make([]string, 0, len(msgs))
	for _, m := range msgs {
		out = append(out, m.ID)
	}
	return strings.Join(out, ",")
}

func TestSupersede_JSONLIsAppendOnlyAndAuthoritative(t *testing.T) {
	s := newSearchStore(t)
	ctx := context.Background()
	question, answer := versionedTurn(t, s, "sess_v")

	raw, err := os.ReadFile(filepath.Join(s.basePath, "conversations", "sess_v.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 5 {
		t.Fatalf("transcript rows = %d, want 4 messages + 1 supersede row", len(lines))
	}
	if !strings.Contains(lines[3], "first version") || !strings.Contains(lines[4], `"record":"supersede"`) || !strings.Contains(lines[4], `"session_id":"sess_v"`) {
		t.Fatalf("replaced answer must stay in place and the record must be appended:\n%s", raw)
	}

	// Every ordinary reader hides the older version and never returns the record.
	msgs, err := s.Read(ctx, "sess_v", 0, 0)
	if err != nil || ids(msgs) != "u_old_sess_v,a_old_sess_v,"+question {
		t.Fatalf("Read = %s, %v", ids(msgs), err)
	}
	msgs, err = s.ReadTranscript(ctx, "sess_v")
	if err != nil || ids(msgs) != "u_old_sess_v,a_old_sess_v,"+question {
		t.Fatalf("ReadTranscript = %s, %v", ids(msgs), err)
	}
	msgs, err = s.ReadTail(ctx, "sess_v", 2)
	if err != nil || ids(msgs) != "a_old_sess_v,"+question {
		t.Fatalf("ReadTail window must be filled with live messages: %s, %v", ids(msgs), err)
	}
	msgs, err = s.ReadShared(ctx, "sess_v", 1<<20, 100)
	if err != nil || ids(msgs) != "u_old_sess_v,a_old_sess_v,"+question {
		t.Fatalf("ReadShared = %s, %v", ids(msgs), err)
	}
	// Pagination counts only live messages.
	msgs, err = s.Read(ctx, "sess_v", 2, 5)
	if err != nil || ids(msgs) != question {
		t.Fatalf("Read page = %s, %v", ids(msgs), err)
	}

	// The versions view returns the older answer flagged, in place.
	view, err := s.ReadTranscriptView(ctx, "sess_v", true)
	if err != nil {
		t.Fatal(err)
	}
	if ids(view.Messages) != "u_old_sess_v,a_old_sess_v,"+question+","+answer {
		t.Fatalf("versions view = %s", ids(view.Messages))
	}
	old := view.Messages[3]
	if old.Superseded == nil || old.Superseded.Reason != SupersedeAnswerAgain || old.Superseded.ByRunID != "run_2" || old.Superseded.ByMessageID != question || old.Superseded.RecordID == "" {
		t.Fatalf("superseded flag = %+v", old.Superseded)
	}
	hidden, err := s.ReadTranscriptView(ctx, "sess_v", false)
	if err != nil || ids(hidden.Messages) != "u_old_sess_v,a_old_sess_v,"+question {
		t.Fatalf("default view must hide older versions (old clients): %s, %v", ids(hidden.Messages), err)
	}
	rev, err := s.Revision(ctx, "sess_v")
	if err != nil || rev != view.Revision || rev != hidden.Revision || rev != 5 {
		t.Fatalf("revision = %d / %d / %d, %v", rev, view.Revision, hidden.Revision, err)
	}
	// The recovery readers (history merge-by-id, run state) share the revision
	// and never see the control row or the older version.
	msgs, recRev, err := s.ReadTranscriptRevision(ctx, "sess_v")
	if err != nil || recRev != 5 || ids(msgs) != ids(hidden.Messages) {
		t.Fatalf("ReadTranscriptRevision = %s @%d, %v", ids(msgs), recRev, err)
	}
	tail, tailRev, err := s.TranscriptTail(ctx, "sess_v", 2)
	if err != nil || tailRev != 5 || len(tail) != 2 || tail[1].ID != question {
		t.Fatalf("TranscriptTail = %s @%d, %v", ids(tail), tailRev, err)
	}
}

func TestSupersede_MirrorAndSearchHideOlderVersion(t *testing.T) {
	s := newSearchStore(t)
	ctx := context.Background()
	_, answer := versionedTurn(t, s, "sess_m")

	var at sql.NullString
	var by string
	if err := s.db.QueryRowContext(ctx, `SELECT superseded_at, superseded_by FROM conversation_messages WHERE id = ?`, answer).Scan(&at, &by); err != nil {
		t.Fatal(err)
	}
	if !at.Valid || by != "run_2" {
		t.Fatalf("mirror mark = %v %q", at, by)
	}
	hits, err := s.Search(ctx, "agentA", "mauve", 10)
	if err != nil || len(hits) != 0 {
		t.Fatalf("FTS must not return the older version: %+v, %v", hits, err)
	}
	hits, err = s.Search(ctx, "agentA", "zeppelin", 10)
	if err != nil || len(hits) != 1 || hits[0].Role != RoleUser {
		t.Fatalf("live question must stay searchable: %+v, %v", hits, err)
	}
}

func TestSupersede_RefusesControlRowsThroughAppendAndEmptyRecords(t *testing.T) {
	s := NewStore(t.TempDir(), logging.New("error", "json", nil))
	t.Cleanup(s.Close)
	ctx := context.Background()
	if err := s.Append(ctx, "x", Message{ID: "r", Record: RecordSupersede, Supersede: &SupersedeRecord{MessageIDs: []string{"m"}}}); err == nil {
		t.Fatal("Append must not write control rows")
	}
	if _, err := s.Supersede(ctx, "x", SupersedeRecord{}); !errors.Is(err, ErrSupersedeInvalid) {
		t.Fatalf("empty supersede = %v", err)
	}
	if _, err := s.Supersede(ctx, "x", SupersedeRecord{MessageIDs: []string{""}}); !errors.Is(err, ErrSupersedeInvalid) {
		t.Fatalf("blank id supersede = %v", err)
	}
	// A projection read back from the store is never persisted.
	if err := s.Append(ctx, "x", Message{ID: "m", Role: RoleUser, Content: "hi", Superseded: &Supersession{Reason: "edit"}}); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(filepath.Join(s.basePath, "conversations", "x.jsonl"))
	if strings.Contains(string(raw), "superseded") {
		t.Fatalf("projection persisted: %s", raw)
	}
	// Works without a DB mirror (JSONL-only store).
	if _, err := s.Supersede(ctx, "x", SupersedeRecord{MessageIDs: []string{"m"}, Reason: SupersedeEdit}); err != nil {
		t.Fatal(err)
	}
	msgs, err := s.ReadTail(ctx, "x", 0)
	if err != nil || len(msgs) != 0 {
		t.Fatalf("edited message must leave the prompt window: %+v %v", msgs, err)
	}
}

func TestSupersede_RevisionOfMissingTranscript(t *testing.T) {
	s := NewStore(t.TempDir(), logging.New("error", "json", nil))
	t.Cleanup(s.Close)
	rev, err := s.Revision(context.Background(), "nothing")
	if err != nil || rev != 0 {
		t.Fatalf("revision = %d %v", rev, err)
	}
	view, err := s.ReadTranscriptView(context.Background(), "nothing", true)
	if err != nil || view.Revision != 0 || len(view.Messages) != 0 {
		t.Fatalf("view = %+v %v", view, err)
	}
}

func TestMigration_ConversationVersionsUp(t *testing.T) {
	db := testutil.MigratedDB(t).DB
	for _, q := range []string{
		`SELECT superseded_at, superseded_by FROM conversation_messages LIMIT 0`,
		`SELECT user_id, chat_id, idempotency_key, request_hash, status_code, response, created_at FROM chat_rerun_requests LIMIT 0`,
		`SELECT chat_id, run_id, summarized_messages, summary, created_at FROM chat_context_summaries LIMIT 0`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
}

func TestContextSummary_RecordReplaceAndClear(t *testing.T) {
	db := testutil.MigratedDB(t).DB
	for _, q := range []string{
		`INSERT INTO users(id,email,full_name) VALUES('u','ctx@example.test','User')`,
		`INSERT INTO workspaces(id,name,slug) VALUES('w','Workspace','w')`,
		`INSERT INTO crews(id,workspace_id,name,slug) VALUES('c','w','Crew','c')`,
		`INSERT INTO agents(id,workspace_id,crew_id,name,slug,agent_role,status,cli_adapter,tool_profile,timeout_seconds) VALUES('a','w','c','Agent','a','AGENT','IDLE','CLAUDE_CODE','CODING',1800)`,
		`INSERT INTO chats(id,workspace_id,agent_id,created_by,title) VALUES('chat','w','a','u','Chat')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	s := NewStore(t.TempDir(), logging.New("error", "json", nil), WithDB(db))
	t.Cleanup(s.Close)
	ctx := context.Background()
	if _, err := ReadContextSummary(ctx, db, "chat"); !errors.Is(err, ErrNoContextSummary) {
		t.Fatalf("empty = %v", err)
	}
	if err := s.RecordContextSummary(ctx, "chat", "run_1", 12, "first summary"); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordContextSummary(ctx, "chat", "run_2", 14, "second summary"); err != nil {
		t.Fatal(err)
	}
	got, err := ReadContextSummary(ctx, db, "chat")
	if err != nil || got.RunID != "run_2" || got.SummarizedMessages != 14 || got.Summary != "second summary" || got.CreatedAt.IsZero() || time.Since(got.CreatedAt) > time.Hour {
		t.Fatalf("summary = %+v %v", got, err)
	}
	if err := s.RecordContextSummary(ctx, "chat", "run_3", 0, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadContextSummary(ctx, db, "chat"); !errors.Is(err, ErrNoContextSummary) {
		t.Fatalf("a run without a summary must clear the old one: %v", err)
	}
}
