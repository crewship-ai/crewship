package server

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/crewship-ai/crewship/internal/conversation"
	"github.com/crewship-ai/crewship/internal/encryption"
	"github.com/crewship-ai/crewship/internal/orchestrator"
	"github.com/crewship-ai/crewship/internal/work"
	"github.com/crewship-ai/crewship/internal/ws"
)

const (
	codexLateAnswer = `{"type":"item.completed","item":{"type":"agent_message","id":"one","text":"late answer"}}` + "\n"
	codexTurnEnd    = `{"type":"turn.completed","usage":{"input_tokens":1,"output_tokens":2}}` + "\n"
)

// retainedChat is a host chat turn whose observer was lost: the question is in
// the transcript, the turn holds its chat, and the capture has the output.
type retainedChat struct {
	s      *Server
	store  *work.Store
	run    orchestrator.RunState
	req    work.HostChatRequest
	events *[]ws.ChatEvent
}

func newRetainedChat(t *testing.T, adapter, output string, code int, reason string) retainedChat {
	t.Helper()
	ctx := t.Context()
	s := newTestServerWithDeps(t)
	s.convStore = conversation.NewStore(t.TempDir(), s.logger, conversation.WithDB(s.db))
	t.Cleanup(func() { s.convStore.Close() })
	mustExec(t, s.db, `INSERT INTO workspaces(id,name,slug) VALUES('retained-ws','Recovery','retained-ws')`)
	mustExec(t, s.db, `INSERT INTO agents(id,workspace_id,name,slug,status) VALUES('retained-agent','retained-ws','Agent','retained','RUNNING')`)
	mustExec(t, s.db, `INSERT INTO chats(id,workspace_id,agent_id) VALUES('chat','retained-ws','retained-agent')`)
	events := &[]ws.ChatEvent{}
	s.broadcastSessionEvent = func(chatID string, event ws.ChatEvent) {
		require.Equal(t, "chat", chatID)
		*events = append(*events, event)
	}
	require.NoError(t, s.convStore.Append(ctx, "chat", conversation.Message{ID: "question", Role: conversation.RoleUser, Content: "question"}))
	store := work.NewStore(s.db)
	req := work.HostChatRequest{RunID: "msg_late", WorkspaceID: "retained-ws", AgentID: "retained-agent", ChatID: "chat", UserID: "user", TriggerMessageID: "question"}
	_, _, err := store.BeginHostChat(ctx, req)
	require.NoError(t, err)
	for _, phase := range []string{"request", "started"} {
		require.NoError(t, store.HostChatPhase(ctx, req.RunID, phase))
	}
	require.NoError(t, store.FinishHostChat(ctx, req.RunID, work.HostChatResult{Status: "FAILED"}))
	run := seedHostOutputEnded(t, s, req.RunID, output, code, reason)
	run.Output.Adapter, run.ChatID = adapter, "chat"
	raw, err := json.Marshal(run)
	require.NoError(t, err)
	require.NoError(t, s.state.Set(ctx, "agent_runs", run.ID, raw))
	return retainedChat{s: s, store: store, run: run, req: req, events: events}
}

// replies returns what the chat shows besides the person's question.
func (c retainedChat) replies(t *testing.T) []conversation.Message {
	t.Helper()
	messages, err := c.s.convStore.Read(t.Context(), "chat", 0, 0)
	require.NoError(t, err)
	var out []conversation.Message
	for _, m := range messages {
		if m.Role != conversation.RoleUser {
			out = append(out, m)
		}
	}
	return out
}

func (c retainedChat) nextTurn(t *testing.T) error {
	t.Helper()
	next := c.req
	next.RunID, next.TriggerMessageID = "msg_next", "next-question"
	_, _, err := c.store.BeginHostChat(t.Context(), next)
	return err
}

func (c retainedChat) messageCount(t *testing.T) (n int) {
	t.Helper()
	require.NoError(t, c.s.db.QueryRow(`SELECT message_count FROM chats WHERE id='chat'`).Scan(&n))
	return n
}

func TestRetainedChatReplyReachesTranscriptOnce(t *testing.T) {
	c := newRetainedChat(t, "CODEX_CLI", codexLateAnswer+codexTurnEnd, 0, "exited")
	require.NoError(t, c.s.flushRetainedOutput(t.Context()))

	replies := c.replies(t)
	require.Len(t, replies, 1)
	require.Equal(t, conversation.RoleAssistant, replies[0].Role)
	require.Equal(t, "late answer", replies[0].Content)
	require.Equal(t, c.run.ID, replies[0].RunID)
	require.Equal(t, []conversation.Part{{Type: "text", Content: "late answer"}}, replies[0].Parts)
	require.Len(t, *c.events, 1)
	require.Equal(t, "message_saved", (*c.events)[0].Type)
	saved := (*c.events)[0].Metadata.(map[string]any)
	require.Equal(t, replies[0].ID, saved["message_id"])
	require.Equal(t, c.run.ID, saved["run_id"])
	require.EqualValues(t, 2, saved["revision"])

	// A second restart reads the same capture from the start: nothing in the
	// run state says that it was projected.
	raw, err := json.Marshal(c.run)
	require.NoError(t, err)
	require.NoError(t, c.s.state.Set(t.Context(), "agent_runs", c.run.ID, raw))
	require.NoError(t, c.s.flushRetainedOutput(t.Context()))
	require.NoError(t, c.s.projectRetainedOutput(t.Context(), c.run))
	require.Len(t, c.replies(t), 1)
	require.Len(t, *c.events, 1)
	require.Equal(t, 2, c.messageCount(t), "the question and the reply")
	require.NoError(t, c.nextTurn(t))
}

