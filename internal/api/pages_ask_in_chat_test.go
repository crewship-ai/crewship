package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/chatbridge"
)

// A question about the person's own artifact needs no grant to the agent: the
// run of that message reads that one artifact and never changes it.
func TestAskInChat_RunReadsTheAskedArtifactOnly(t *testing.T) {
	g := newRunScopeRig(t)
	asked := g.create(t, g.f.a.HumanUserID, "MEMBER", "ask-own")
	g.create(t, g.f.a.HumanUserID, "MEMBER", "ask-sibling")
	pages := g.router.pages

	if _, err := pages.ResolvePageChatContext(t.Context(), g.f.a.WorkspaceID, g.f.a.HumanUserID, g.f.a.AgentID, "ask-own"); !errors.Is(err, chatbridge.ErrPageChatAccess) {
		t.Fatalf("baseline: the agent has no grant of its own, got %v", err)
	}
	page, err := pages.ResolvePageAsk(t.Context(), g.f.receipt, "ask-own")
	if err != nil || page.PageID != asked || page.Slug != "ask-own" || page.WorkspaceID != g.f.a.WorkspaceID {
		t.Fatalf("own artifact refused: %+v %v", page, err)
	}
	for i := 0; i < 2; i++ { // an exact retry is the same question
		if err := pages.RecordPageAsk(t.Context(), g.f.receipt, g.f.a.MessageID, asked); err != nil {
			t.Fatal("record", i, err)
		}
	}
	g.start(t)
	if w := g.tool("artifact_versions", "ask-own", `{}`); w.Code != 200 || !strings.Contains(w.Body.String(), "ask-own") {
		t.Fatalf("the asked artifact was not readable: %d %s", w.Code, w.Body)
	}
	sibling, missing := g.tool("artifact_versions", "ask-sibling", `{}`), g.tool("artifact_versions", "ask-nowhere", `{}`)
	if sibling.Code == 200 || sibling.Code != missing.Code || sibling.Body.String() != missing.Body.String() {
		t.Fatalf("sibling %d %s, missing %d %s", sibling.Code, sibling.Body, missing.Code, missing.Body)
	}
	if w := g.tool("artifact_publish", "ask-own", artifactProjectBody(1, "changed")); w.Code == 200 || w.Code == 201 {
		t.Fatalf("a question let the agent change the artifact: %s", w.Body)
	}
	var head int
	if err := g.f.rig.db.QueryRow(`SELECT latest_version FROM artifact_version_heads WHERE page_id=?`, asked).Scan(&head); err != nil || head != 1 {
		t.Fatalf("head %d %v, want 1", head, err)
	}
	if got := artifactRefRows(t, g.f, `SELECT subject_id FROM page_grants WHERE page_id=?`, asked); len(got) != 0 {
		t.Fatalf("a question issued a grant: %v", got)
	}
	// Turning the workspace switch off ends the access at the next read.
	mustExec(t, g.f.rig.db, `DELETE FROM feature_flag_overrides WHERE id='ref-flag-on'`)
	if w := g.tool("artifact_versions", "ask-own", `{}`); w.Code == 200 {
		t.Fatal("the run kept its access with the switch off")
	}
}

func TestAskInChat_Refusals(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*testing.T, *runScopeRig)
	}{
		{"agent access is off", func(t *testing.T, g *runScopeRig) {
			mustExec(t, g.f.rig.db, `DELETE FROM feature_flag_overrides WHERE id='ref-flag-on'`)
		}},
		{"crew not in the policy", func(t *testing.T, g *runScopeRig) {
			mustExec(t, g.f.rig.db, `DELETE FROM workspace_artifact_creation_crews WHERE workspace_id=?`, g.f.a.WorkspaceID)
		}},
		{"group chat", func(t *testing.T, g *runScopeRig) {
			mustExec(t, g.f.rig.db, `UPDATE chats SET visibility='group' WHERE id=?`, g.f.a.ChatID)
		}},
		{"someone else's chat", func(t *testing.T, g *runScopeRig) {
			mustExec(t, g.f.rig.db, `UPDATE chats SET created_by=? WHERE id=?`, g.f.rig.adminID, g.f.a.ChatID)
		}},
		{"retired agent", func(t *testing.T, g *runScopeRig) {
			mustExec(t, g.f.rig.db, `UPDATE agents SET expired_at='2026-09-23T00:00:00Z' WHERE id=?`, g.f.a.AgentID)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newRunScopeRig(t)
			id := g.create(t, g.f.a.HumanUserID, "MEMBER", "ask-own")
			tc.setup(t, g)
			if _, err := g.router.pages.ResolvePageAsk(t.Context(), g.f.receipt, "ask-own"); !errors.Is(err, chatbridge.ErrPageChatAccess) {
				t.Fatalf("resolve: %v", err)
			}
			if err := g.router.pages.RecordPageAsk(t.Context(), g.f.receipt, g.f.a.MessageID, id); !errors.Is(err, chatbridge.ErrPageChatAccess) {
				t.Fatalf("record: %v", err)
			}
			if got := artifactRefRows(t, g.f, `SELECT page_id FROM craft_agent_message_documents`); len(got) != 0 {
				t.Fatalf("a refused question was recorded: %v", got)
			}
		})
	}
}

