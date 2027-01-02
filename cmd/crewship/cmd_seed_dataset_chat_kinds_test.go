package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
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
			first, err := claimDatasetTurn(cli.NewClient(api.URL, "test-session", covWorkspaceIDCli1), "room", "owner", "demo-stop-chat", "test notice")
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

func TestSeedDatasetLiveChatRetryAfterClaimRefused(t *testing.T) {
	requests := 0
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if requests == 1 {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]string{"id": "receipt", "author_user_id": "owner", "conversation_id": "room", "client_id": "turn"})
	}))
	defer api.Close()
	c := cli.NewClient(api.URL, "test-session", covWorkspaceIDCli1)
	path := filepath.Join(t.TempDir(), "turn.submitted")
	for i, want := range []bool{false, true, false} {
		send, err := claimDatasetChatSubmission(c, path, "room", "owner", "turn", "notice")
		if send != want || (err != nil) != (i == 0) {
			t.Fatalf("attempt %d: send=%v err=%v", i, send, err)
		}
	}
	if requests != 2 {
		t.Fatalf("claim requests = %d", requests)
	}
}

func TestSeedDatasetLiveChatConfirmsStoredStop(t *testing.T) {
	run := datasetStopRun{ID: "run", Chat: "chat", Agent: "agent", Kind: "agent", Status: "RUNNING"}
	for _, replacement := range []bool{false, true} {
		calls := 0
		api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api/v1/runs/run" || r.Method != "GET" {
				t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			}
			row := run
			calls++
			if calls > 1 {
				row.Status = "CANCELLED"
				if replacement {
					row.ID = "later"
				}
			}
			_ = json.NewEncoder(w).Encode(row)
		}))
		err := confirmDatasetStop(context.Background(), cli.NewClient(api.URL, "test-session", covWorkspaceIDCli1), run)
		api.Close()
		if (err != nil) != replacement || calls != 2 {
			t.Fatalf("replacement=%v calls=%d err=%v", replacement, calls, err)
		}
	}
}
