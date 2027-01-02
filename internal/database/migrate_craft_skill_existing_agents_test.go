package database

import (
	"log/slog"
	"strings"
	"testing"
)

const craftSkillMigration = "craft_skill_for_existing_agents"

// craftHolders returns agent id -> "skill id:enabled" for every assignment of
// a skill named crewship-craft or standing in for one.
func craftHolders(t *testing.T, query func(q string, args ...any) map[string]string) map[string]string {
	t.Helper()
	return query(`SELECT h.agent_id, h.skill_id || ':' || h.enabled FROM agent_skills h
		WHERE h.skill_id IN ('sk_craft', 'sk_foreign')`)
}

// seedCraftAgents writes one agent per case. want lists those that must hold
// the bundled playbook afterwards.
func seedCraftAgents(exec func(q string, args ...any), ws string) (want map[string]string) {
	exec(`INSERT INTO workspaces (id, name, slug) VALUES (?, ?, ?)`, ws, ws, "slug-"+ws)
	agent := func(name, created string) string {
		id := ws + "-" + name
		exec(`INSERT INTO agents (id, workspace_id, name, slug, created_at) VALUES (?, ?, ?, ?, ?)`, id, ws, name, name, created)
		return id
	}
	hold := func(id, agent, skill, created string, enabled int) {
		exec(`INSERT INTO agent_skills (id, agent_id, skill_id, enabled, created_at) VALUES (?, ?, ?, ?, ?)`, id+"-"+ws, agent, skill, enabled, created)
	}
	removed := func(agent, payload string) {
		exec(`INSERT INTO journal_entries (id, workspace_id, agent_id, entry_type, actor_type, summary, payload)
			VALUES (?, ?, ?, 'skill.unassigned', 'user', 's', ?)`, "j-"+agent, ws, agent, payload)
	}
	const old, oldISO = "2026-10-01 08:00:00", "2026-10-01T08:00:20Z"

	want = map[string]string{}
	want[agent("plain", old)] = "sk_craft:1"

	demo := agent("demo", old) // the demo assigned routine-author by hand
	hold("c1", demo, "sk_routine", oldISO, 1)
	want[demo] = "sk_craft:1"

	later := agent("excel-added-later", old)
	hold("c2", later, "sk_excel", "2026-12-10T10:00:00Z", 1)
	want[later] = "sk_craft:1"

	other := agent("other-skill-removed", old)
	removed(other, `{"skill_id":"sk_routine"}`)
	want[other] = "sk_craft:1"

	broken := agent("unreadable-journal", old)
	removed(broken, `not json`)
	want[broken] = "sk_craft:1"

	off := agent("switched-off", old)
	hold("c3", off, "sk_craft", oldISO, 0)
	want[off] = "sk_craft:0"

	removed(agent("removed", old), `{"skill_id":"sk_craft"}`)
	removed(agent("removed-elsewhere", old), `{"skill_id":"sk_of_another_instance"}`)
	hold("as_1", agent("created-with-defaults", "2026-12-10 10:00:00"), "sk_routine", "2026-12-10T10:00:00Z", 1)
	hold("c4", agent("restored-with-defaults", old), "sk_artifacts", oldISO, 1)
	dead := agent("deleted", old)
	exec(`UPDATE agents SET deleted_at = '2026-12-01T00:00:00Z' WHERE id = ?`, dead)
	return want
}

func seedCraftCatalogue(exec func(q string, args ...any)) {
	exec(`INSERT INTO skills (id, name, slug, display_name, source, vendor) VALUES
		('sk_craft', 'crewship-craft', 'crewship-craft', 'Crewship Craft', 'BUNDLED', 'crewship'),
		('sk_routine', 'routine-author', 'routine-author', 'Routine Author', 'BUNDLED', 'crewship'),
		('sk_excel', 'crewship-excel', 'crewship-excel', 'Crewship Excel', 'BUNDLED', 'crewship'),
		('sk_artifacts', 'crewship-artifacts', 'crewship-artifacts', 'Crewship Artifacts', 'BUNDLED', 'crewship')`)
}

func diffHolders(t *testing.T, when string, got, want map[string]string) {
	t.Helper()
	for id, w := range want {
		if got[id] != w {
			t.Errorf("%s: %s holds %q, want %q", when, id, got[id], w)
		}
	}
	for id, g := range got {
		if _, ok := want[id]; !ok {
			t.Errorf("%s: %s holds %q, want nothing", when, id, g)
		}
	}
}

