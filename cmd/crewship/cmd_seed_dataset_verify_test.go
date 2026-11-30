package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/cli"
)

func TestAcceptance_SeedDatasetReadOnly(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("SEED_NOTIFY_KIND", "")
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Method != http.MethodGet || r.ContentLength > 0 {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			w.WriteHeader(405)
			return
		}
		var data any = []any{}
		switch r.URL.Path {
		case "/api/v1/workspaces/ws/access/me":
			data = verifyObject{"membership_id": "admin-member"}
		case "/api/v1/workspaces/ws/members":
			data = []any{verifyObject{"id": "admin-member", "user_id": "bootstrap"}, verifyObject{"id": "demo-member", "user_id": "demo", "role": "OWNER", "user": verifyObject{"email": "demo@crewship.ai"}}}
		case "/api/v1/crews":
			data = []any{verifyObject{"slug": "engineering", "id": "crew"}}
		case "/api/v1/memory/export":
			data = verifyObject{"documents": []any{}}
		case "/api/v1/inbox":
			row := verifyObject{"id": "active", "workspace_id": "ws", "source_id": "s", "state": "unread", "kind": "schedule_missed", "payload": verifyObject{"schedule_id": "s"}}
			if r.URL.Query().Get("state") != "all" {
				t.Errorf("verify omitted history")
			}
			if r.URL.Query().Get("cursor") == "" {
				data = verifyObject{"rows": []any{row}, "has_more": true, "next_cursor": "next"}
			} else {
				row["id"] = "archived"
				row["state"] = "resolved"
				data = verifyObject{"rows": []any{row}}
			}
		case "/api/v1/approvals":
			data = verifyObject{"rows": []any{}}
		case "/api/v1/documents/status":
			data = verifyObject{"enabled": false, "wordcraft_native": false, "gridcraft_native": false}
		default:
			if strings.Contains(r.URL.Path, "/agents/") && strings.Contains(r.URL.Path, "/chats") {
				t.Error("bootstrap read another user's chats")
			}
			w.WriteHeader(404)
			return
		}
		if e := json.NewEncoder(w).Encode(data); e != nil {
			t.Error(e)
		}
	}))
	defer server.Close()
	var previous string
	for i := 0; i < 2; i++ {
		var out bytes.Buffer
		e := verifyFullDataset(cli.NewClient(server.URL, "x", "ws"), &out)
		if e == nil {
			t.Fatal("missing rows must fail")
		}
		text := out.String()
		for _, want := range []string{"users.demo-owner OK 1 demo", "inbox.missed_schedule OK 1 active", "inbox.history.resolved OK 1 archived", "chat.reply POLICY 0", "showcase.obchodni-nabidka PREREQ 0", "inbox.dm SKIP 0"} {
			if !strings.Contains(strings.Join(strings.Fields(text), " "), want) {
				t.Errorf("missing %q", want)
			}
		}
		if i == 1 && previous != text {
			t.Fatal("second read changed result")
		}
		previous = text
	}
	if calls == 0 {
		t.Fatal("no API reads")
	}
}
func TestSeedVerifyDataset(t *testing.T) {
	for _, status := range []string{"OK", "MISSING", "FAILED", "POLICY", "PREREQ", "SKIP"} {
		t.Run(status, func(t *testing.T) {
			v := datasetVerifier{}
			v.row("test", status, "id", "id", "private/value")
			var out bytes.Buffer
			err := v.print(&out)
			if (err != nil) != (status == "MISSING" || status == "FAILED") || strings.Contains(out.String(), "private") {
				t.Fatal(out.String(), err)
			}
		})
	}
	messages := []verifyObject{{"role": "user", "metadata": verifyObject{"ask_submission": verifyObject{"form_id": "check-form", "submission_id": "id"}}}}
	if kinds := verifyTranscriptKinds(messages); kinds["chat.ask-pending"] || kinds["chat.ask-answered"] {
		t.Fatal("submission alone is not a pending draft or answer")
	}
	messages = append(messages, verifyObject{"role": "assistant", "content": "FORM-103", "parts": []any{verifyObject{"type": "tool_call", "tool_name": "read"}}})
	kinds := verifyTranscriptKinds(messages)
	if !kinds["chat.ask-answered"] || !kinds["chat.tool"] || !kinds["chat.reply"] {
		t.Fatal(fmt.Sprint(kinds))
	}
}

