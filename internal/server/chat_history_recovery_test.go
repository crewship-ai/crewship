package server

// Chat recovery (PRD 6.0, B0). The IPC history read distinguishes a failed
// read from an empty chat (O1), carries the transcript revision (O2) and the
// server-confirmed run state (O5); the WebSocket run_state provider reports the
// same facts. Runs from Claude Code, Codex and OpenCode end in the same
// transcript and journal shapes, so the run-state cases run for each.

import (
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/chatrunstate"
	"github.com/crewship-ai/crewship/internal/conversation"
	"github.com/crewship-ai/crewship/internal/testutil"
	"github.com/stretchr/testify/require"
)

type historyBody struct {
	Messages      []conversation.Message `json:"messages"`
	Revision      int64                  `json:"revision"`
	LastMessageID string                 `json:"last_message_id"`
	RunState      chatrunstate.State     `json:"run_state"`
	Code          string                 `json:"code"`
	RequestID     string                 `json:"request_id"`
}

func recoveryServer(t *testing.T) (*Server, *sql.DB, string) {
	t.Helper()
	db := testutil.MigratedDB(t).DB
	now := time.Now().UTC().Format(time.RFC3339)
	mustExec(t, db, `INSERT INTO workspaces (id,name,slug,created_at,updated_at) VALUES ('ws','Workspace','ws',?,?)`, now, now)
	mustExec(t, db, `INSERT INTO agents (id,workspace_id,name,slug,created_at,updated_at) VALUES ('agent','ws','Agent','agent',?,?)`, now, now)
	mustExec(t, db, `INSERT INTO chats (id,workspace_id,agent_id,created_at,updated_at) VALUES ('chat','ws','agent',?,?)`, now, now)
	dir := t.TempDir()
	return &Server{db: db, convStore: conversation.NewStore(dir, slog.Default()), logger: slog.Default()}, db, dir
}

func readHistory(t *testing.T, s *Server, chat string) (int, historyBody) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/chats/"+chat+"/messages", nil)
	req.SetPathValue("id", chat)
	rec := httptest.NewRecorder()
	s.handleChatMessages(rec, req)
	var body historyBody
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body), rec.Body.String())
	return rec.Code, body
}

func journalRun(t *testing.T, db *sql.DB, run, terminal, reason string) {
	t.Helper()
	mustExec(t, db, `INSERT INTO journal_entries (id,workspace_id,agent_id,trace_id,entry_type,actor_type,summary,payload)
		VALUES (?, 'ws','agent',?,'run.started','sidecar','start', json_object('chat_id','chat','trigger_type','USER'))`, "start:"+run, run)
	if terminal == "" {
		return
	}
	mustExec(t, db, `INSERT INTO journal_entries (id,workspace_id,agent_id,trace_id,entry_type,actor_type,summary,payload)
		VALUES (?, 'ws','agent',?,?,'sidecar','end', json_object('reason',?))`, "end:"+run, run, terminal, reason)
}

func TestChatHistory_MissingTranscriptIsEmptyNotError(t *testing.T) {
	s, _, _ := recoveryServer(t)
	code, body := readHistory(t, s, "chat")
	require.Equal(t, http.StatusOK, code)
	require.NotNil(t, body.Messages)
	require.Empty(t, body.Messages)
	require.EqualValues(t, 0, body.Revision)
	require.Equal(t, chatrunstate.Idle, body.RunState.Status)
}

func TestChatHistory_UnreadableTranscriptIsAnError(t *testing.T) {
	s, _, dir := recoveryServer(t)
	// A directory where the transcript file should be: open succeeds, every
	// read fails. The answer must be an error, never 200 with [].
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "conversations", "chat.jsonl"), 0o755))
	code, body := readHistory(t, s, "chat")
	require.Equal(t, http.StatusInternalServerError, code)
	require.Equal(t, HistoryUnavailableCode, body.Code)
	require.True(t, strings.HasPrefix(body.RequestID, "req_"), body.RequestID)
	require.Nil(t, body.Messages)
}