func TestCraftSkillForExistingAgents(t *testing.T) {
	m, ok := migrationByName(craftSkillMigration)
	if !ok {
		t.Fatal("migration is not registered")
	}
	db := openMigratedTestSQL(t)
	exec := func(q string, args ...any) { mustExec(t, db, q, args...) }
	query := func(q string, args ...any) map[string]string {
		rows, err := db.Query(q, args...)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		out := map[string]string{}
		for rows.Next() {
			var k, v string
			if err := rows.Scan(&k, &v); err != nil {
				t.Fatal(err)
			}
			out[k] = v
		}
		return out
	}
	seedCraftCatalogue(exec)
	want := seedCraftAgents(exec, "ws-a")
	for id, w := range seedCraftAgents(exec, "ws-b") {
		want[id] = w
	}

	exec(m.sql)
	diffHolders(t, "first run", craftHolders(t, query), want)
	before := query(`SELECT id, agent_id || skill_id || created_at FROM agent_skills`)
	exec(m.sql)
	diffHolders(t, "second run", query(`SELECT id, agent_id || skill_id || created_at FROM agent_skills`), before)

	// Taken away after the migration: another run must not bring it back.
	exec(`DELETE FROM agent_skills WHERE agent_id = 'ws-a-plain'`)
	exec(`INSERT INTO journal_entries (id, workspace_id, agent_id, entry_type, actor_type, summary, payload)
		VALUES ('j-late', 'ws-a', 'ws-a-plain', 'skill.unassigned', 'user', 's', '{"skill_id":"sk_craft"}')`)
	exec(m.sql)
	delete(want, "ws-a-plain")
	diffHolders(t, "after a removal", craftHolders(t, query), want)
}

// A workspace's own skill under the playbook's name is attached to nobody,
// neither in that workspace nor in another one.
func TestCraftSkillForExistingAgents_NeverAttachesAnotherSkillOfThatName(t *testing.T) {
	m, _ := migrationByName(craftSkillMigration)
	db := openMigratedTestSQL(t)
	mustExec(t, db, `INSERT INTO workspaces (id, name, slug) VALUES ('ws-a', 'A', 'a'), ('ws-b', 'B', 'b')`)
	mustExec(t, db, `INSERT INTO agents (id, workspace_id, name, slug) VALUES ('ag-a', 'ws-a', 'A', 'a'), ('ag-b', 'ws-b', 'B', 'b')`)
	mustExec(t, db, `INSERT INTO skills (id, name, slug, display_name, source, vendor, workspace_id)
		VALUES ('sk_foreign', 'crewship-craft', 'crewship-craft', 'Mine', 'CUSTOM', 'crewship', 'ws-a')`)
	mustExec(t, db, m.sql)
	var held, skills int
	if err := db.QueryRow(`SELECT (SELECT COUNT(*) FROM agent_skills), (SELECT COUNT(*) FROM skills WHERE slug = 'crewship-craft')`).Scan(&held, &skills); err != nil {
		t.Fatal(err)
	}
	if held != 0 || skills != 1 {
		t.Errorf("assignments %d, skills of that name %d; want 0 and 1", held, skills)
	}
}

// An instance last started before the playbook existed gets a catalogue row
// for the installer to fill; an empty instance gets none.
func TestCraftSkillForExistingAgents_CatalogueRowMissing(t *testing.T) {
	m, _ := migrationByName(craftSkillMigration)
	db := openMigratedTestSQL(t)
	count := func(q string) (n int) {
		if err := db.QueryRow(q).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	mustExec(t, db, m.sql)
	if n := count(`SELECT COUNT(*) FROM skills WHERE slug = 'crewship-craft'`); n != 0 {
		t.Fatalf("an instance without agents got %d catalogue rows", n)
	}
	mustExec(t, db, `INSERT INTO workspaces (id, name, slug) VALUES ('ws-a', 'A', 'a')`)
	mustExec(t, db, `INSERT INTO agents (id, workspace_id, name, slug) VALUES ('ag-a', 'ws-a', 'A', 'a')`)
	mustExec(t, db, m.sql)
	mustExec(t, db, m.sql)
	if n := count(`SELECT COUNT(*) FROM agent_skills h JOIN skills s ON s.id = h.skill_id
		WHERE h.agent_id = 'ag-a' AND s.vendor = 'crewship' AND s.slug = 'crewship-craft' AND s.source = 'BUNDLED' AND s.workspace_id IS NULL`); n != 1 {
		t.Errorf("agent holds %d bundled playbooks, want 1", n)
	}
}

// A bundle from before the migration: the restored agents get the playbook by
// the same rules, agents of other workspaces do not.
func TestRestoreReplay_CraftSkillInRestoredWorkspaceOnly(t *testing.T) {
	m, _ := migrationByName(craftSkillMigration)
	f := newReplayFixture(t)
	exec := func(q string, args ...any) { f.exec(q, args...) }
	seedCraftCatalogue(exec)
	want := seedCraftAgents(exec, "ws-a")
	for id, w := range seedCraftAgents(exec, "ws-b") {
		if strings.HasSuffix(id, "switched-off") {
			want[id] = w // held before the replay
		}
	}
	for pass := 0; pass < 2; pass++ {
		f.replay(m.version, "ws-a")
		rows, err := f.conn.QueryContext(t.Context(), `SELECT agent_id, skill_id || ':' || enabled FROM agent_skills WHERE skill_id = 'sk_craft'`)
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]string{}
		for rows.Next() {
			var k, v string
			if err := rows.Scan(&k, &v); err != nil {
				t.Fatal(err)
			}
			got[k] = v
		}
		rows.Close()
		diffHolders(t, "replay", got, want)
	}
}

