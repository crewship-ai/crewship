package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/journal"
)

type chatFilesAnswer struct {
	Files []struct {
		Path     string   `json:"path"`
		RelPath  string   `json:"rel_path"`
		Actions  []string `json:"actions"`
		Versions []struct {
			Path    string   `json:"path"`
			Actions []string `json:"actions"`
		} `json:"versions"`
	} `json:"files"`
	Truncated bool `json:"truncated"`
}

// chatFilesHarness is one agent's chat whose runs left the given files
// (run id → paths inside the run), oldest run first.
type chatFilesHarness struct {
	h                *ProxyHandler
	owner            string
	ws               string
	revokeMembership atomic.Bool
}

func newChatFilesHarness(t *testing.T, runs []string, files map[string][]string) *chatFilesHarness {
	t.Helper()
	db := setupTestDB(t)
	owner := seedTestUser(t, db)
	ws := seedTestWorkspace(t, db, owner)
	crew := seedCrewRow(t, db, "crew-cf", ws, "Sales", "sales")
	agent := seedAgentRow(t, db, "agent-cf", ws, crew, "Alex", "alex", "AGENT")
	execOrFatal(t, db, `INSERT INTO chats (id, agent_id, workspace_id, created_by) VALUES ('chat-cf', ?, ?, ?), ('chat-other', ?, ?, ?)`, agent, ws, owner, agent, ws, owner)
	writer := journal.NewWriter(db, newTestLogger(), journal.WriterOptions{})
	t.Cleanup(func() { _ = writer.Close() })
	start := time.Now().UTC().Add(-time.Hour)
	at := map[string]time.Time{}
	for i, run := range runs {
		at[run] = start.Add(time.Duration(i) * time.Second)
		chat := "chat-cf"
		if strings.HasPrefix(run, "other") {
			chat = "chat-other"
		}
		if _, err := writer.EmitSync(t.Context(), journal.Entry{
			WorkspaceID: ws, CrewID: crew, AgentID: agent, Type: journal.EntryRunStarted, ActorType: journal.ActorSystem,
			Summary: "run", TraceID: run, TS: at[run], Payload: map[string]any{"chat_id": chat},
		}); err != nil {
			t.Fatal(err)
		}
	}
	out := &chatFilesHarness{owner: owner, ws: ws}
	sock := newUnixIPCServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if out.revokeMembership.Swap(false) {
			if _, err := db.Exec(`DELETE FROM crew_members WHERE id='cf-member'`); err != nil {
				t.Error(err)
			}
		}
		run := strings.TrimPrefix(r.URL.Query().Get("subdir"), "alex/runs/")
		if run == "broken-run" {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		listed := []map[string]any{}
		for _, rel := range files[run] {
			listed = append(listed, map[string]any{
				"path": crew + "/alex/runs/" + run + "/" + rel, "name": rel[strings.LastIndex(rel, "/")+1:],
				"size": 1, "is_dir": false, "mod_time": at[run].Format(time.RFC3339Nano),
			})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"files": listed})
	}))
	out.h = NewProxyHandler(db, newTestLogger(), sock)
	return out
}

func (c *chatFilesHarness) get(t *testing.T, user, query string) (*httptest.ResponseRecorder, chatFilesAnswer) {
	t.Helper()
	return c.getAs(t, user, query, "OWNER")
}

func (c *chatFilesHarness) getAs(t *testing.T, user, query, role string) (*httptest.ResponseRecorder, chatFilesAnswer) {
	t.Helper()
	req := httptest.NewRequest("GET", "/api/v1/agents/agent-cf/chats/chat-cf/files"+query, nil)
	req.SetPathValue("agentId", "agent-cf")
	req.SetPathValue("chatId", "chat-cf")
	req = withWorkspaceUser(req, user, c.ws, role)
	rr := httptest.NewRecorder()
	c.h.ListAgentChatFiles(rr, req)
	var answer chatFilesAnswer
	if rr.Code == http.StatusOK {
		if err := json.Unmarshal(rr.Body.Bytes(), &answer); err != nil {
			t.Fatal(err)
		}
	}
	return rr, answer
}

