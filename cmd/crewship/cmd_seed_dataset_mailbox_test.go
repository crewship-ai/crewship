package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/crewship-ai/crewship/cmd/crewship/seeddata"
	"github.com/crewship-ai/crewship/internal/api"
	"github.com/crewship-ai/crewship/internal/cli"
)

// fakeMailboxServer answers the routes the mailbox demo and its verifier use.
// Memory entries are idempotent by operation id, like the real route.
type fakeMailboxServer struct {
	mu        sync.Mutex
	scenario  int // HTTP status of the scenario route
	ops       map[string]int64
	revisions int64
	group     string
	ws        string // workspace whose suffixed team-chat addresses the members have; "" = unsuffixed
}

func (f *fakeMailboxServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case r.URL.Path == "/api/v1/demo/scenarios":
		if f.scenario != http.StatusOK {
			http.Error(w, "nope", f.scenario)
			return
		}
		status := "EXISTING"
		if f.revisions == 0 {
			status = "CREATED"
		}
		fmt.Fprintf(w, `{"key":"chat_mailbox","status":%q,"id":%q}`, status, f.group)
	case r.URL.Path == "/api/v1/agents":
		fmt.Fprint(w, `[{"id":"ag-alex","slug":"alex"},{"id":"ag-sam","slug":"sam"}]`)
	case r.URL.Path == "/api/v1/agents/ag-alex/memory/entries":
		var body struct {
			OperationID string `json:"operation_id"`
			Text        string `json:"text"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		rev, ok := f.ops[body.OperationID]
		if !ok {
			f.revisions++
			rev = f.revisions
			f.ops[body.OperationID] = rev
		}
		w.WriteHeader(http.StatusCreated)
		fmt.Fprintf(w, `{"scope":"agent","file":"AGENT.md","revision":%d,"idempotent":%t}`, rev, ok)
	case r.URL.Path == "/api/v1/memory/versions":
		if r.URL.Query().Get("path") != "agent:alex/AGENT.md" {
			http.NotFound(w, r)
			return
		}
		var entries []string
		for i := int64(1); i <= f.revisions; i++ {
			entries = append(entries, fmt.Sprintf(`{"id":"mv%d","sha256":"s%d"}`, i, i))
		}
		fmt.Fprintf(w, `{"count":%d,"entries":[%s]}`, f.revisions, strings.Join(entries, ","))
	case r.URL.Path == "/api/v1/chats/"+f.group+"/participants":
		paul, anna := "paul.team-demo@crewship.invalid", "anna.team-demo@crewship.invalid"
		if f.ws != "" {
			paul, anna = seeddata.TeamChatEmail(f.ws, "paul"), seeddata.TeamChatEmail(f.ws, "anna")
		}
		fmt.Fprintf(w, `{"participants":[{"user_id":"owner","role":"owner"},{"user_id":"paul","email":%q,"role":"member"},{"user_id":"anna","email":%q,"role":"member"}]}`, paul, anna)
	default:
		http.NotFound(w, r)
	}
}

func TestSeedDatasetMailboxIsIdempotent(t *testing.T) {
	f := &fakeMailboxServer{scenario: http.StatusOK, ops: map[string]int64{}, group: api.DemoMailboxChatID(covWorkspaceIDCli1, "ag-alex", "group")}
	srv := httptest.NewServer(f)
	defer srv.Close()
	c := cli.NewClient(srv.URL, "token", covWorkspaceIDCli1)

	rows, err := seedDatasetMailbox(t.Context(), c)
	if err != nil || len(rows) != 2 || rows[0].Step != "mailbox.chats" || rows[0].Status != "CREATED" || rows[1].Status != "CREATED" {
		t.Fatalf("first run rows=%+v err=%v", rows, err)
	}
	rows, err = seedDatasetMailbox(t.Context(), c)
	if err != nil || rows[0].Status != "EXISTING" || rows[1].Status != "EXISTING" || rows[1].ID != "agent:alex/AGENT.md" {
		t.Fatalf("second run rows=%+v err=%v", rows, err)
	}
	if f.revisions != int64(len(datasetMailboxMemoryEntries)) {
		t.Fatalf("a repeated seed wrote %d revisions", f.revisions)
	}
}

func TestSeedDatasetMailboxWithoutScenarioRoute(t *testing.T) {
	f := &fakeMailboxServer{scenario: http.StatusNotFound, ops: map[string]int64{}}
	srv := httptest.NewServer(f)
	defer srv.Close()
	rows, err := seedDatasetMailbox(t.Context(), cli.NewClient(srv.URL, "token", covWorkspaceIDCli1))
	if err != nil || rows[0].Status != "PREREQ" || rows[1].Status != "CREATED" {
		t.Fatalf("rows=%+v err=%v", rows, err)
	}
}

func TestDatasetVerifierMailbox(t *testing.T) {
	f := &fakeMailboxServer{scenario: http.StatusOK, ops: map[string]int64{}, group: api.DemoMailboxChatID(covWorkspaceIDCli1, "ag-alex", "group"), ws: covWorkspaceIDCli1}
	srv := httptest.NewServer(f)
	defer srv.Close()
	c := cli.NewClient(srv.URL, "token", covWorkspaceIDCli1)
	status := func(v *datasetVerifier, area string) string {
		for _, r := range v.rows {
			if r.area == area {
				return r.status
			}
		}
		return ""
	}

	v := &datasetVerifier{reader: c, ws: covWorkspaceIDCli1, actor: "owner", owner: "owner"}
	v.mailbox()
	if status(v, "memory.revision-history") != "MISSING" || status(v, "mailbox.group-chat") != "OK" {
		t.Fatalf("before the memory history: %+v", v.rows)
	}

	if _, err := seedDatasetMailbox(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	v = &datasetVerifier{reader: c, ws: covWorkspaceIDCli1, actor: "owner", owner: "owner"}
	v.mailbox()
	if status(v, "memory.revision-history") != "OK" || status(v, "mailbox.group-chat") != "OK" || status(v, "mailbox.direct-chats") != "POLICY" {
		t.Fatalf("after the seed: %+v", v.rows)
	}

	other := &datasetVerifier{reader: c, ws: covWorkspaceIDCli1, actor: "someone", owner: "owner"}
	other.mailbox()
	if status(other, "mailbox.group-chat") != "POLICY" {
		t.Fatalf("a non-owner verifier: %+v", other.rows)
	}
}

// The group members are the team-chat people of this workspace, whose
// addresses carry the workspace's suffix (seeddata.TeamChatPeopleIn): people
// under the bare catalogue addresses are not them.
func TestDatasetVerifierMailboxMatchesTheWorkspacePeople(t *testing.T) {
	group := api.DemoMailboxChatID(covWorkspaceIDCli1, "ag-alex", "group")
	for _, tc := range []struct {
		ws, want string
	}{{covWorkspaceIDCli1, "OK"}, {"", "MISSING"}, {"another-workspace", "MISSING"}} {
		f := &fakeMailboxServer{scenario: http.StatusOK, ops: map[string]int64{}, group: group, ws: tc.ws}
		srv := httptest.NewServer(f)
		v := &datasetVerifier{reader: cli.NewClient(srv.URL, "token", covWorkspaceIDCli1), ws: covWorkspaceIDCli1, actor: "owner", owner: "owner"}
		v.mailbox()
		srv.Close()
		got := ""
		for _, r := range v.rows {
			if r.area == "mailbox.group-chat" {
				got = r.status
			}
		}
		if got != tc.want {
			t.Fatalf("members from workspace %q: group-chat %q, want %q (%+v)", tc.ws, got, tc.want, v.rows)
		}
	}
}