// What an administrator reads only through the role never reaches the agent.
func TestAskInChat_RoleOnlyReachIsNotPassedOn(t *testing.T) {
	for _, role := range []string{"ADMIN", "OWNER"} {
		t.Run(role, func(t *testing.T) {
			g := newRunScopeRig(t, func(f *artifactPrincipalFixture) {
				mustExec(t, f.rig.db, `UPDATE workspace_members SET role=? WHERE user_id=? AND workspace_id=?`, role, f.a.HumanUserID, f.a.WorkspaceID)
			})
			id := g.create(t, g.f.rig.adminID, "OWNER", "ask-others")
			mustExec(t, g.f.rig.db, `UPDATE pages SET private_audience=0 WHERE id=?`, id)
			if _, err := g.router.pages.ResolvePageAsk(t.Context(), g.f.receipt, "ask-others"); !errors.Is(err, chatbridge.ErrPageChatAccess) {
				t.Fatalf("role-only reach was handed to the agent: %v", err)
			}
			if ask := askInChatAdvice(t, g, role, "ask-others"); len(ask.Agents) != 0 || ask.Reason != pageAskRoleOnly {
				t.Fatalf("advice %+v", ask)
			}
			// Their own artifact works as for anybody else.
			g.create(t, g.f.a.HumanUserID, role, "ask-own")
			if _, err := g.router.pages.ResolvePageAsk(t.Context(), g.f.receipt, "ask-own"); err != nil {
				t.Fatalf("own artifact: %v", err)
			}
		})
	}
}

func askInChatAdvice(t *testing.T, g *runScopeRig, role, slug string) pageAskWire {
	t.Helper()
	req := pagesRequest(t, http.MethodGet, "/api/v1/pages/"+slug+"/access/me", g.f.a.WorkspaceID, g.f.a.HumanUserID, role, "")
	req.SetPathValue("slug", slug)
	w := httptest.NewRecorder()
	g.router.pages.MyPageAccess(w, req)
	if w.Code != 200 {
		t.Fatalf("access/me: %d %s", w.Code, w.Body)
	}
	var doc struct {
		Ask pageAskWire `json:"ask"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &doc); err != nil || doc.Ask.Agents == nil {
		t.Fatalf("ask missing: %s %v", w.Body, err)
	}
	return doc.Ask
}

// The panel's advice agrees with what the send will do.
func TestAskInChat_AdviceMatchesTheSend(t *testing.T) {
	has := func(ask pageAskWire, agent string) bool {
		for _, a := range ask.Agents {
			if a.ID == agent {
				return true
			}
		}
		return false
	}
	g := newRunScopeRig(t)
	id := g.create(t, g.f.a.HumanUserID, "MEMBER", "ask-own")
	if ask := askInChatAdvice(t, g, "MEMBER", "ask-own"); !has(ask, g.f.a.AgentID) || ask.Reason != "" {
		t.Fatalf("switch on: %+v", ask)
	}
	mustExec(t, g.f.rig.db, `DELETE FROM feature_flag_overrides WHERE id='ref-flag-on'`)
	if ask := askInChatAdvice(t, g, "MEMBER", "ask-own"); len(ask.Agents) != 0 || ask.Reason != pageAskAccessOff {
		t.Fatalf("switch off: %+v", ask)
	}
	// The agent's own grant answers with the switch off too, as before.
	g.grant(t, id, "agent", g.f.a.AgentID, "read")
	if ask := askInChatAdvice(t, g, "MEMBER", "ask-own"); !has(ask, g.f.a.AgentID) || len(ask.Agents) != 1 {
		t.Fatalf("own grant: %+v", ask)
	}
	// A panel Page is read only with the agent's own grant.
	if ask := askInChatAdvice(t, g, "MEMBER", "ref-own"); len(ask.Agents) != 0 || ask.Reason != pageAskUnsupported {
		t.Fatalf("panel page: %+v", ask)
	}
}

// A chat an administrator reads only through the role is marked as not theirs.
func TestListChats_CallerParticipates(t *testing.T) {
	g := newRunScopeRig(t)
	db, ws, agent, human := g.f.rig.db, g.f.a.WorkspaceID, g.f.a.AgentID, g.f.a.HumanUserID
	admin := g.f.rig.adminID
	mustExec(t, db, `INSERT INTO chats(id,workspace_id,agent_id,created_by,visibility,mode,origin) VALUES
 ('cp-admins',?,?,?,'private','CHAT','UI'),('cp-group-in',?,?,?,'group','CHAT','UI'),('cp-group-out',?,?,?,'group','CHAT','UI')`,
		ws, agent, admin, ws, agent, human, ws, agent, human)
	mustExec(t, db, `INSERT INTO chat_participants(chat_id,user_id,role) VALUES('cp-group-in',?,'member')`, admin)
	for _, role := range []string{"ADMIN", "OWNER"} {
		t.Run(role, func(t *testing.T) {
			if role == "ADMIN" {
				mustExec(t, db, `UPDATE workspace_members SET role='OWNER' WHERE user_id=? AND workspace_id=?`, human, ws)
			}
			mustExec(t, db, `UPDATE workspace_members SET role=? WHERE user_id=? AND workspace_id=?`, role, admin, ws)
			req := pagesRequest(t, http.MethodGet, "/api/v1/agents/"+agent+"/chats?kind=all", ws, admin, role, "")
			req.SetPathValue("agentId", agent)
			w := httptest.NewRecorder()
			NewAgentHandler(db, newTestLogger()).ListChats(w, req)
			var rows []chatResponse
			if err := json.Unmarshal(w.Body.Bytes(), &rows); err != nil || w.Code != 200 {
				t.Fatalf("list: %d %s %v", w.Code, w.Body, err)
			}
			got := map[string]bool{}
			for _, row := range rows {
				got[row.ID] = row.CallerParticipates
			}
			for id, want := range map[string]bool{"cp-admins": true, "cp-group-in": true, "cp-group-out": false, g.f.a.ChatID: false} {
				if have, listed := got[id]; !listed || have != want {
					t.Errorf("%s: listed %v, participates %v, want %v", id, listed, have, want)
				}
			}
		})
	}
}
