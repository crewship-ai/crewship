package database

import (
	"database/sql"
	"strings"
	"testing"
)

// skillOwnerBackfill is the data half of 20261217183356_skill_workspace_owner:
// everything after the column is added. The tests seed rows the way an older
// release left them (workspace_id NULL) on a migrated schema and run it.
func skillOwnerBackfill(t *testing.T) string {
	t.Helper()
	m, ok := migrationByName("skill_workspace_owner")
	if !ok {
		t.Fatal("migration skill_workspace_owner is not registered")
	}
	i := strings.Index(m.sql, "-- 1.")
	if i < 0 {
		t.Fatal("skill_workspace_owner no longer marks its backfill with \"-- 1.\"")
	}
	return m.sql[i:]
}

func skillOwner(t *testing.T, db *sql.DB, id string) string {
	t.Helper()
	var owner sql.NullString
	if err := db.QueryRow(`SELECT workspace_id FROM skills WHERE id = ?`, id).Scan(&owner); err != nil {
		t.Fatalf("read owner of %s: %v", id, err)
	}
	if !owner.Valid {
		return "<none>"
	}
	return owner.String
}

func seedSkillOwnerWorld(t *testing.T, db *sql.DB, workspaces ...string) {
	t.Helper()
	for _, ws := range workspaces {
		mustExec(t, db, `INSERT INTO workspaces (id, name, slug) VALUES (?, ?, ?)`, ws, ws, "slug-"+ws)
		mustExec(t, db, `INSERT INTO agents (id, workspace_id, name, slug) VALUES (?, ?, 'Agent', ?)`, "ag-"+ws, ws, "agent-"+ws)
	}
}

func seedLegacySkill(t *testing.T, db *sql.DB, id, source string, holders ...string) {
	t.Helper()
	mustExec(t, db, `INSERT INTO skills (id, name, slug, display_name, source) VALUES (?, ?, ?, ?, ?)`, id, id, id, id, source)
	for _, ws := range holders {
		mustExec(t, db, `INSERT INTO agent_skills (id, agent_id, skill_id) VALUES (?, ?, ?)`, "as-"+id+"-"+ws, "ag-"+ws, id)
	}
}

func seedSkillJournal(t *testing.T, db *sql.DB, id, ws, entryType, payload string) {
	t.Helper()
	mustExec(t, db, `INSERT INTO journal_entries (id, workspace_id, entry_type, actor_type, summary, payload)
		VALUES (?, ?, ?, 'user', 's', ?)`, id, ws, entryType, payload)
}