func TestChatHistory_PartialScanErrorIsAnErrorNotAPrefix(t *testing.T) {
	s, _, dir := recoveryServer(t)
	require.NoError(t, s.convStore.Append(context.Background(), "chat", conversation.Message{ID: "m1", Role: conversation.RoleUser, Content: "kept"}))
	s.convStore.Flush()
	// A line longer than the scanner accepts stops the scan part way.
	f, err := os.OpenFile(filepath.Join(dir, "conversations", "chat.jsonl"), os.O_APPEND|os.O_WRONLY, 0o600)
	require.NoError(t, err)
	_, err = f.WriteString(`{"id":"huge","content":"` + strings.Repeat("x", 17<<20) + "\"}\n")
	require.NoError(t, err)
	require.NoError(t, f.Close())

	code, body := readHistory(t, s, "chat")
	require.Equal(t, http.StatusInternalServerError, code)
	require.Nil(t, body.Messages, "a scan error must not return the prefix it read")
}

func TestChatHistory_RevisionIsMonotonic(t *testing.T) {
	s, _, _ := recoveryServer(t)
	var last int64 = -1
	for i, role := range []conversation.Role{conversation.RoleUser, conversation.RoleAssistant, conversation.RoleUser, conversation.RoleAssistant} {
		require.NoError(t, s.convStore.Append(context.Background(), "chat", conversation.Message{ID: "m" + string(rune('a'+i)), Role: role, Content: "x"}))
		code, body := readHistory(t, s, "chat")
		require.Equal(t, http.StatusOK, code)
		require.Greater(t, body.Revision, last)
		require.EqualValues(t, i+1, body.Revision)
		require.Equal(t, "m"+string(rune('a'+i)), body.LastMessageID)
		last = body.Revision
	}
}

// runtimeReplies are the persisted assistant shapes each runtime's adapter
// produces: Claude streams thinking and text, Codex text after its blocks,
// OpenCode a tool step and text. The run state must not depend on them.
var runtimeReplies = map[string][]conversation.Part{
	"claude":   {{Type: "thinking", Content: "plan"}, {Type: "text", Content: "answer"}},
	"codex":    {{Type: "text", Content: "answer"}},
	"opencode": {{Type: "tool_call", Content: "ls"}, {Type: "text", Content: "answer"}},
}

func TestChatRunState_AcrossRuntimes(t *testing.T) {
	for runtime, parts := range runtimeReplies {
		t.Run(runtime, func(t *testing.T) {
			cases := []struct {
				name        string
				terminal    string
				reason      string
				meta        any
				want        chatrunstate.Status
				wantPartial bool
			}{
				{name: "completed", terminal: "run.completed", want: chatrunstate.Completed},
				{name: "stopped", terminal: "run.cancelled", reason: "user", want: chatrunstate.Stopped, wantPartial: true},
				{name: "stopped by metadata", terminal: "run.completed", meta: map[string]any{"interrupted": true}, want: chatrunstate.Stopped, wantPartial: true},
				{name: "restart", terminal: "run.cancelled", reason: "server_restart", want: chatrunstate.Interrupted, wantPartial: true},
			}
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					s, db, _ := recoveryServer(t)
					run := runtime + "-" + strings.ReplaceAll(tc.name, " ", "-")
					journalRun(t, db, run, tc.terminal, tc.reason)
					ctx := context.Background()
					require.NoError(t, s.convStore.Append(ctx, "chat", conversation.Message{ID: "u1", Role: conversation.RoleUser, Content: "q", Timestamp: time.Now().UTC()}))
					require.NoError(t, s.convStore.Append(ctx, "chat", conversation.Message{ID: "a1", RunID: run, Role: conversation.RoleAssistant, Content: "answer", Parts: parts, Metadata: tc.meta, Timestamp: time.Now().UTC()}))

					_, body := readHistory(t, s, "chat")
					require.Equal(t, tc.want, body.RunState.Status)
					require.Equal(t, run, body.RunState.RunID)
					require.Equal(t, tc.wantPartial, body.RunState.PartialSaved)
					switch tc.want {
					case chatrunstate.Stopped:
						require.Equal(t, chatrunstate.CauseStoppedByPerson, body.RunState.InterruptCause)
						require.NotEmpty(t, body.RunState.InterruptedAt)
					case chatrunstate.Interrupted:
						require.Equal(t, chatrunstate.CauseServerRestart, body.RunState.InterruptCause)
						require.NotEmpty(t, body.RunState.InterruptedAt, "the journal entry's time")
					default:
						require.Empty(t, body.RunState.InterruptCause)
					}
					require.EqualValues(t, 2, body.RunState.Revision)
					require.Equal(t, "a1", body.RunState.LastMessageID)

					// The resume answer reports the same facts.
					frame, err := s.ChatRunState(ctx, "chat", false)
					require.NoError(t, err)
					got := frame.(chatRunStateFrame)
					require.Equal(t, "chat", got.SessionID)
					require.Equal(t, body.RunState, got.State)
				})
			}
		})
	}
}

