package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/crewship-ai/crewship/internal/cli"
)

func TestSeedDatasetLiveChatStopClaim(t *testing.T) {
	var lock sync.Mutex
	created := false
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/conversations/room/messages" {
			t.Errorf("wrong path %s", r.URL.Path)
			w.WriteHeader(404)
			return
		}
		var body map[string]string
		if json.NewDecoder(r.Body).Decode(&body) != nil || body["client_id"] != "demo-stop-chat" {
			t.Error("wrong claim")
			return
		}
		lock.Lock()
		defer lock.Unlock()
		if !created {
			w.WriteHeader(201)
			created = true
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"id": "message", "author_user_id": "owner", "conversation_id": "room", "client_id": body["client_id"]})
	}))
	defer api.Close()
	results := make(chan bool, 2)
	for i := 0; i < 2; i++ {
		go func() {
			first, err := claimDatasetTurn(cli.NewClient(api.URL, "token", "cmwxcrixl0002a6d89fec"), "room", "owner", "demo-stop-chat", "test notice")
			if err != nil {
				t.Error(err)
			}
			results <- first
		}()
	}
	if a, b := <-results, <-results; a == b {
		t.Fatal("expected exactly one paid submitter")
	}
}

func TestSeedDatasetLiveChatToolEvidence(t *testing.T) {
	call := map[string]any{"type": "tool_call", "tool_id": "call"}
	result := map[string]any{"type": "tool_result", "metadata": map[string]any{"tool_use_id": "call"}}
	if !datasetCompletedTool([]any{call, result}) {
		t.Fatal("matching result rejected")
	}
	if datasetCompletedTool([]any{result, call}) {
		t.Fatal("accepted result from another turn")
	}
	result["metadata"] = map[string]any{"tool_use_id": "other"}
	if datasetCompletedTool([]any{call, result}) {
		t.Fatal("accepted unrelated tool result")
	}
}

func TestSeedDatasetLiveChatRejectsReplacementRun(t *testing.T) {
	r := datasetStopRun{ID: "other", Kind: "agent", Agent: "lead", Chat: "chat", Status: "CANCELLED"}
	if r.cancelled("original", "chat", "lead") {
		t.Fatal("replacement proved the original was cancelled")
	}
	r.ID = "original"
	if !r.cancelled("original", "chat", "lead") {
		t.Fatal("original cancellation rejected")
	}
	call := map[string]any{"type": "tool_call", "tool_id": "tool"}
	result := map[string]any{"type": "tool_result", "tool_id": "tool"}
	if !datasetCompletedTool([]any{call, result}) {
		t.Fatal("top-level tool result id was ignored")
	}
}
