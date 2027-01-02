package server

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/conversation"
	"github.com/crewship-ai/crewship/internal/testutil"
	"github.com/stretchr/testify/require"
)

func TestChatMessagesSupersedesOnlyExactlyRetriedNotRun(t *testing.T) {
	db := testutil.MigratedDB(t).DB
	now := time.Now().UTC().Format(time.RFC3339)
	mustExec(t, db, `INSERT INTO workspaces (id,name,slug,created_at,updated_at) VALUES ('ws','Workspace','ws',?,?), ('other','Other','other',?,?)`, now, now, now, now)
	mustExec(t, db, `INSERT INTO agents (id,workspace_id,name,slug,created_at,updated_at) VALUES ('agent','ws','Agent','agent',?,?)`, now, now)
	mustExec(t, db, `INSERT INTO chats (id,workspace_id,agent_id,created_at,updated_at) VALUES ('chat','ws','agent',?,?), ('other-chat','ws','agent',?,?)`, now, now, now, now)
	addRun := func(run, trigger, workspace, chat, terminal string, admitted bool) {
		mustExec(t, db, `INSERT INTO journal_entries
		    (id,workspace_id,agent_id,trace_id,entry_type,actor_type,summary,payload)
		  VALUES (?,?, 'agent',?,'run.started','sidecar','start',
		    json_object('chat_id',?,'trigger_message_id',?,'host_admitted',?,'trigger_type','USER'))`,
			"run-start:"+run, workspace, run, chat, trigger, admitted)
		mustExec(t, db, `INSERT INTO journal_entries
		    (id,workspace_id,agent_id,trace_id,entry_type,actor_type,summary)
		  VALUES (?,?, 'agent',?,?,'sidecar','end')`, "end:"+run, workspace, run, terminal)
	}
	addRun("retry", "saved", "ws", "chat", "run.completed", true)
	addRun("failed", "still-failed", "ws", "chat", "run.failed", true)
	addRun("unrelated", "later", "ws", "chat", "run.completed", true)
	addRun("other-workspace", "wrong-ws", "other", "chat", "run.completed", true)
	addRun("other-chat", "wrong-chat", "ws", "other-chat", "run.completed", true)
	addRun("untrusted", "fake", "ws", "chat", "run.completed", false)
	addRun("missing-reply", "unanswered", "ws", "chat", "run.completed", true)
	store := conversation.NewStore(t.TempDir(), slog.Default())
	messages := []conversation.Message{
		{ID: "saved", Role: conversation.RoleUser},
		{ID: "notrun-saved", Role: conversation.RoleSystem},
		{ID: "credwait-notrun-saved", Role: conversation.RoleSystem},
		{ID: "notrun-still-failed", Role: conversation.RoleSystem},
		{ID: "credwait-notrun-still-failed", Role: conversation.RoleSystem},
		{ID: "notrun-wrong-ws", Role: conversation.RoleSystem},
		{ID: "notrun-wrong-chat", Role: conversation.RoleSystem},
		{ID: "notrun-fake", Role: conversation.RoleSystem},
		{ID: "notrun-unanswered", Role: conversation.RoleSystem},
		{ID: "reply", Role: conversation.RoleAssistant, RunID: "retry"},
		{ID: "failed-reply", Role: conversation.RoleAssistant, RunID: "failed"},
		{ID: "other-reply", Role: conversation.RoleAssistant, RunID: "unrelated"},
		{ID: "bad-ws-reply", Role: conversation.RoleAssistant, RunID: "other-workspace"},
		{ID: "bad-chat-reply", Role: conversation.RoleAssistant, RunID: "other-chat"},
		{ID: "untrusted-reply", Role: conversation.RoleAssistant, RunID: "untrusted"},
	}
	for _, message := range messages {
		require.NoError(t, store.Append(t.Context(), "chat", message))
	}
	s := &Server{db: db, convStore: store, logger: slog.Default()}
	req := httptest.NewRequest(http.MethodGet, "/chats/chat/messages", nil)
	req.SetPathValue("id", "chat")
	response := httptest.NewRecorder()
	s.handleChatMessages(response, req)
	require.Equal(t, http.StatusOK, response.Code)
	var history struct {
		Messages []conversation.Message `json:"messages"`
	}
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &history))
	require.Len(t, history.Messages, len(messages)-2)
	require.Equal(t, "saved", history.Messages[0].ID)
	for i, message := range history.Messages[1:] {
		require.Equal(t, messages[i+3].ID, message.ID)
	}
	stored, err := store.ReadTranscript(t.Context(), "chat")
	require.NoError(t, err)
	require.Len(t, stored, len(messages))
	require.Equal(t, "notrun-saved", stored[1].ID)
}