func TestListAgentChatFiles_MergesRunsIntoOneFolder(t *testing.T) {
	c := newChatFilesHarness(t, []string{"r1", "r2", "other1", "r3"}, map[string][]string{
		"r1":     {"report.md", "AGENTS.md", ".claude/settings.json"},
		"r2":     {"report.md", "data/q1.csv", "docs/AGENTS.md", "node_modules/x/index.js"},
		"other1": {"private.md"},
		"r3":     {"report.md"},
	})
	rr, got := c.get(t, c.owner, "")
	if rr.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rr.Code, rr.Body.String())
	}
	byRel := map[string]int{}
	for i, file := range got.Files {
		byRel[file.RelPath] = i
		if !slices.Equal(file.Actions, []string{"read"}) {
			t.Errorf("%s actions = %v, want read only", file.Path, file.Actions)
		}
		for _, v := range file.Versions {
			if !slices.Equal(v.Actions, []string{"read"}) {
				t.Errorf("%s actions = %v, want read only", v.Path, v.Actions)
			}
		}
	}
	if len(got.Files) != 3 || got.Truncated {
		t.Fatalf("files = %+v truncated=%v", got.Files, got.Truncated)
	}
	for _, rel := range []string{"report.md", "data/q1.csv", "docs/AGENTS.md"} {
		if _, ok := byRel[rel]; !ok {
			t.Errorf("%s is missing", rel)
		}
	}
	report := got.Files[byRel["report.md"]]
	if report.Path != "crew-cf/alex/runs/r3/report.md" || len(report.Versions) != 2 ||
		report.Versions[0].Path != "crew-cf/alex/runs/r2/report.md" || report.Versions[1].Path != "crew-cf/alex/runs/r1/report.md" {
		t.Errorf("report.md = %+v", report)
	}

	_, all := c.get(t, c.owner, "?hidden=true")
	if len(all.Files) <= len(got.Files) {
		t.Errorf("hidden=true listed %d files, want more than %d", len(all.Files), len(got.Files))
	}
}

func TestListAgentChatFiles_ReadsPastTheFirstPageOfRuns(t *testing.T) {
	var runs []string
	files := map[string][]string{}
	for i := range 230 {
		run := fmt.Sprintf("r%03d", i)
		runs = append(runs, run)
		files[run] = []string{"plan.md"}
	}
	files["r000"] = append(files["r000"], "first.md")
	c := newChatFilesHarness(t, runs, files)
	_, got := c.get(t, c.owner, "")
	if len(got.Files) != 2 || got.Files[0].RelPath != "plan.md" || len(got.Files[0].Versions) != 229 || got.Files[1].RelPath != "first.md" {
		t.Fatalf("got %d files", len(got.Files))
	}
}

func TestListAgentChatFiles_RefusesWhoCannotOpenTheChat(t *testing.T) {
	c := newChatFilesHarness(t, []string{"r1"}, map[string][]string{"r1": {"report.md"}})
	execOrFatal(t, c.h.db, `INSERT INTO users (id, email, full_name) VALUES ('u-else', 'else@x', 'Else')`)
	execOrFatal(t, c.h.db, `INSERT INTO workspace_members (id, workspace_id, user_id, role) VALUES ('m-else', ?, 'u-else', 'MEMBER')`, c.ws)
	if rr, _ := c.get(t, "u-else", ""); rr.Code != http.StatusNotFound {
		t.Errorf("status %d, want 404: %s", rr.Code, rr.Body.String())
	}
}

func TestListAgentChatFiles_FailsRatherThanLeavingAHole(t *testing.T) {
	c := newChatFilesHarness(t, []string{"broken-run", "r2"}, map[string][]string{"r2": {"b.md"}})
	if rr, _ := c.get(t, c.owner, ""); rr.Code != http.StatusBadGateway {
		t.Errorf("status %d, want 502", rr.Code)
	}
}

func TestListAgentChatFiles_RechecksCrewReachAfterListing(t *testing.T) {
	c := newChatFilesHarness(t, []string{"r1"}, map[string][]string{"r1": {"report.md"}})
	execOrFatal(t, c.h.db, `INSERT INTO crew_members (id,crew_id,user_id) VALUES ('cf-member','crew-cf',?)`, c.owner)
	if rr, got := c.getAs(t, c.owner, "", "MEMBER"); rr.Code != http.StatusOK || len(got.Files) != 1 {
		t.Fatalf("before removal: %d %s", rr.Code, rr.Body.String())
	}
	c.revokeMembership.Store(true)
	if rr, _ := c.getAs(t, c.owner, "?hidden=true", "MEMBER"); rr.Code != http.StatusForbidden || strings.Contains(rr.Body.String(), "report.md") {
		t.Fatalf("after removal: %d %s", rr.Code, rr.Body.String())
	}
}
