package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"
)

// Both skill listings look up the agent's delivered credentials. Doing that
// while the listing's own rows are open takes a second pooled connection per
// request, so a pool's worth of concurrent requests waits on itself and stalls
// every other user of the database. With a single connection the same mistake
// fails every time instead of only under load.
func TestSkillListings_HoldOneConnectionAtATime(t *testing.T) {
	db := setupTestDB(t)
	agents := NewAgentHandler(db, newTestLogger())
	skills := NewSkillHandler(db, newTestLogger())
	userID := seedTestUser(t, db)
	wsID := seedTestWorkspace(t, db, userID)
	crewID := seedCrewRow(t, db, "pool-crew", wsID, "Pool", "pool")
	agentIDs := []string{"pool-agent-1", "pool-agent-2"}
	seedSkillForTest(t, db, "pool-skill", "pool-skill", "CODING")
	seedSkillForTest(t, db, "pool-plain", "pool-plain", "CODING")
	execOrFatal(t, db, `UPDATE skills SET credential_requirements = '["GH_TOKEN"]' WHERE id = 'pool-skill'`)
	for _, id := range agentIDs {
		seedAgentRow(t, db, id, wsID, crewID, id, id, "AGENT")
		for _, skill := range []string{"pool-skill", "pool-plain"} {
			execOrFatal(t, db, `INSERT INTO agent_skills (id, agent_id, skill_id, enabled, created_at)
				VALUES (?, ?, ?, 1, datetime('now'))`, id+skill, id, skill)
		}
	}
	db.SetMaxOpenConns(1)

	get := func(t *testing.T, path, agentID string, serve http.HandlerFunc, out any) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		req := httptest.NewRequest(http.MethodGet, path, nil).WithContext(ctx)
		req.SetPathValue("agentId", agentID)
		rr := httptest.NewRecorder()
		serve(rr, withWorkspaceUser(req, userID, wsID, "OWNER"))
		if ctx.Err() != nil {
			t.Fatal("the listing waited for a second connection while holding the first")
		}
		if rr.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", rr.Code, rr.Body.String())
		}
		if err := json.Unmarshal(rr.Body.Bytes(), out); err != nil {
			t.Fatalf("decode: %v", err)
		}
	}
	want := func(skillID string) []string {
		if skillID == "pool-skill" {
			return []string{"GH_TOKEN"}
		}
		return []string{}
	}

	t.Run("agent skills", func(t *testing.T) {
		var got []agentSkillResponse
		get(t, "/api/v1/agents/pool-agent-1/skills", "pool-agent-1", agents.ListSkills, &got)
		if len(got) != 2 {
			t.Fatalf("got %d skills, want 2", len(got))
		}
		for _, s := range got {
			if !slices.Equal(s.MissingCredentials, want(s.SkillID)) {
				t.Errorf("%s missing = %v, want %v", s.SkillID, s.MissingCredentials, want(s.SkillID))
			}
		}
	})

	t.Run("skill catalog", func(t *testing.T) {
		var got []skillResponse
		get(t, "/api/v1/skills", "", skills.List, &got)
		seen := 0
		for _, s := range got {
			if s.ID != "pool-skill" && s.ID != "pool-plain" {
				continue
			}
			seen++
			var ids []string
			for _, ag := range s.InstalledOn {
				ids = append(ids, ag.AgentID)
				if !slices.Equal(ag.MissingCredentials, want(s.ID)) {
					t.Errorf("%s on %s missing = %v, want %v", s.ID, ag.AgentID, ag.MissingCredentials, want(s.ID))
				}
			}
			if !slices.Equal(ids, agentIDs) {
				t.Errorf("%s installed on %v, want %v", s.ID, ids, agentIDs)
			}
		}
		if seen != 2 {
			t.Errorf("found %d of the 2 seeded skills", seen)
		}
	})
}
