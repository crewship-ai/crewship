package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/crewship-ai/crewship/internal/cli"
)

func TestSeedDatasetInboxScenarios(t *testing.T) {
	t.Parallel()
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
		rows, err := seedDatasetInboxScenarios(t.Context(), cli.NewClient(s.URL, "test", covWorkspaceIDCli1), cli.NewClient(s.URL, "admin-test", covWorkspaceIDCli1), &out, datasetInboxSources{ConversationID: "chat-1", RecipientID: "user"})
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

func TestSeedDatasetInboxProjectionsRequireExactSources(t *testing.T) {
	for _, tc := range []struct{ name, conversation, page, submission, wantMention, wantDoc string }{
		{"unrelated history", "old-chat", "old-page", "turn", "MISSING", "MISSING"},
		{"different submission", "room", "page", "old-turn", "EXISTING", "MISSING"},
		{"matching sources", "room", "page", "turn", "EXISTING", "EXISTING"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/documents/status":
					fmt.Fprint(w, `{"enabled":true}`)
				case "/api/v1/chats/chat/document-results":
					fmt.Fprintf(w, `{"results":[{"page_id":"page","submission_id":%q,"agent_id":"agent","on_behalf_of_user_id":"user","run_id":"run","revision":0,"type":"document"}]}`, tc.submission)
				case "/api/v1/inbox":
					fmt.Fprintf(w, `{"rows":[{"id":"mention","workspace_id":%q,"kind":"message","source_id":%q,"target_user_id":"user","payload":{"subkind":"mention","conversation_id":%q}},{"id":"result","workspace_id":%q,"kind":"message","source_id":%q,"target_user_id":"user","payload":{"subkind":"agent_request_result","page_id":%q}}]}`, covWorkspaceIDCli1, "mention_"+tc.conversation+"_user", tc.conversation, covWorkspaceIDCli1, "document-result:"+tc.page, tc.page)
				case "/api/v1/pages/@page":
					fmt.Fprint(w, `{"id":"page","has_document":true}`)
				case "/api/v1/conversations/room":
					fmt.Fprint(w, `{"id":"room"}`)
				default:
					t.Errorf("opened unrelated resource %s", r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			got := seedDatasetInboxProjections(cli.NewClient(srv.URL, "test", covWorkspaceIDCli1), datasetInboxSources{ConversationID: "room", RecipientID: "user", DocumentChatID: "chat", DocumentPageID: "page", SubmissionID: "turn", AgentID: "agent"})
			if got[0].Status != tc.wantMention || got[1].Status != tc.wantDoc {
				t.Fatalf("projections %+v", got)
			}
		})
	}
}

func TestSeedDatasetAttestedRoute(t *testing.T) {
	for _, tc := range []struct {
		name                           string
		attested, partial, realMention bool
		expected, mention              string
	}{
		{"unattested", false, false, true, "MISSING", "MISSING"},
		{"attested", true, false, true, "PREREQ", "PREREQ"},
		{"wrong source", true, false, false, "PREREQ", "MISSING"},
		{"partial route", true, true, true, "MISSING", "MISSING"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/demo/scenarios":
					var in struct{ Key string }
					_ = json.NewDecoder(r.Body).Decode(&in)
					if tc.partial && in.Key == "digest" {
						w.WriteHeader(403)
						return
					}
					http.NotFound(w, r)
				case "/api/v1/documents/status":
					fmt.Fprint(w, `{"enabled":false}`)
				case "/api/v1/inbox":
					fmt.Fprint(w, `{"rows":[]}`)
				case "/api/v1/workspaces/" + covWorkspaceIDCli1 + "/members":
					fmt.Fprint(w, `[{"user_id":"owner","role":"OWNER","email":"owner@example.com"}]`)
				case "/api/v1/conversations/room/messages":
					author := "member"
					if !tc.realMention {
						author = "owner"
					}
					fmt.Fprintf(w, `{"messages":[{"id":"m","client_id":"team-chat-demo-mention-owner","author_user_id":%q,"conversation_id":"room","content":"@owner@example.com hello"}]}`, author)
				default:
					t.Errorf("unexpected path %s", r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer api.Close()
			c := cli.NewClient(api.URL, "token", covWorkspaceIDCli1)
			rows, err := seedDatasetInboxScenarios(t.Context(), c, c, &bytes.Buffer{}, datasetInboxSources{ScenariosEnabled: tc.attested, ConversationID: "room", RecipientID: "owner", MentionAuthorID: "member"})
			if rows[0].Status != tc.expected || rows[len(datasetInboxScenarioKeys)].Status != tc.mention || (err == nil) != (tc.name == "attested") {
				t.Fatalf("rows=%+v err=%v", rows, err)
			}
		})
	}
}

func TestSeedDatasetAcceptedScenarioThenNotFound(t *testing.T) {
	for _, board := range []bool{false, true} {
		t.Run(fmt.Sprintf("board=%t", board), func(t *testing.T) {
			t.Parallel()
			calls := 0
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				if calls == 1 {
					w.Header().Set("Retry-After", "1")
					w.WriteHeader(http.StatusAccepted)
					fmt.Fprint(w, `{"key":"issue_task_review","status":"PENDING","started":false}`)
				} else {
					http.NotFound(w, r)
				}
			}))
			defer api.Close()
			c := cli.NewClient(api.URL, "test", covWorkspaceIDCli1)
			if board {
				_, err := boardReviewScenario(t.Context(), c)
				if err == nil || errors.Is(err, errBoardScenarioUnavailable) {
					t.Fatalf("unexpected board error %v", err)
				}
			} else if row := seedDatasetInboxScenario(t.Context(), c, "issue_task_review"); row.Status != "FAILED" {
				t.Fatalf("unexpected result %+v", row)
			}
		})
	}
}

func TestSeedDatasetMentionCardWithUnavailableTarget(t *testing.T) {
	for _, code := range []int{200, 404} {
		api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v1/documents/status":
				fmt.Fprint(w, `{"enabled":false}`)
			case "/api/v1/inbox":
				fmt.Fprintf(w, `{"rows":[{"id":"card","kind":"message","workspace_id":%q,"target_user_id":"owner","source_id":"mention_room_owner","payload":{"subkind":"mention","conversation_id":"room"}}]}`, covWorkspaceIDCli1)
			case "/api/v1/conversations/room":
				w.WriteHeader(code)
				fmt.Fprint(w, "invalid")
			default:
				t.Errorf("unexpected path %s", r.URL.Path)
			}
		}))
		rows := seedDatasetInboxProjections(cli.NewClient(api.URL, "test", covWorkspaceIDCli1), datasetInboxSources{ConversationID: "room", RecipientID: "owner"})
		api.Close()
		if rows[0].Status != "FAILED" {
			t.Fatalf("HTTP %d rows=%+v", code, rows)
		}
	}
}
