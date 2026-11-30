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
