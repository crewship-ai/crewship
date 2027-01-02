package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/auth/internaltoken"
	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/episodic"
)

type escalationAudienceFixture struct {
	guard *InternalHandler
	jh    *JournalHandler
	qh    *QueryHandler
	ws    string
	owner string
}

// The questions were asked by an agent working on delegated work, so none has
// a verified source run: only the chat says whose they are. The closing entry
// of each names nothing but its escalation.
func seedEscalationAudience(t *testing.T) escalationAudienceFixture {
	db := setupTestDB(t)
	owner := seedTestUser(t, db)
	ws := seedTestWorkspace(t, db, owner)
	for u, role := range map[string]string{"ea-author": "MEMBER", "ea-other": "MEMBER", "ea-manager": "MANAGER"} {
		execOrFatal(t, db, `INSERT INTO users(id,email) VALUES(?,?)`, u, u+"@example.com")
		execOrFatal(t, db, `INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES(?,?,?,?)`, "m-"+u, ws, u, role)
	}
	seedCrewRow(t, db, "ea-crew", ws, "Crew", "ea-crew")
	execOrFatal(t, db, `INSERT INTO agents(id,workspace_id,crew_id,name,slug) VALUES('ea-agent',?,'ea-crew','A','ea-agent')`, ws)
	execOrFatal(t, db, `INSERT INTO chats(id,workspace_id,agent_id,created_by) VALUES('ea-person',?,'ea-agent','ea-author')`, ws)
	execOrFatal(t, db, `INSERT INTO chats(id,workspace_id,agent_id,origin) VALUES('ea-cron',?,'ea-agent','CRON')`, ws)
	for _, kind := range []string{"person", "cron"} {
		execOrFatal(t, db, `INSERT INTO escalations(id,workspace_id,crew_id,chat_id,from_agent_id,reason,type,status,created_at) VALUES(?,?,'ea-crew',?,'ea-agent',?,'TEXT','PENDING',strftime('%Y-%m-%dT%H:%M:%SZ','now'))`,
			"e-"+kind, ws, "ea-"+kind, "zebra-"+kind)
		for suffix, refs := range map[string]map[string]string{"open": {"escalation_id": "e-" + kind, "chat_id": "ea-" + kind}, "closed": {"escalation_id": "e-" + kind}} {
			raw, _ := json.Marshal(refs)
			execOrFatal(t, db, `INSERT INTO journal_entries(id,workspace_id,crew_id,agent_id,entry_type,actor_type,summary,payload,refs) VALUES(?,?,'ea-crew','ea-agent','peer.escalation','agent',?,'{}',?)`,
				"j-"+kind+"-"+suffix, ws, "zebra-"+kind+" "+suffix, string(raw))
		}
	}
	return escalationAudienceFixture{guard: NewInternalHandler(db, hybridTestMaster, newTestLogger()), jh: NewJournalHandler(db, newTestLogger(), noopEmitter{}),
		qh: NewQueryHandler(db, nil, nil, hybridTestMaster, newTestLogger()), ws: ws, owner: owner}
}

func (f escalationAudienceFixture) read(t *testing.T, user, role string, serve http.HandlerFunc, path string) string {
	t.Helper()
	req := withWorkspaceUser(httptest.NewRequest(http.MethodGet, path, nil), user, f.ws, role)
	req.SetPathValue("crewId", "ea-crew")
	rr := httptest.NewRecorder()
	serve(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("%s = %d %s", path, rr.Code, rr.Body)
	}
	return rr.Body.String()
}

