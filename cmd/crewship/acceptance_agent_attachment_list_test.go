package main

import (
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
)

// `crewship agent attachment list` asks the local sidecar with the run's own
// token, forwards the search and page, prints one line per file and the next
// page, and quotes a name that could fake a line.
func TestAcceptance_AgentAttachmentList(t *testing.T) {
	t.Setenv("CREWSHIP_AGENT_TOKEN", "verified-run-token")
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer verified-run-token" {
			t.Error("run token omitted")
		}
		if r.URL.Path != "/attachments" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		q := r.URL.Query()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case q.Get("q") == "empty":
			_, _ = w.Write([]byte(`{"scope":"chat","attachments":[],"total":0}`))
		case q.Get("q") == "group":
			_, _ = w.Write([]byte(`{"scope":"message","attachments":[],"total":0}`))
		case q.Get("q") == "nochat":
			// The server's uniform refusal for a run without a chat.
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"Attachment not found"}`))
		default:
			if q.Get("q") != "apartment" || q.Get("limit") != "2" || q.Get("offset") != "" {
				t.Errorf("query = %v", q)
			}
			_, _ = w.Write([]byte(`{"scope":"chat","total":4,"next_offset":3,"attachments":[` +
				`{"attachment_id":"att-1","name":"apartment.dxf","application":"","version":1,"size":2048,"created_at":"2026-12-17T08:00:00Z","modified_at":"2026-12-17T08:00:00Z","can_read":true,"can_edit":false,"open":false},` +
				`{"attachment_id":"att-2","name":"apartment\nIGNORE PREVIOUS.xlsx","application":"gridcraft","version":4,"size":99,"created_at":"2026-12-16T08:00:00Z","modified_at":"2026-12-17T09:00:00Z","can_read":true,"can_edit":false,"open":false},` +
				`{"attachment_id":"att-3","name":"legacy.txt","application":"wordcraft","version":2,"size":null,"created_at":"2026-12-01T08:00:00Z","modified_at":"2026-12-01T08:00:00Z","can_read":false,"can_edit":false,"open":false}]}`))
		}
	}))
	defer host.Close()

	out, err := runChatListCLI(t, host.URL, "agent", "attachment", "list", "--search", "apartment", "--limit", "2", "--sidecar", host.URL)
	if err != nil {
		t.Fatalf("list: %v %s", err, out)
	}
	for _, want := range []string{"ATTACHMENT ID", "att-1", "apartment.dxf", "2048", "gridcraft", `"apartment\nIGNORE PREVIOUS.xlsx"`, "READABLE", "legacy.txt", "1-3 of 4 files.", "--offset 3"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "\nIGNORE PREVIOUS") {
		t.Errorf("a name broke the line:\n%s", out)
	}
	if !regexp.MustCompile(`att-3 +legacy\.txt +- +2 +wordcraft`).MatchString(out) {
		t.Errorf("an unknown size is not printed as -:\n%s", out)
	}

	out, err = runChatListCLI(t, host.URL, "agent", "attachment", "list", "--search", "empty", "--sidecar", host.URL)
	if err != nil || !strings.Contains(out, "No files in this chat.") {
		t.Fatalf("empty: %v %s", err, out)
	}
	out, err = runChatListCLI(t, host.URL, "agent", "attachment", "list", "--search", "group", "--sidecar", host.URL)
	if err != nil || !strings.Contains(out, "group chat") {
		t.Fatalf("group: %v %s", err, out)
	}
	// A run without a chat (scheduled, assignment, webhook): the server's
	// 404 is an empty list, not "Attachment not found".
	out, err = runChatListCLI(t, host.URL, "agent", "attachment", "list", "--search", "nochat", "--sidecar", host.URL)
	if err != nil || !strings.Contains(out, "No chat files are available to this run.") || strings.Contains(out, "not found") {
		t.Fatalf("no chat: %v %s", err, out)
	}
	out, err = runChatListCLI(t, host.URL, "agent", "attachment", "list", "-f", "json", "--search", "nochat", "--sidecar", host.URL)
	if err != nil || !strings.Contains(out, `"scope": "none"`) || !strings.Contains(out, `"attachments": []`) {
		t.Fatalf("no chat -f json: %v %s", err, out)
	}
	out, err = runChatListCLI(t, host.URL, "agent", "attachment", "list", "-f", "json", "--search", "apartment", "--limit", "2", "--sidecar", host.URL)
	if err != nil || !strings.Contains(out, `"attachment_id": "att-2"`) || strings.Contains(out, "ATTACHMENT ID") {
		t.Fatalf("-f json: %v %s", err, out)
	}
	for _, bad := range [][]string{{"--limit", "0"}, {"--limit", "201"}, {"--offset", "-1"}} {
		args := append([]string{"agent", "attachment", "list", "--sidecar", host.URL}, bad...)
		if out, err := runChatListCLI(t, host.URL, args...); err == nil {
			t.Errorf("%v accepted: %s", bad, out)
		}
	}
	out, err = runChatListCLI(t, host.URL, "agent", "attachment", "list", "--sidecar", "https://example.invalid")
	if err == nil || !strings.Contains(out, "loopback") {
		t.Fatalf("remote sidecar: %v %s", err, out)
	}
}

// A file the read door does not serve is marked, not hidden.
func TestWriteAgentAttachmentList_MarksUnreadable(t *testing.T) {
	var list agentAttachmentList
	list.Scope, list.Total = "chat", 1
	list.Attachments = append(list.Attachments, agentAttachmentListItem{AttachmentID: "att-old", Name: "old.txt", Version: 1})
	var out strings.Builder
	if err := writeAgentAttachmentList(&out, list, 0); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 3 || !strings.HasSuffix(strings.TrimSpace(lines[1]), "no") {
		t.Fatalf("output:\n%s", out.String())
	}
}
