package api

import (
	"encoding/json"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/crewship-ai/crewship/internal/conversation"
)

func TestBackupBringsBackADeletedChat(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("CREWSHIP_DATA_DIR", root)
	auth, db, _ := covAuthHandler(t, false)
	created := func(handler http.HandlerFunc, req *http.Request, dst any) {
		t.Helper()
		rr := httptest.NewRecorder()
		handler(rr, req)
		require.Equal(t, http.StatusCreated, rr.Code, req.URL.Path)
		if dst != nil {
			require.NoError(t, json.Unmarshal(rr.Body.Bytes(), dst))
		}
	}
	var account struct {
		User      string `json:"user_id"`
		Workspace string `json:"workspace_id"`
	}
	created(auth.Bootstrap, httptest.NewRequest("POST", "/api/v1/bootstrap", jsonBody(map[string]string{
		"setup_token": armBootstrapForTest(t, auth),
		"email":       "owner@example.test", "full_name": "Restore Owner", "password": generateCUID() + "Aa3!",
	})), &account)
	owner, ws := account.User, account.Workspace
	require.NotEmpty(t, owner)
	require.NotEmpty(t, ws)
	crew := seedCrewRow(t, db, generateCUID(), ws, "Fixture", "fixture")
	agent := seedAgentRow(t, db, generateCUID(), ws, crew, "Reader", "reader", "AGENT")
	chat := generateCUID()
	post := func(path string, body map[string]string) *http.Request {
		return withWorkspaceUser(httptest.NewRequest("POST", path, jsonBody(body)), owner, ws, "OWNER")
	}
	req := post("/api/v1/agents/"+agent+"/chats", map[string]string{"session_id": chat, "origin": "CLI"})
	req.SetPathValue("agentId", agent)
	log := newTestLogger()
	created(NewAgentHandler(db, log).CreateChat, req, nil)

	output := filepath.Join(root, "output")
	store := conversation.NewStore(output, log, conversation.WithDB(db))
	defer store.Close()
	for _, msg := range []conversation.Message{
		{ID: generateCUID(), AgentID: agent, Role: conversation.RoleUser, AuthorUserID: owner, Content: "question"},
		{ID: generateCUID(), AgentID: agent, Role: conversation.RoleAssistant, Content: "answer"},
	} {
		require.NoError(t, store.Append(t.Context(), chat, msg))
	}
	mustExec(t, db, "UPDATE chats SET message_count=2 WHERE id=?", chat)

	h := NewBackupHandler(db, log, &covBak2Ops{}, "test")
	h.SetAttachmentRoot(output)
	h.SetTranscriptLock(store.LockTranscripts)
	pass := generateCUID()
	var bundle createResponse
	created(h.Create, post("/api/v1/admin/backups", map[string]string{"scope": "workspace", "passphrase": pass}), &bundle)
	require.True(t, bundle.Encrypted)
	require.NotEmpty(t, bundle.Path)
	// Somebody deletes the chat, its transcript with it.
	mustExec(t, db, "DELETE FROM chats WHERE id=?", chat)
	require.NoError(t, store.SyncSession(t.Context(), chat))
	deleteTranscript(t, output, chat)
	gone, err := store.Read(t.Context(), chat, 0, 0)
	require.NoError(t, err)
	require.Empty(t, gone)

	rr := postRestoreConfirmed(t, h, owner, ws, map[string]any{
		"path": bundle.Path, "passphrase": pass, "allow_plaintext_legacy": false,
	})
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var res backupRestoreResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &res))
	require.NotEmpty(t, res.ReportID)

	// A server that starts afterwards reads the same chat.
	again := conversation.NewStore(output, log, conversation.WithDB(db))
	defer again.Close()
	var back string
	require.NoError(t, db.QueryRowContext(t.Context(), "SELECT id FROM chats WHERE workspace_id=? AND created_by=?", ws, owner).Scan(&back))
	require.Equal(t, chat, back)
	messages, err := again.Read(t.Context(), back, 0, 0)
	require.NoError(t, err)
	require.Len(t, messages, 2)
	require.Equal(t, conversation.RoleUser, messages[0].Role)
	require.Equal(t, owner, messages[0].AuthorUserID)
	require.Equal(t, "question", messages[0].Content)
	require.Equal(t, conversation.RoleAssistant, messages[1].Role)
	require.Equal(t, "answer", messages[1].Content)
	require.Equal(t, "ok", res.Result, "insert mismatches: %d", len(res.RowsInsertedShortfalls))
}

func deleteTranscript(t *testing.T, root, chat string) {
	t.Helper()
	removed := 0
	require.NoError(t, filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err == nil && !entry.IsDir() && strings.Contains(path, chat) {
			removed++
			return os.Remove(path)
		}
		return err
	}))
	require.NotZero(t, removed, "the chat has no transcript file")
}