func TestEscalationJournalFollowsChatAudience(t *testing.T) {
	f := seedEscalationAudience(t)
	for user, want := range map[string]bool{f.owner: true, "ea-author": true, "ea-other": false} {
		got := f.read(t, user, "MEMBER", f.jh.List, "/api/v1/journal?entry_type=peer.escalation")
		for _, state := range []string{"open", "closed"} {
			if strings.Contains(got, "zebra-person "+state) != want || !strings.Contains(got, "zebra-cron "+state) {
				t.Errorf("%s, %s entry: want person=%v in %s", user, state, want, got)
			}
		}
	}
	hits, err := episodic.HybridRecall(t.Context(), f.qh.db, stubHybridEmbedder{}, episodic.Query{WorkspaceID: f.ws, AgentID: "ea-agent", CrewID: "ea-crew", Scope: episodic.ScopeCrewShared, QueryText: "zebra", K: 20})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(hits)
	if strings.Contains(string(raw), "zebra-person") || !strings.Contains(string(raw), "zebra-cron") {
		t.Errorf("recall = %s", raw)
	}
	open, err := chataudience.JournalText{WorkspaceID: f.ws, EntryType: "peer.escalation", Refs: map[string]any{"escalation_id": "e-person"}}.IsWorkspaceWide(t.Context(), f.qh.db)
	if err != nil || open {
		t.Errorf("entry naming only its escalation is workspace-wide=%v, %v", open, err)
	}
	// With the escalation gone nothing tells whose question it was.
	execOrFatal(t, f.qh.db, `DELETE FROM escalations WHERE id='e-person'`)
	if got := f.read(t, "ea-author", "MEMBER", f.jh.List, "/api/v1/journal?entry_type=peer.escalation"); strings.Contains(got, "zebra-person closed") {
		t.Error("an entry of unknown source stayed readable")
	}
}

func TestEscalationReadersFollowChatAudience(t *testing.T) {
	f := seedEscalationAudience(t)
	for _, tc := range []struct {
		user, role    string
		standup, list bool
	}{
		{f.owner, "OWNER", true, true}, {"ea-author", "MEMBER", true, true}, {"ea-other", "MEMBER", false, false}, {"ea-manager", "MANAGER", true, true},
	} {
		for where, got := range map[string]struct {
			body string
			want bool
		}{
			"standup": {f.read(t, tc.user, tc.role, f.qh.Standup, "/"), tc.standup},
			"list":    {f.read(t, tc.user, tc.role, f.qh.ListEscalations, "/"), tc.list},
		} {
			if strings.Contains(got.body, "zebra-person") != got.want || !strings.Contains(got.body, "zebra-cron") {
				t.Errorf("%s %s: want person=%v in %s", tc.user, where, got.want, got.body)
			}
		}
		want := `"count":1`
		if tc.list {
			want = `"count":2`
		}
		if got := f.read(t, tc.user, tc.role, f.qh.PendingEscalationCount, "/"); !strings.Contains(got, want) {
			t.Errorf("%s count = %s, want %s", tc.user, got, want)
		}
	}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/internal/standup?crew_id=ea-crew", nil)
	req.RemoteAddr = "127.0.0.1:5555"
	req.Header.Set("X-Internal-Token", internaltoken.DeriveCrewToken(hybridTestMaster, f.ws, "ea-crew"))
	rr := httptest.NewRecorder()
	f.guard.requireInternal(http.HandlerFunc(f.qh.Standup)).ServeHTTP(rr, req)
	if strings.Contains(rr.Body.String(), "zebra-person") || !strings.Contains(rr.Body.String(), "zebra-cron") {
		t.Errorf("agent standup = %s", rr.Body)
	}
}

// The workspace channel reaches every member, so it says only that something
// was asked.
func TestEscalationBroadcastLeavesTheQuestionOut(t *testing.T) {
	f := seedEscalationAudience(t)
	hub := startedTestHub(t)
	f.qh.hub = hub
	workspace := hub.AddObserver("workspace:"+f.ws, "ea-other", 16)
	defer hub.RemoveObserver("workspace:"+f.ws, workspace)
	body, _ := json.Marshal(map[string]string{"from_slug": "ea-agent", "reason": "zebra-new", "crew_id": "ea-crew", "workspace_id": f.ws, "chat_id": "ea-person"})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/internal/escalations", strings.NewReader(string(body)))
	req.RemoteAddr = "127.0.0.1:5555"
	req.Header.Set("X-Internal-Token", internaltoken.DeriveCrewToken(hybridTestMaster, f.ws, "ea-crew"))
	rr := httptest.NewRecorder()
	f.guard.requireInternal(http.HandlerFunc(f.qh.CreateEscalation)).ServeHTTP(rr, req)
	if rr.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", rr.Code, rr.Body)
	}
	deadline := time.After(5 * time.Second)
	for {
		select {
		case raw := <-workspace.Frames():
			if strings.Contains(string(raw), "zebra") {
				t.Fatalf("workspace frame = %s", raw)
			}
			if strings.Contains(string(raw), "escalation.created") {
				return
			}
		case <-deadline:
			t.Fatal("no escalation.created frame")
		}
	}
}