func TestRetainedChatReplyKeepsToolCalls(t *testing.T) {
	call := `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"t1","name":"Bash","input":{"command":"ls"}}]}}` + "\n"
	result := `{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t1","content":"file.txt"}]}}` + "\n"
	end := `{"type":"result","subtype":"success","is_error":false,"num_turns":1}` + "\n"
	c := newRetainedChat(t, "CLAUDE_CODE", call+result+end, 0, "exited")
	require.NoError(t, c.s.flushRetainedOutput(t.Context()))
	replies := c.replies(t)
	require.Len(t, replies, 1)
	require.Len(t, replies[0].Parts, 2)
	require.Contains(t, replies[0].ToolSummary, "[tool: ")
	require.Contains(t, replies[0].ToolSummary, "[result: file.txt]")
}

// The server dies, or the ledger refuses, between the saved reply and the
// settlement: the repeated pass settles the turn without a second reply.
func TestRetainedChatReplySurvivesFailedSettlement(t *testing.T) {
	c := newRetainedChat(t, "CODEX_CLI", codexLateAnswer+codexTurnEnd, 0, "exited")
	mustExec(t, c.s.db, `CREATE TRIGGER refuse_settlement BEFORE UPDATE OF run_status ON work_attempts BEGIN SELECT RAISE(ABORT,'refused'); END`)
	require.Error(t, c.s.flushRetainedOutput(t.Context()))
	require.Len(t, c.replies(t), 1)
	require.Empty(t, *c.events, "the turn has not ended yet")
	require.ErrorIs(t, c.nextTurn(t), work.ErrNoWork)

	mustExec(t, c.s.db, `DROP TRIGGER refuse_settlement`)
	require.NoError(t, c.s.flushRetainedOutput(t.Context()))
	require.Len(t, c.replies(t), 1)
	require.Len(t, *c.events, 1)
	require.Equal(t, 2, c.messageCount(t), "the question and the reply")
}

func TestRetainedChatReplyFailedWriteIsRetried(t *testing.T) {
	c := newRetainedChat(t, "CODEX_CLI", codexLateAnswer+codexTurnEnd, 0, "exited")
	good := c.s.convStore
	blocked := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(blocked, nil, 0o600))
	c.s.convStore = conversation.NewStore(blocked, c.s.logger)
	require.Error(t, c.s.flushRetainedOutput(t.Context()))
	require.ErrorIs(t, c.nextTurn(t), work.ErrNoWork, "the chat stays held until its reply is saved")
	require.Empty(t, *c.events)

	c.s.convStore = good
	require.NoError(t, c.s.flushRetainedOutput(t.Context()))
	require.Len(t, c.replies(t), 1)
	require.Len(t, *c.events, 1)
	require.NoError(t, c.nextTurn(t))
}

func TestRetainedChatFailureIsExplained(t *testing.T) {
	for _, tc := range []struct {
		name, adapter, output string
		code                  int
		role                  conversation.Role
		parts                 []string
		explains              string
	}{
		{"partial reply", "CODEX_CLI", codexLateAnswer, 1, conversation.RoleAssistant, []string{"text", "error"}, "ended before it finished"},
		{"silent exit", "CODEX_CLI", "", 1, conversation.RoleSystem, []string{"error"}, "ended before it finished"},
		{"agent reported", "CLAUDE_CODE", `{"type":"result","subtype":"error_during_execution","is_error":true,"result":"synthetic failure"}` + "\n", 0, conversation.RoleSystem, []string{"error"}, "error_during_execution"},
		{"no output", "CODEX_CLI", codexTurnEnd, 0, conversation.RoleSystem, []string{"error"}, "no output"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newRetainedChat(t, tc.adapter, tc.output, tc.code, "exited")
			require.NoError(t, c.s.flushRetainedOutput(t.Context()))
			replies := c.replies(t)
			require.Len(t, replies, 1)
			require.Equal(t, tc.role, replies[0].Role)
			var types []string
			for _, p := range replies[0].Parts {
				types = append(types, p.Type)
			}
			require.Equal(t, tc.parts, types)
			explanation := replies[0].Parts[len(replies[0].Parts)-1].Content
			require.Contains(t, explanation, tc.explains)
			require.Len(t, *c.events, 1)
			require.Equal(t, "error", (*c.events)[0].Type)
			require.Equal(t, explanation, (*c.events)[0].Content)
			require.NoError(t, c.nextTurn(t))
		})
	}
}

