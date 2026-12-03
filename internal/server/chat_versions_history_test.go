package server

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/crewship-ai/crewship/internal/conversation"
)

// Chat v5: an older client (no versions parameter) sees only the live
// conversation; versions=1 adds the replaced answer flagged superseded. Both
// carry the revision and the latest context report.
func TestChatMessages_VersionsAndOldClients(t *testing.T) {
	store := conversation.NewStore(t.TempDir(), slog.Default())
	ctx := t.Context()
	for _, m := range []conversation.Message{
		{ID: "q", Role: conversation.RoleUser, Content: "colour?"},
		{ID: "a1", Role: conversation.RoleAssistant, RunID: "run-1", Content: "red", Metadata: map[string]any{"context": map[string]any{"prompt_tokens": 10}}},
	} {
		require.NoError(t, store.Append(ctx, "chat", m))
	}
	_, err := store.Supersede(ctx, "chat", conversation.SupersedeRecord{MessageIDs: []string{"a1"}, Reason: conversation.SupersedeAnswerAgain, ByRunID: "run-2"})
	require.NoError(t, err)
	require.NoError(t, store.Append(ctx, "chat", conversation.Message{ID: "a2", Role: conversation.RoleAssistant, RunID: "run-2", Content: "blue", Metadata: map[string]any{"context": map[string]any{"prompt_tokens": 20}}}))
	revision, err := store.Revision(ctx, "chat")
	require.NoError(t, err)

	s := &Server{convStore: store, logger: slog.Default()}
	type history struct {
		Messages []conversation.Message `json:"messages"`
		Revision int64                  `json:"revision"`
		LastID   string                 `json:"last_message_id"`
		Context  map[string]any         `json:"context"`
	}
	get := func(query string) history {
		req := httptest.NewRequest(http.MethodGet, "/chats/chat/messages"+query, nil)
		req.SetPathValue("id", "chat")
		rec := httptest.NewRecorder()
		s.handleChatMessages(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)
		require.NotContains(t, rec.Body.String(), `"record"`, "control rows never reach a client")
		var out history
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
		return out
	}

	old := get("")
	require.Len(t, old.Messages, 2)
	require.Equal(t, []string{"q", "a2"}, []string{old.Messages[0].ID, old.Messages[1].ID})
	require.Equal(t, revision, old.Revision)
	require.Equal(t, int64(4), old.Revision, "the supersede record is a transcript row")
	require.Equal(t, "a2", old.LastID)
	require.Equal(t, float64(20), old.Context["prompt_tokens"])

	versions := get("?versions=1")
	require.Len(t, versions.Messages, 3)
	require.Equal(t, "a1", versions.Messages[1].ID)
	require.NotNil(t, versions.Messages[1].Superseded)
	require.Equal(t, "run-2", versions.Messages[1].Superseded.ByRunID)
	require.Nil(t, versions.Messages[2].Superseded)
	require.Equal(t, float64(20), versions.Context["prompt_tokens"])
	require.Equal(t, revision, versions.Revision)
	require.Equal(t, "a2", versions.LastID, "the merge anchor is the live tail")

	// The v5 thread already holds the live transcript: versions=superseded
	// carries only the replaced answer, with the same revision, anchor and
	// context report.
	replaced := get("?versions=superseded")
	require.Len(t, replaced.Messages, 1)
	require.Equal(t, "a1", replaced.Messages[0].ID)
	require.NotNil(t, replaced.Messages[0].Superseded)
	require.Equal(t, "run-2", replaced.Messages[0].Superseded.ByRunID)
	require.Equal(t, revision, replaced.Revision)
	require.Equal(t, "a2", replaced.LastID)
	require.Equal(t, float64(20), replaced.Context["prompt_tokens"])
}

// A conversation nothing replaced answers versions=superseded with an empty
// list, not with the transcript.
func TestChatMessages_SupersededOnlyEmptyWhenNothingReplaced(t *testing.T) {
	store := conversation.NewStore(t.TempDir(), slog.Default())
	for _, m := range []conversation.Message{
		{ID: "q", Role: conversation.RoleUser, Content: "hi"},
		{ID: "a", Role: conversation.RoleAssistant, RunID: "run-1", Content: "hello"},
	} {
		require.NoError(t, store.Append(t.Context(), "chat", m))
	}
	s := &Server{convStore: store, logger: slog.Default()}
	req := httptest.NewRequest(http.MethodGet, "/chats/chat/messages?versions=superseded", nil)
	req.SetPathValue("id", "chat")
	rec := httptest.NewRecorder()
	s.handleChatMessages(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)
	var out struct {
		Messages []conversation.Message `json:"messages"`
		LastID   string                 `json:"last_message_id"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
	require.NotNil(t, out.Messages)
	require.Empty(t, out.Messages)
	require.Equal(t, "a", out.LastID)
}