// The O2 race: the history read happens before the reply is persisted, the
// run then completes, and only afterwards does the client resume. The resume
// answer must carry a newer revision and the completed state.
func TestChatRunState_CompletionBetweenHistoryAndResume(t *testing.T) {
	s, db, _ := recoveryServer(t)
	ctx := context.Background()
	require.NoError(t, s.convStore.Append(ctx, "chat", conversation.Message{ID: "u1", Role: conversation.RoleUser, Content: "q", Timestamp: time.Now().UTC()}))
	journalRun(t, db, "r1", "", "")

	_, before := readHistory(t, s, "chat")
	require.Equal(t, chatrunstate.Running, before.RunState.Status, "a started, non-terminal run")

	require.NoError(t, s.convStore.Append(ctx, "chat", conversation.Message{ID: "a1", RunID: "r1", Role: conversation.RoleAssistant, Content: "done", Timestamp: time.Now().UTC()}))
	mustExec(t, db, `INSERT INTO journal_entries (id,workspace_id,agent_id,trace_id,entry_type,actor_type,summary) VALUES ('end:r1','ws','agent','r1','run.completed','sidecar','end')`)

	frame, err := s.ChatRunState(ctx, "chat", false)
	require.NoError(t, err)
	after := frame.(chatRunStateFrame).State
	require.Equal(t, chatrunstate.Completed, after.Status)
	require.Greater(t, after.Revision, before.Revision)
	require.Equal(t, "a1", after.LastMessageID)
}

func TestChatRunState_RecoveryTurnIsInterruptedWithoutSavedPartial(t *testing.T) {
	s, _, _ := recoveryServer(t)
	ctx := context.Background()
	require.NoError(t, s.convStore.Append(ctx, "chat", conversation.Message{ID: "u1", Role: conversation.RoleUser, Content: "q"}))
	require.NoError(t, s.convStore.Append(ctx, "chat", conversation.Message{ID: "msg_recovery_r9", Role: conversation.RoleSystem, Content: interruptedChatMessage, Parts: []conversation.Part{{Type: "error", Content: interruptedChatMessage}}}))
	frame, err := s.ChatRunState(ctx, "chat", false)
	require.NoError(t, err)
	st := frame.(chatRunStateFrame).State
	require.Equal(t, chatrunstate.Interrupted, st.Status)
	require.Equal(t, "r9", st.RunID)
	require.False(t, st.PartialSaved)
}

func TestChatRunState_StopBeforeAnyOutput(t *testing.T) {
	s, db, _ := recoveryServer(t)
	ctx := context.Background()
	require.NoError(t, s.convStore.Append(ctx, "chat", conversation.Message{ID: "u1", Role: conversation.RoleUser, Content: "q", Timestamp: time.Now().UTC()}))
	journalRun(t, db, "r2", "run.cancelled", "")
	frame, err := s.ChatRunState(ctx, "chat", false)
	require.NoError(t, err)
	st := frame.(chatRunStateFrame).State
	require.Equal(t, chatrunstate.Stopped, st.Status)
	require.False(t, st.PartialSaved)
}