// Several workspaces: each skill goes to the one workspace the data names, and
// a skill two workspaces share (the case where names would collide if each
// got its own copy) stays unowned rather than being handed to either.
func TestSkillWorkspaceOwnerBackfill_MultipleWorkspaces(t *testing.T) {
	db := openMigratedTestSQL(t)
	seedSkillOwnerWorld(t, db, "ws-a", "ws-b")

	seedLegacySkill(t, db, "sk-bundled", "BUNDLED", "ws-a", "ws-b")
	seedLegacySkill(t, db, "sk-held-a", "CUSTOM", "ws-a")
	seedLegacySkill(t, db, "sk-generated-b", "GENERATED", "ws-b")
	seedLegacySkill(t, db, "sk-shared", "CUSTOM", "ws-a", "ws-b")
	seedLegacySkill(t, db, "sk-journal-b", "CUSTOM")
	seedLegacySkill(t, db, "sk-journal-both", "CUSTOM")
	seedLegacySkill(t, db, "sk-orphan", "CUSTOM")
	seedSkillJournal(t, db, "j1", "ws-b", "skill.imported", `{"skill_id":"sk-journal-b"}`)
	seedSkillJournal(t, db, "j2", "ws-a", "skill.imported", `{"skill_id":"sk-journal-both"}`)
	seedSkillJournal(t, db, "j3", "ws-b", "skill.assigned", `{"skill_id":"sk-journal-both"}`)
	seedSkillJournal(t, db, "j4", "ws-a", "skill.imported", `not json`)

	mustExec(t, db, skillOwnerBackfill(t))

	for id, want := range map[string]string{
		"sk-bundled":      "<none>",
		"sk-held-a":       "ws-a",
		"sk-generated-b":  "ws-b",
		"sk-shared":       "<none>",
		"sk-journal-b":    "ws-b",
		"sk-journal-both": "<none>",
		"sk-orphan":       "<none>",
	} {
		if got := skillOwner(t, db, id); got != want {
			t.Errorf("%s owned by %s, want %s", id, got, want)
		}
	}
	// Nothing is copied or dropped: shared rows stay one row.
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM skills WHERE id LIKE 'sk-%'`).Scan(&n); err != nil || n != 7 {
		t.Fatalf("skills after backfill = %d (err %v), want 7", n, err)
	}
}

// One live workspace: a skill nobody holds and the journal does not mention
// can only have come from it.
func TestSkillWorkspaceOwnerBackfill_SingleWorkspace(t *testing.T) {
	db := openMigratedTestSQL(t)
	seedSkillOwnerWorld(t, db, "ws-only", "ws-gone")
	mustExec(t, db, `UPDATE workspaces SET deleted_at = '2026-12-01T00:00:00Z' WHERE id = 'ws-gone'`)
	seedLegacySkill(t, db, "sk-orphan", "CUSTOM")
	seedLegacySkill(t, db, "sk-bundled", "BUNDLED")

	mustExec(t, db, skillOwnerBackfill(t))

	if got := skillOwner(t, db, "sk-orphan"); got != "ws-only" {
		t.Errorf("orphan owned by %s, want ws-only", got)
	}
	if got := skillOwner(t, db, "sk-bundled"); got != "<none>" {
		t.Errorf("bundled skill owned by %s, want none", got)
	}
}

// A bundle written before the migration restores its custom skills unowned.
// The replay gives them to the restored workspace when its agents alone hold
// them, and leaves everything else alone.
func TestRestoreReplay_SkillWorkspaceOwnerScopedToRestoredWorkspace(t *testing.T) {
	f := newReplayFixture(t)
	for _, ws := range []string{"ws_a", "ws_b"} {
		f.exec(`INSERT INTO workspaces (id, name, slug) VALUES (?, ?, ?)`, ws, ws, strings.ReplaceAll(ws, "_", "-"))
		f.exec(`INSERT INTO agents (id, workspace_id, name, slug) VALUES (?, ?, 'Agent', 'agent')`, "ag_"+ws, ws)
	}
	f.exec(`INSERT INTO skills (id, name, slug, display_name, source) VALUES
		('sk_a', 'sk_a', 'sk_a', 'A', 'CUSTOM'),
		('sk_b', 'sk_b', 'sk_b', 'B', 'CUSTOM'),
		('sk_shared', 'sk_shared', 'sk_shared', 'S', 'CUSTOM'),
		('sk_bundled', 'sk_bundled', 'sk_bundled', 'X', 'BUNDLED')`)
	f.exec(`INSERT INTO agent_skills (id, agent_id, skill_id) VALUES
		('as1', 'ag_ws_a', 'sk_a'), ('as2', 'ag_ws_b', 'sk_b'),
		('as3', 'ag_ws_a', 'sk_shared'), ('as4', 'ag_ws_b', 'sk_shared'),
		('as5', 'ag_ws_a', 'sk_bundled')`)
	owner := func(id string) string {
		var o sql.NullString
		if err := f.conn.QueryRowContext(t.Context(), `SELECT workspace_id FROM skills WHERE id = ?`, id).Scan(&o); err != nil {
			t.Fatal(err)
		}
		return o.String
	}
	for pass := 0; pass < 2; pass++ {
		f.replay(20261217183356, "ws_a")
		if got := owner("sk_a"); got != "ws_a" {
			t.Errorf("pass %d: restored workspace's skill owned by %q", pass, got)
		}
		for _, id := range []string{"sk_b", "sk_shared", "sk_bundled"} {
			if got := owner(id); got != "" {
				t.Errorf("pass %d: %s owned by %q, want none", pass, id, got)
			}
		}
	}
}