// An installation as it stood before Crewship Craft existed is brought up to
// date by the real migrations: agents of every kind it can hold.
func TestCraftSkillForExistingAgents_OldInstallation(t *testing.T) {
	db := openTestDB(t).DB
	ctx := t.Context()
	if err := applyMigrationsUpTo(ctx, db, 20261101000000, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, `INSERT INTO workspaces (id, name, slug) VALUES ('ws-a', 'A', 'a'), ('ws-off', 'Off', 'off')`)
	mustExec(t, db, `INSERT INTO skills (id, name, slug, display_name, source, vendor) VALUES
		('sk_routine', 'routine-author', 'routine-author', 'Routine Author', 'BUNDLED', 'crewship'),
		('sk_own', 'house-style', 'house-style', 'House style', 'CUSTOM', 'ws-a')`)
	mustExec(t, db, `INSERT INTO agents (id, workspace_id, name, slug, created_at) VALUES
		('bare', 'ws-a', 'Bare', 'bare', '2026-06-01 08:00:00'),
		('custom', 'ws-a', 'Custom', 'custom', '2026-06-01 08:00:00'),
		('gone', 'ws-a', 'Gone', 'gone', '2026-06-01 08:00:00'),
		('off-1', 'ws-off', 'Off 1', 'off-1', '2026-06-01 08:00:00'),
		('off-2', 'ws-off', 'Off 2', 'off-2', '2026-06-01 08:00:00')`)
	mustExec(t, db, `UPDATE agents SET deleted_at='2026-07-01T00:00:00Z' WHERE id='gone'`)
	mustExec(t, db, `INSERT INTO agent_skills (id, agent_id, skill_id, enabled, created_at) VALUES
		('own', 'custom', 'sk_own', 1, '2026-06-02T08:00:00Z'),
		('r1', 'off-1', 'sk_routine', 0, '2026-06-02T08:00:00Z'),
		('r2', 'off-2', 'sk_routine', 0, '2026-06-02T08:00:00Z')`)
	if err := MigrateBefore(ctx, db, slog.New(slog.DiscardHandler), craftSkillMigration); err != nil {
		t.Fatal(err)
	}
	// The playbook came with a later version, and one workspace switched it off
	// for each of its agents.
	mustExec(t, db, `INSERT INTO skills (id, name, slug, display_name, source, vendor) VALUES ('sk_craft', 'crewship-craft', 'crewship-craft', 'Crewship Craft', 'BUNDLED', 'crewship')`)
	mustExec(t, db, `INSERT INTO agent_skills (id, agent_id, skill_id, enabled, created_at) VALUES
		('o1', 'off-1', 'sk_craft', 0, '2026-12-01T08:00:00Z'), ('o2', 'off-2', 'sk_craft', 0, '2026-12-01T08:00:00Z')`)
	// Exercise the historical backfill separately from the later preservation step.
	if err := MigrateBefore(ctx, db, slog.New(slog.DiscardHandler), "preserve_rc5_choices"); err != nil {
		t.Fatal(err)
	}
	rows, err := db.Query(`SELECT agent_id || '/' || skill_id, enabled FROM agent_skills`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	got := map[string]string{}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			t.Fatal(err)
		}
		got[k] = v
	}
	diffHolders(t, "after the upgrade", got, map[string]string{
		"bare/sk_craft": "1", "custom/sk_craft": "1", "custom/sk_own": "1",
		"off-1/sk_craft": "0", "off-2/sk_craft": "0", "off-1/sk_routine": "0", "off-2/sk_routine": "0",
	})
}
