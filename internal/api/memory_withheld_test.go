package api

import (
	"database/sql"
	"net/http/httptest"
	"testing"
)

// The runs that are started without memory are exactly the ones whose reads
// the crew's shared sidecar refuses. An artifact opened later through standing
// access stops writes only: that run had memory from its start.
func TestRunsStartedWithoutMemoryAreWithheld(t *testing.T) {
	check := func(t *testing.T, s *chatRunScenario, run string, want bool) {
		t.Helper()
		if got, err := memoryWithheldRun(t.Context(), s.f.rig.db, s.f.a.AgentID, run, 1); err != nil || got != want {
			t.Fatalf("withheld = %v, %v, want %v", got, err, want)
		}
	}
	for name, attach := range map[string]bool{"a message with a Sheet": true, "a message without": false} {
		t.Run(name, func(t *testing.T) {
			s := newChatRunScenario(t, true)
			if _, err := s.f.rig.db.Exec(`UPDATE agents SET memory_enabled=1`); err != nil {
				t.Fatal(err)
			}
			s.send("what is in the sheet", attach)
			check(t, s, s.resolver.runID, attach)
			if _, err := s.f.rig.db.Exec(`UPDATE agents SET memory_enabled=0 WHERE id=?`, s.f.a.AgentID); err != nil {
				t.Fatal(err)
			}
			check(t, s, s.resolver.runID, true)
		})
	}
	t.Run("without a person, and standing access", func(t *testing.T) {
		g := newRunScopeRig(t)
		if _, err := g.f.rig.db.Exec(`UPDATE agents SET memory_enabled=1`); err != nil {
			t.Fatal(err)
		}
		g.standing(t, "withheld-standing", g.f.a.AgentID, "read", g.f.a.HumanUserID)
		g.start(t)
		if w := g.tool("artifact_versions", "withheld-standing", `{}`); w.Code != 200 {
			t.Fatalf("open: %d %s", w.Code, w.Body)
		}
		g.unattended(t, "withheld-run", g.f.a.AgentID, "SCHEDULED")
		for run, want := range map[string]bool{"withheld-run": true, g.f.a.RunID: false} {
			if got, err := memoryWithheldRun(t.Context(), g.f.rig.db, g.f.a.AgentID, run, 1); err != nil || got != want {
				t.Fatalf("%s withheld = %v, %v, want %v", run, got, err, want)
			}
		}
	})
}

// Both rosters tell the orchestrator which members have memory on.
func TestCrewRosterCarriesEachMembersMemorySetting(t *testing.T) {
	db := setupTestDB(t)
	user := seedTestUser(t, db)
	ws := seedTestWorkspace(t, db, user)
	crew := seedTestCrew(t, db, ws)
	for id, on := range map[string]int{"m-self": 0, "m-on": 1, "m-off": 0} {
		if _, err := db.Exec(`INSERT INTO agents (id, workspace_id, crew_id, name, slug, agent_role, status, cli_adapter, tool_profile, timeout_seconds, memory_enabled)
			VALUES (?,?,?,?,?,'AGENT','IDLE','CLAUDE_CODE','CODING',1800,?)`, id, ws, crew, id, id, on); err != nil {
			t.Fatal(err)
		}
	}
	got := map[string]bool{}
	for _, m := range (&AssignmentHandler{db: db, logger: newTestLogger()}).loadCrewMembers(t.Context(), crew, "m-self") {
		got[m.ID] = m.MemoryEnabled
	}
	if on, ok := got["m-on"]; !ok || !on || got["m-off"] || len(got) != 2 {
		t.Fatalf("roster = %v", got)
	}
	peers, err := (&InternalHandler{db: db, logger: newTestLogger()}).resolveCrewMembers(httptest.NewRequest("GET", "/", nil), &agentConfigData{crewID: sql.NullString{String: crew, Valid: true}}, "m-self")
	if err != nil || len(peers) != 2 {
		t.Fatalf("chat roster: %v %v", peers, err)
	}
	for _, peer := range peers {
		if on, ok := got[peer.ID]; !ok || on != peer.MemoryEnabled {
			t.Errorf("chat peer %+v disagrees with assignment roster %v", peer, got)
		}
	}
}