func TestSeedVerifyDatasetDispatchGrant(t *testing.T) {
	const ws, actor, agent = "ws", "owner", "alex-id"
	dedicated := verifyDispatchChat(ws, agent)
	for _, tc := range []struct{ name, id, first, second string }{
		{"unrelated", "unrelated", "MISSING", "MISSING"},
		{"dedicated-tool-only", dedicated, "OK", "MISSING"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			grantsRead := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var data any
				switch r.URL.Path {
				case "/api/v1/agents":
					data = []any{verifyObject{"slug": "alex", "id": agent}}
				case "/api/v1/agents/alex-id/chats":
					data = []any{verifyObject{"id": tc.id, "agent_id": agent, "created_by_caller": true}}
				case "/api/v1/chats/" + tc.id + "/messages":
					data = verifyObject{"messages": []any{verifyObject{"role": "user", "content": "Reply with exactly this sentence and nothing else: Dispatch receipt confirmed."}, verifyObject{"role": "assistant", "parts": []any{verifyObject{"type": "tool_call", "tool_name": "search"}}}}}
				case "/api/v1/agents/alex-id/chats/" + tc.id + "/shares":
					grantsRead++
					data = verifyObject{"shares": []any{verifyObject{"id": "g", "chat_id": tc.id, "workspace_id": ws, "agent_id": agent, "issued_by_user_id": actor, "expires_at": "2099-01-01T00:00:00Z"}}}
				default:
					data = []any{}
				}
				_ = json.NewEncoder(w).Encode(data)
			}))
			defer server.Close()
			v := datasetVerifier{ws: ws, actor: actor, owner: actor}
			v.reader = cli.NewClient(server.URL, "x", "")
			v.chats()
			for _, row := range v.rows {
				if row.area == "chat.shared" && row.status != tc.first || row.area == "ops.direct-share" && row.status != tc.second {
					t.Errorf("%s %s", row.area, row.status)
				}
			}
			if (grantsRead > 0) != (tc.id == dedicated) {
				t.Fatalf("unexpected grant reads: %d", grantsRead)
			}
		})
	}
}

func TestSeedVerifyDatasetAutomationHistory(t *testing.T) {
	rule := verifyObject{"enabled": true, "event_type": "mission.status_change", "matcher": verifyObject{"mission_ids": []any{"issue"}}, "action": verifyObject{"routine_slug": "demo-dispatch-receipt"}}
	if !verifyDispatchRule(rule, "issue") || verifyDispatchRule(rule, "other") {
		t.Fatal("issue matcher scope")
	}
	rule["matcher"].(verifyObject)["crew_ids"] = []any{"edited"}
	if verifyDispatchRule(rule, "issue") {
		t.Fatal("changed rule matched")
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var data any
		switch {
		case r.URL.Path == "/api/v1/journal" && r.URL.Query().Get("cursor") == "":
			data = verifyObject{"entries": []any{verifyObject{"payload": verifyObject{"pipeline_id": "other"}}}, "next_cursor": "older"}
		case r.URL.Path == "/api/v1/journal" && r.URL.Query().Get("cursor") == "older":
			data = verifyObject{"entries": []any{verifyObject{"payload": verifyObject{"pipeline_id": "receiver", "run_id": "run"}}}}
		case r.URL.Path == "/workspace/pipeline-runs/run":
			data = verifyObject{"id": "run", "pipeline_slug": "demo-dispatch-receipt", "triggered_via": "automation", "triggered_by_id": "rule", "status": "completed", "outcome": "SUCCEEDED", "output": "true"}
		default:
			t.Error(r.URL.Path)
			w.WriteHeader(404)
			return
		}
		_ = json.NewEncoder(w).Encode(data)
	}))
	defer server.Close()
	v := datasetVerifier{reader: cli.NewClient(server.URL, "", "")}
	id, e := v.automationReceipt("/workspace", "receiver", "rule")
	if e != nil || id != "rule" {
		t.Fatal(id, e)
	}
}