// The observer saved what it had when it lost the run. The chat then shows the
// whole reply once, not the fragment and the reply.
func TestRetainedChatReplyReplacesSavedFragment(t *testing.T) {
	for _, tc := range []struct{ name, saved string }{{"fragment", "late"}, {"whole", "late answer"}} {
		t.Run(tc.name, func(t *testing.T) {
			c := newRetainedChat(t, "CODEX_CLI", codexLateAnswer+codexTurnEnd, 0, "exited")
			require.NoError(t, c.s.convStore.Append(t.Context(), "chat", conversation.Message{ID: "partial", RunID: c.run.ID, Role: conversation.RoleAssistant,
				Content: tc.saved, Parts: []conversation.Part{{Type: "text", Content: tc.saved}}}))
			mustExec(t, c.s.db, `UPDATE chats SET message_count=2`)
			require.NoError(t, c.s.flushRetainedOutput(t.Context()))
			replies := c.replies(t)
			require.Len(t, replies, 1)
			require.Equal(t, "late answer", replies[0].Content)
			require.Equal(t, 2, c.messageCount(t))
			require.Len(t, *c.events, 1)
		})
	}
}

// A forced end without a receipt may have left children running.
func TestRetainedChatReplyWaitsForConfirmedEnd(t *testing.T) {
	c := newRetainedChat(t, "CODEX_CLI", codexLateAnswer, 137, "execution_cancelled")
	require.ErrorIs(t, c.s.flushRetainedOutput(t.Context()), orchestrator.ErrHostCaptureUnconfirmed)
	require.Empty(t, c.replies(t))
	require.Empty(t, *c.events)
	require.ErrorIs(t, c.nextTurn(t), work.ErrNoWork)
}

// Recovery must not write a transcript for a chat that was deleted meanwhile.
func TestRetainedChatReplyLeavesDeletedChatAlone(t *testing.T) {
	c := newRetainedChat(t, "CODEX_CLI", codexLateAnswer+codexTurnEnd, 0, "exited")
	mustExec(t, c.s.db, `DELETE FROM chats WHERE id='chat'`)
	require.NoError(t, c.s.flushRetainedOutput(t.Context()))
	require.Empty(t, c.replies(t))
	require.Empty(t, *c.events)
}

// The capture redacts each line by itself. A secret that the model streamed in
// two pieces is whole only in the joined reply, as on the live path.
func TestRetainedChatReplyRedactsSplitSecrets(t *testing.T) {
	t.Setenv("ENCRYPTION_KEY", strings.Repeat("ab", 32))
	delta := func(text string) string {
		return `{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"` + text + `"}}}` + "\n"
	}
	const reply = `{"type":"result","subtype":"success","is_error":false,"num_turns":1}` + "\n"
	const failed = `{"type":"result","subtype":"error_during_execution","is_error":true,"errors":["refused zebra-lantern-42"]}` + "\n"
	for _, tc := range []struct{ name, kind, provider, value, end string }{
		{"secret", "SECRET", "NONE", "zebra-lantern-42", reply},
		{"endpoint key", "API_KEY", "OPENAI_COMPAT", `{"baseURL":"https://models.example.com/v1","apiKey":"zebra-lantern-42"}`, reply},
		{"error text", "SECRET", "NONE", "zebra-lantern-42", failed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newRetainedChat(t, "CLAUDE_CODE", delta("It is zebra-")+delta("lantern-42, and ghp_abcdefghijklmnop")+delta("qrstuvwxyz0123456789.")+tc.end, 0, "exited")
			value, err := encryption.Encrypt(tc.value)
			require.NoError(t, err)
			now := time.Now().UTC().Format(time.RFC3339)
			mustExec(t, c.s.db, `INSERT INTO users(id,email,full_name) VALUES('user','user@example.com','User')`)
			mustExec(t, c.s.db, `INSERT INTO credentials(id,workspace_id,name,encrypted_value,type,provider,created_by,created_at,updated_at) VALUES('cred','retained-ws','CUSTOM',?,?,?,'user',?,?)`, value, tc.kind, tc.provider, now, now)
			mustExec(t, c.s.db, `INSERT INTO agent_credentials(id,agent_id,credential_id,env_var_name) VALUES('grant','retained-agent','cred','CUSTOM')`)
			require.NoError(t, c.s.flushRetainedOutput(t.Context()))
			replies := c.replies(t)
			require.Len(t, replies, 1)
			raw, err := json.Marshal([]any{replies[0], *c.events})
			require.NoError(t, err)
			require.Contains(t, string(raw), "It is ")
			for _, secret := range []string{"zebra", "lantern", "ghp_", "qrstuvwxyz"} {
				require.NotContains(t, string(raw), secret)
			}
		})
	}
}