func TestChatRunState_ActiveStreamIsRunning(t *testing.T) {
	s, _, _ := recoveryServer(t)
	require.NoError(t, s.convStore.Append(context.Background(), "chat", conversation.Message{ID: "u1", Role: conversation.RoleUser, Content: "q"}))
	frame, err := s.ChatRunState(context.Background(), "chat", true)
	require.NoError(t, err)
	require.Equal(t, chatrunstate.Running, frame.(chatRunStateFrame).Status)
}

// Review of #5732, finding 3: an empty chat never searches the run journal
// without a bound. Its live run is still reported as running.
func TestChatRunState_EmptyChatSkipsUnboundedJournalSearch(t *testing.T) {
	s, db, _ := recoveryServer(t)
	journalRun(t, db, "run-old", "", "")
	frame, err := s.ChatRunState(context.Background(), "chat", true)
	require.NoError(t, err)
	st := frame.(chatRunStateFrame)
	require.Equal(t, chatrunstate.Running, st.Status)
	require.Empty(t, st.RunID, "an empty chat has no bounded search, so no run id from the journal")

	runID, out := latestChatRun(context.Background(), db, "chat", time.Time{})
	require.Empty(t, runID)
	require.False(t, out.Known)

	require.NoError(t, s.convStore.Append(context.Background(), "chat", conversation.Message{ID: "u1", Role: conversation.RoleUser, Content: "q"}))
	frame, err = s.ChatRunState(context.Background(), "chat", true)
	require.NoError(t, err)
	require.Equal(t, "run-old", frame.(chatRunStateFrame).RunID, "with a message the bounded search still finds the run")
}

// Every history read and resume looks up the chat's latest run. With a large
// journal of other chats' runs the lookup must use the chat-id index, not
// filter every run.started row with json_extract, and still find the run.
func TestChatRunState_LatestRunUsesTheChatIndex(t *testing.T) {
	t.Parallel()
	s, db, _ := recoveryServer(t)
	tx, err := db.Begin()
	require.NoError(t, err)
	stmt, err := tx.Prepare(`INSERT INTO journal_entries (id,workspace_id,agent_id,trace_id,entry_type,actor_type,summary,payload)
		VALUES (?, 'ws','agent',?,'run.started','sidecar','start', json_object('chat_id', ?, 'trigger_type','USER'))`)
	require.NoError(t, err)
	for i := 0; i < 20000; i++ {
		id := "other-" + strconv.Itoa(i)
		_, err := stmt.Exec(id, id, "chat-"+strconv.Itoa(i%500))
		require.NoError(t, err)
	}
	require.NoError(t, stmt.Close())
	require.NoError(t, tx.Commit())
	// A run.started entry whose payload is not JSON is still written: the
	// index admits only valid payloads, so the insert never evaluates
	// json_extract on it (and the lookup below skips it).
	for i, payload := range []string{`{broken`, `not json`, ``} {
		_, err := db.Exec(`INSERT INTO journal_entries (id,workspace_id,agent_id,trace_id,entry_type,actor_type,summary,payload)
			VALUES (?, 'ws','agent',?,'run.started','sidecar','start', ?)`, "malformed-"+strconv.Itoa(i), "malformed-"+strconv.Itoa(i), payload)
		require.NoError(t, err, "payload %q", payload)
	}
	journalRun(t, db, "run-mine", "run.completed", "")

	rows, err := db.Query(`EXPLAIN QUERY PLAN `+latestChatRunQuery, "chat", "2000-01-01T00:00:00.000Z")
	require.NoError(t, err)
	var plan []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		require.NoError(t, rows.Scan(&id, &parent, &notused, &detail))
		plan = append(plan, detail)
	}
	require.NoError(t, rows.Err())
	require.NoError(t, rows.Close())
	require.Contains(t, strings.Join(plan, " | "), "idx_journal_run_started_chat", "plan: %v", plan)

	ctx := context.Background()
	require.NoError(t, s.convStore.Append(ctx, "chat", conversation.Message{ID: "u1", Role: conversation.RoleUser, Content: "q", Timestamp: time.Now().UTC()}))
	frame, err := s.ChatRunState(ctx, "chat", false)
	require.NoError(t, err)
	require.Equal(t, "run-mine", frame.(chatRunStateFrame).RunID)
}
