package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/crewship-ai/crewship/internal/cli"
)

func TestSeedDatasetInboxScenarios(t *testing.T) {
	for _, absent := range []bool{false, true} {
		var inputCalls atomic.Int32
		var decided atomic.Bool
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if absent {
				http.NotFound(w, r)
				return
			}
			switch r.URL.Path {
			case "/api/v1/approvals/history":
				state := "pending"
				if decided.Load() {
					state = "denied"
				}
				fmt.Fprintf(w, `{"id":"history","kind":"custom","status":%q}`, state)
				return
			case "/api/v1/approvals/history/decide":
				decided.Store(true)
				fmt.Fprint(w, `{"status":"denied"}`)
				return
			case "/api/v1/documents/status":
				fmt.Fprint(w, `{"enabled":false}`)
				return
			case "/api/v1/inbox":
				fmt.Fprintf(w, `{"rows":[{"id":"item-1","workspace_id":%q,"kind":"message","source_id":"mention_chat-1_user","target_user_id":"user","payload":{"subkind":"mention","conversation_id":"chat-1"}}]}`, covWorkspaceIDCli1)
				return
			case "/api/v1/conversations/chat-1":
				fmt.Fprint(w, `{"id":"chat-1"}`)
				return
			}
			var input struct {
				Key     string
				Version int
			}
			if json.NewDecoder(r.Body).Decode(&input) != nil || (input.Version != 1 && !(input.Key == "custom" && input.Version == 2)) {
				http.Error(w, "bad request", 400)
				return
			}
			token := "test"
			switch input.Key {
			case "provider_login", "backup_incident", "system_notice":
				token = "admin-test"
			}
			if r.Header.Get("Authorization") != "Bearer "+token {
				t.Errorf("wrong client for %s", input.Key)
			}
			status, id := "CREATED", "id-1"
			switch input.Key {
			case "run_needs_input":
				if inputCalls.Add(1) == 1 {
					w.WriteHeader(202)
					fmt.Fprint(w, `{"key":"run_needs_input","status":"PENDING","started":true}`)
					return
				}
				status = "EXISTING"
			case "custom":
				if input.Version == 2 {
					id = "history"
				} else {
					status = "EXISTING"
				}
			case "digest":
				id = "bad\nID"
			case "paused_schedule":
				status = "MISSING"
				id = ""
			}
			json.NewEncoder(w).Encode(map[string]string{"key": input.Key, "status": status, "id": id})
		}))
		var out bytes.Buffer
		rows, err := seedDatasetInboxScenarios(t.Context(), cli.NewClient(s.URL, "test", covWorkspaceIDCli1), cli.NewClient(s.URL, "admin-test", covWorkspaceIDCli1), &out)
		s.Close()
		if len(rows) != 22 || err == nil {
			t.Fatalf("got %d rows, err %v", len(rows), err)
		}
		expected, count := []string{"EXISTING custom id-1", "CREATED custom_history history", "CREATED run_needs_input id-1", "FAILED digest", "PLANNED dm", "EXISTING mention item-1", "PREREQ agent_request_result documents service not configured on this installation"}, 2
		if absent {
			expected = []string{"MISSING digest", "PLANNED dm", "FAILED agent_request_result"}
			count = 18
		}
		for _, line := range expected {
			if !strings.Contains(out.String(), line+"\n") {
				t.Fatalf("missing %q in %s", line, out.String())
			}
		}
		if strings.Contains(out.String(), "bad\nID") || !strings.HasPrefix(err.Error(), fmt.Sprint(count)+" ") {
			t.Fatalf("unexpected output %s or error %v", out.String(), err)
		}
	}
}
