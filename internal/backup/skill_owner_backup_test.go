package backup_test

import (
	"context"
	"testing"

	"github.com/crewship-ai/crewship/internal/backup"
)

func skillRowString(row map[string]any, key string) string {
	switch v := row[key].(type) {
	case string:
		return v
	case []byte:
		return string(v)
	}
	return ""
}

// A workspace's own skills travel in its bundle even when no agent holds
// them. A crew bundle carries only what the crew's agents hold, and no bundle
// carries another workspace's skill.
func TestDump_CarriesOwnedSkills(t *testing.T) {
	ctx := context.Background()
	db := openMigratedDB(t)
	ws := seedWorkspace(t, db)
	for _, q := range []string{
		`INSERT INTO workspaces (id, name, slug) VALUES ('ws_skill_other', 'Other', 'skill-other')`,
		`INSERT INTO skills (id, name, slug, display_name, workspace_id) VALUES ('sk_idle_own', 'Idle own', 'idle-own', 'Idle own', '` + ws + `')`,
		`INSERT INTO skills (id, name, slug, display_name, workspace_id) VALUES ('sk_idle_other', 'Idle other', 'idle-other', 'Idle other', 'ws_skill_other')`,
	} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	ids := func(d *backup.DBDump) map[string]bool {
		out := map[string]bool{}
		for _, row := range d.Tables["skills"] {
			out[skillRowString(row, "id")] = true
		}
		return out
	}
	wsDump, err := backup.DumpWorkspace(ctx, db, ws)
	if err != nil {
		t.Fatalf("DumpWorkspace: %v", err)
	}
	crewDump, err := backup.DumpCrew(ctx, db, "c_beta")
	if err != nil {
		t.Fatalf("DumpCrew: %v", err)
	}
	if got := ids(wsDump); !got["sk_idle_own"] {
		t.Errorf("workspace bundle misses the workspace's unassigned skill: %v", got)
	}
	if got := ids(crewDump); got["sk_idle_own"] {
		t.Errorf("crew bundle carries a skill none of its agents hold: %v", got)
	}
	for name, d := range map[string]*backup.DBDump{"workspace": wsDump, "crew": crewDump} {
		got := ids(d)
		if got["sk_idle_other"] {
			t.Errorf("%s bundle carries another workspace's skill", name)
		}
		if !got["sk_custom_e2e"] {
			t.Errorf("%s bundle misses the skill its agent holds: %v", name, got)
		}
	}
}

// A tombstone can retain assignments that predate a transfer. Dumping
// either scope must leave their skill and its author behind. A workspace
// also needs the author of an idle skill even after that member has left.
func TestDump_SkillAssignmentsAndAuthorsRoundTrip(t *testing.T) {
	ctx := context.Background()
	db := openMigratedDB(t)
	ws := seedWorkspace(t, db)
	for _, q := range []string{
		`INSERT INTO workspaces (id, name, slug) VALUES ('ws_elsewhere','Other','elsewhere')`,
		`INSERT INTO users (id, email, full_name) VALUES
			('u_former','former@example.com','Former'), ('u_other','other@example.com','Other')`,
		`INSERT INTO skills (id, name, slug, display_name, workspace_id, author_id) VALUES
			('sk_elsewhere','Elsewhere','elsewhere','Elsewhere','ws_elsewhere','u_other'),
			('sk_idle','Idle','idle','Idle','` + ws + `','u_former'),
			('sk_unowned','Unowned','unowned','Unowned',NULL,'u_other')`,
		`UPDATE agents SET deleted_at = '2026-12-01T00:00:00Z' WHERE id = 'a_dan'`,
		`INSERT INTO agent_skills (id, agent_id, skill_id) VALUES
			('as_stale','a_dan','sk_elsewhere'), ('as_unowned','a_dan','sk_unowned'),
			('as_bundled','a_dan','skill_coding_01')`,
	} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	for _, scope := range []string{"workspace", "crew"} {
		t.Run(scope, func(t *testing.T) {
			var d *backup.DBDump
			var err error
			if scope == "workspace" {
				d, err = backup.DumpWorkspace(ctx, db, ws)
			} else {
				d, err = backup.DumpCrew(ctx, db, "c_beta")
			}
			if err != nil {
				t.Fatal(err)
			}
			if scope == "workspace" {
				if sr := d.ScopeReconciliation(); sr == nil || !sr.Checked || len(sr.Shortfalls) != 0 {
					t.Fatalf("scope reconciliation = %+v", sr)
				}
			}
			check := func(table, id string, want bool) {
				t.Helper()
				for _, row := range d.Tables[table] {
					if skillRowString(row, "id") == id {
						if !want {
							t.Errorf("unexpected %s row %s", table, id)
						}
						return
					}
				}
				if want {
					t.Errorf("missing %s row %s", table, id)
				}
			}
			check("agents", "a_dan", true)
			check("agent_skills", "as_stale", false)
			check("agent_skills", "as_unowned", false)
			check("agent_skills", "as_bundled", true)
			check("skills", "sk_elsewhere", false)
			check("skills", "sk_unowned", false)
			check("users", "u_other", false)
			check("skills", "sk_idle", scope == "workspace")
			check("users", "u_former", scope == "workspace")
			target := openMigratedDB(t)
			if err := backup.RestoreDump(ctx, target, d); err != nil {
				t.Fatalf("restore to a fresh instance: %v", err)
			}
			if scope == "workspace" {
				var author string
				if err := target.QueryRow(`SELECT author_id FROM skills WHERE id = 'sk_idle'`).Scan(&author); err != nil || author != "u_former" {
					t.Errorf("restored idle skill author = %q (err %v)", author, err)
				}
			}
		})
	}
}

// A fork owns its copy of the source's skills: the owner column follows the
// workspace id the remap minted, like every other workspace-scoped column.
func TestRemapIDs_ForkOwnsItsSkills(t *testing.T) {
	ctx := context.Background()
	db := openMigratedDB(t)
	ws := seedWorkspace(t, db)
	if _, err := db.ExecContext(ctx, `INSERT INTO skills (id, name, slug, display_name, workspace_id)
		VALUES ('sk_fork_owned', 'Fork owned', 'fork-owned', 'Fork owned', ?)`, ws); err != nil {
		t.Fatal(err)
	}
	dump, err := backup.DumpWorkspace(ctx, db, ws)
	if err != nil {
		t.Fatalf("DumpWorkspace: %v", err)
	}
	if err := backup.RemapIDs(ctx, db, dump); err != nil {
		t.Fatalf("RemapIDs: %v", err)
	}
	forkID := skillRowString(dump.Tables["workspaces"][0], "id")
	if forkID == "" || forkID == ws {
		t.Fatalf("fork workspace id = %q", forkID)
	}
	found := false
	for _, row := range dump.Tables["skills"] {
		if skillRowString(row, "id") == "sk_fork_owned" {
			found = true
			if got := skillRowString(row, "workspace_id"); got != forkID {
				t.Errorf("forked skill owned by %q, want the fork %q", got, forkID)
			}
		}
	}
	if !found {
		t.Fatal("the owned skill is missing from the dump")
	}
}
