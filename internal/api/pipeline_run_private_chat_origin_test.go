package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/crewship-ai/crewship/internal/auth/internaltoken"
	"github.com/crewship-ai/crewship/internal/pipeline"
)

// startRoutineFromPrivateChat runs a routine the way an agent does while it
// answers a person in a private chat: the internal run route with the proof of
// that chat run. It returns the fixture and the id of the routine run.
func startRoutineFromPrivateChat(t *testing.T, input, output string) (chatIssueFixture, string) {
	t.Helper()
	f := newChatIssueFixture(t)
	h := NewPipelineHandler(f.h.db, newTestLogger(), &stubRunner{output: output}, nil)
	h.runTokenSecret = "private-origin-test-secret"
	h.SetRunStore(pipeline.NewRunStore(f.h.db))
	seedVersionedPipeline(t, f.h.db, f.workspace, "private-origin", "private-origin")
	req := httptest.NewRequest(http.MethodPost, "/api/v1/internal/pipelines/run", jsonBody(map[string]any{
		"workspace_id": f.workspace, "slug": "private-origin", "invoking_crew_id": f.crew, "invoking_agent_id": f.agent,
		"source_run_id": f.run, "inputs": map[string]any{"note": input},
	}))
	req.Header.Set("X-Crewship-Run-Token", internaltoken.DeriveAgentRunToken(
		internaltoken.DeriveAgentRunKey(h.runTokenSecret, f.workspace, f.crew), f.workspace, f.agent, f.run))
	rr := httptest.NewRecorder()
	h.InternalRun(rr, req)
	var result struct {
		RunID string `json:"run_id"`
	}
	if rr.Code != http.StatusOK || json.Unmarshal(rr.Body.Bytes(), &result) != nil || result.RunID == "" {
		t.Fatalf("run routine: %d %s", rr.Code, rr.Body.String())
	}
	return f, result.RunID
}

// A routine an agent starts from a private chat is an ordinary run, and it
// records the chat it came from.
func TestRoutineRunFromPrivateChatKeepsItsChat(t *testing.T) {
	f, runID := startRoutineFromPrivateChat(t, "note", "done")
	var chat, visibility, creator string
	if err := f.h.db.QueryRow(`SELECT c.id, c.visibility, COALESCE(c.created_by,'') FROM pipeline_runs r
		JOIN execution_origins o ON o.id = r.chat_origin_id JOIN chats c ON c.id = o.chat_id WHERE r.id = ?`, runID).
		Scan(&chat, &visibility, &creator); err != nil {
		t.Fatal(err)
	}
	if chat != f.chat || visibility != "private" || creator != f.user {
		t.Fatalf("origin chat = %q visibility %q creator %q, want private chat %q of %q", chat, visibility, creator, f.chat, f.user)
	}
}
