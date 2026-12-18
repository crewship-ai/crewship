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
	i := strings.Index(m.sql, "CREATE TEMP TABLE skill_owner_candidate")
	if i < 0 {
		t.Fatal("skill_workspace_owner no longer starts its backfill with the skill_owner_candidate table")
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
	mustExec(t, db, `INSERT INTO agents (id, workspace_id, name, slug, deleted_at) VALUES ('ag-dead-b', 'ws-b', 'Gone', 'gone-b', '2026-12-01T00:00:00Z')`)
	mustExec(t, db, `INSERT INTO agents (id, workspace_id, name, slug, deleted_at) VALUES ('ag-dead-a', 'ws-a', 'Gone', 'gone-a', '2026-12-01T00:00:00Z')`)
	mustExec(t, db, `INSERT INTO workspaces (id, name, slug, deleted_at) VALUES ('ws-gone', 'Gone', 'slug-gone', '2026-12-01T00:00:00Z')`)
	mustExec(t, db, `INSERT INTO users (id, email, full_name) VALUES ('u-only-b', 'b@example.com', 'B'), ('u-both', 'both@example.com', 'Both'),
		('u-guest-b', 'guest@example.com', 'Guest')`)
	mustExec(t, db, `INSERT INTO workspace_members (id, workspace_id, user_id, role) VALUES
		('m1', 'ws-b', 'u-only-b', 'OWNER'), ('m2', 'ws-a', 'u-both', 'OWNER'), ('m3', 'ws-b', 'u-both', 'MEMBER'),
		('m4', 'ws-a', 'u-guest-b', 'MEMBER')`)
	mustExec(t, db, `INSERT INTO workspace_members (id, workspace_id, user_id, role, access_mode) VALUES ('m5', 'ws-b', 'u-guest-b', 'MEMBER', 'restricted')`)

	seedLegacySkill(t, db, "sk-bundled", "BUNDLED", "ws-a", "ws-b")
	seedLegacySkill(t, db, "sk-held-a", "CUSTOM", "ws-a")
	seedLegacySkill(t, db, "sk-generated-b", "GENERATED", "ws-b")
	seedLegacySkill(t, db, "sk-shared", "CUSTOM", "ws-a", "ws-b")
	seedLegacySkill(t, db, "sk-journal-b", "CUSTOM")
	seedLegacySkill(t, db, "sk-imported-a-assigned-b", "CUSTOM")
	seedLegacySkill(t, db, "sk-assigned-both", "CUSTOM")
	seedLegacySkill(t, db, "sk-imported-a-held-b", "CUSTOM", "ws-b")
	seedLegacySkill(t, db, "sk-approved-b", "GENERATED")
	seedLegacySkill(t, db, "sk-held-a-and-dead-b", "CUSTOM", "ws-a")
	mustExec(t, db, `INSERT INTO agent_skills (id, agent_id, skill_id) VALUES ('as-dead', 'ag-dead-b', 'sk-held-a-and-dead-b')`)
	seedLegacySkill(t, db, "sk-only-dead-holder", "CUSTOM")
	mustExec(t, db, `INSERT INTO agent_skills (id, agent_id, skill_id) VALUES ('as-dead-2', 'ag-dead-b', 'sk-only-dead-holder')`)
	seedLegacySkill(t, db, "sk-author-b", "CUSTOM")
	mustExec(t, db, `UPDATE skills SET author_id = 'u-only-b' WHERE id = 'sk-author-b'`)
	seedLegacySkill(t, db, "sk-author-both", "CUSTOM")
	mustExec(t, db, `UPDATE skills SET author_id = 'u-both' WHERE id = 'sk-author-both'`)
	seedLegacySkill(t, db, "sk-author-guest-elsewhere", "CUSTOM")
	mustExec(t, db, `UPDATE skills SET author_id = 'u-guest-b' WHERE id = 'sk-author-guest-elsewhere'`)
	seedLegacySkill(t, db, "sk-author-b-dead-holder-a", "CUSTOM")
	mustExec(t, db, `UPDATE skills SET author_id = 'u-only-b' WHERE id = 'sk-author-b-dead-holder-a'`)
	mustExec(t, db, `INSERT INTO agent_skills (id, agent_id, skill_id) VALUES ('as-dead-3', 'ag-dead-a', 'sk-author-b-dead-holder-a')`)
	seedLegacySkill(t, db, "sk-author-b-journal-gone", "CUSTOM")
	mustExec(t, db, `UPDATE skills SET author_id = 'u-only-b' WHERE id = 'sk-author-b-journal-gone'`)
	seedLegacySkill(t, db, "sk-imported-a-held-ab", "CUSTOM", "ws-a", "ws-b")
	seedLegacySkill(t, db, "sk-orphan", "CUSTOM")
	seedSkillJournal(t, db, "j1", "ws-b", "skill.imported", `{"skill_id":"sk-journal-b"}`)
	seedSkillJournal(t, db, "j2", "ws-a", "skill.imported", `{"skill_id":"sk-imported-a-assigned-b"}`)
	seedSkillJournal(t, db, "j3", "ws-b", "skill.assigned", `{"skill_id":"sk-imported-a-assigned-b"}`)
	seedSkillJournal(t, db, "j4", "ws-a", "skill.assigned", `{"skill_id":"sk-assigned-both"}`)
	seedSkillJournal(t, db, "j5", "ws-b", "skill.assigned", `{"skill_id":"sk-assigned-both"}`)
	seedSkillJournal(t, db, "j6", "ws-a", "skill.imported", `{"skill_id":"sk-imported-a-held-b"}`)
	seedSkillJournal(t, db, "j7", "ws-b", "memory.skill_approved", `{"skill_id":"sk-approved-b"}`)
	seedSkillJournal(t, db, "j8", "ws-a", "skill.imported", `{"skill_id":"sk-only-dead-holder"}`)
	seedSkillJournal(t, db, "j9", "ws-a", "skill.imported", `not json`)
	seedSkillJournal(t, db, "j10", "ws-gone", "skill.invoked", `{"skill_id":"sk-author-b-journal-gone"}`)
	seedSkillJournal(t, db, "j11", "ws-a", "skill.imported", `{"skill_id":"sk-imported-a-held-ab"}`)

	mustExec(t, db, skillOwnerBackfill(t))

	want := map[string]string{
		"sk-bundled":               "<none>",
		"sk-held-a":                "ws-a",
		"sk-generated-b":           "ws-b",
		"sk-shared":                "<none>",
		"sk-journal-b":             "ws-b",
		"sk-imported-a-assigned-b": "ws-a", // the importer, not a later assigner
		"sk-assigned-both":         "<none>",
		// A owner would change what B's agents run: no owner at all.
		"sk-imported-a-held-b":  "<none>",
		"sk-imported-a-held-ab": "<none>",
		"sk-approved-b":         "ws-b", // approved from memory
		"sk-held-a-and-dead-b":  "ws-a", // a deleted agent holds nothing
		"sk-only-dead-holder":   "ws-a",
		"sk-author-b":           "ws-b", // author belongs to one workspace
		"sk-author-both":        "<none>",
		// A guest seat elsewhere does not make the author ambiguous.
		"sk-author-guest-elsewhere": "ws-a",
		// The author's workspace does not get what another workspace's
		// (deleted) agent held or another (deleted) workspace's journal
		// mentions.
		"sk-author-b-dead-holder-a": "<none>",
		"sk-author-b-journal-gone":  "<none>",
		"sk-orphan":                 "<none>",
	}
	for id, w := range want {
		if got := skillOwner(t, db, id); got != w {
			t.Errorf("%s owned by %s, want %s", id, got, w)
		}
	}
	// Nothing is copied or dropped: shared rows stay one row.
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM skills WHERE id LIKE 'sk-%'`).Scan(&n); err != nil || n != len(want) {
		t.Fatalf("skills after backfill = %d (err %v), want %d", n, err, len(want))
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

// A deleted tenant's skill is never handed to the workspace that is left,
// even on an instance where only one workspace is live.
func TestSkillWorkspaceOwnerBackfill_DeletedTenantKeepsItsSkill(t *testing.T) {
	db := openMigratedTestSQL(t)
	seedSkillOwnerWorld(t, db, "ws-acme", "ws-beta")
	mustExec(t, db, `UPDATE workspaces SET deleted_at = '2026-12-01T00:00:00Z' WHERE id = 'ws-acme'`)
	mustExec(t, db, `INSERT INTO agents (id, workspace_id, name, slug, deleted_at) VALUES ('ag-acme-gone', 'ws-acme', 'Gone', 'gone', '2026-12-01T00:00:00Z')`)
	seedLegacySkill(t, db, "sk-acme-imported", "CUSTOM")
	seedSkillJournal(t, db, "j1", "ws-acme", "skill.imported", `{"skill_id":"sk-acme-imported"}`)
	seedLegacySkill(t, db, "sk-acme-held", "CUSTOM", "ws-acme")
	seedLegacySkill(t, db, "sk-acme-held-deleted-agent", "CUSTOM")
	mustExec(t, db, `INSERT INTO agent_skills (id, agent_id, skill_id) VALUES ('as-gone', 'ag-acme-gone', 'sk-acme-held-deleted-agent')`)
	seedLegacySkill(t, db, "sk-untraced", "CUSTOM")

	mustExec(t, db, skillOwnerBackfill(t))

	for id, want := range map[string]string{
		"sk-acme-imported":           "<none>",
		"sk-acme-held":               "<none>",
		"sk-acme-held-deleted-agent": "<none>",
		"sk-untraced":                "ws-beta",
	} {
		if got := skillOwner(t, db, id); got != want {
			t.Errorf("%s owned by %s, want %s", id, got, want)
		}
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

// Every restore settles owners the bundle cannot: a skill a fork landed on
// that its source still owns, and an owner that does not exist here.
func TestReconcileRestoredSkillOwners(t *testing.T) {
	f := newReplayFixture(t)
	for _, ws := range []string{"ws_src", "ws_fork", "ws_other"} {
		f.exec(`INSERT INTO workspaces (id, name, slug) VALUES (?, ?, ?)`, ws, ws, strings.ReplaceAll(ws, "_", "-"))
		f.exec(`INSERT INTO agents (id, workspace_id, name, slug) VALUES (?, ?, 'Agent', 'agent')`, "ag_"+ws, ws)
	}
	f.exec(`INSERT INTO skills (id, name, slug, display_name, source, workspace_id) VALUES
		('sk_src_shared', 'a', 'a', 'A', 'CUSTOM', 'ws_src'),
		('sk_src_only', 'b', 'b', 'B', 'CUSTOM', 'ws_src'),
		('sk_fork_own', 'c', 'c', 'C', 'CUSTOM', 'ws_fork'),
		('sk_missing_owner', 'd', 'd', 'D', 'CUSTOM', 'ws_elsewhere'),
		('sk_missing_shared', 'e', 'e', 'E', 'CUSTOM', 'ws_elsewhere'),
		('sk_bundled', 'f', 'f', 'F', 'BUNDLED', NULL)`)
	f.exec(`INSERT INTO agent_skills (id, agent_id, skill_id) VALUES
		('h1', 'ag_ws_src', 'sk_src_shared'), ('h2', 'ag_ws_fork', 'sk_src_shared'),
		('h3', 'ag_ws_src', 'sk_src_only'),
		('h4', 'ag_ws_fork', 'sk_fork_own'),
		('h5', 'ag_ws_fork', 'sk_missing_owner'),
		('h6', 'ag_ws_fork', 'sk_missing_shared'), ('h7', 'ag_ws_other', 'sk_missing_shared'),
		('h8', 'ag_ws_fork', 'sk_bundled')`)
	owner := func(id string) string {
		var o sql.NullString
		if err := f.conn.QueryRowContext(t.Context(), `SELECT workspace_id FROM skills WHERE id = ?`, id).Scan(&o); err != nil {
			t.Fatal(err)
		}
		if !o.Valid {
			return "<none>"
		}
		return o.String
	}
	for pass := 0; pass < 2; pass++ {
		tx, err := f.conn.BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		detached, err := ReconcileRestoredSkillOwners(t.Context(), tx, []string{"ws_fork"})
		if err != nil {
			t.Fatal(err)
		}
		if want := map[int]int64{0: 1, 1: 0}[pass]; detached != want {
			t.Errorf("pass %d: detached %d assignments, want %d", pass, detached, want)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		var forkHolds int
		if err := f.conn.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM agent_skills WHERE id = 'h2'`).Scan(&forkHolds); err != nil || forkHolds != 0 {
			t.Errorf("pass %d: the fork still runs the source's skill (%d, %v)", pass, forkHolds, err)
		}
		for id, want := range map[string]string{
			"sk_src_shared":     "ws_src", // the source keeps it; the fork's agent loses it
			"sk_src_only":       "ws_src", // the fork does not hold it
			"sk_fork_own":       "ws_fork",
			"sk_missing_owner":  "ws_fork",
			"sk_missing_shared": "<none>",
			"sk_bundled":        "<none>",
		} {
			if got := owner(id); got != want {
				t.Errorf("pass %d: %s owned by %s, want %s", pass, id, got, want)
			}
		}
	}
}
