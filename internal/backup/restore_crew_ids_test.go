package backup

import (
	"context"
	"errors"
	"maps"
	"testing"
)

// crewIDDumps builds the workspace once and copies each row it rewrites.
func crewIDDumps(t *testing.T) func(string) *DBDump {
	t.Helper()
	ctx := context.Background()
	source := openMigratedDBCov(t)
	ws, crew := seedCovWorkspace(t, source, "ids")
	original, err := DumpWorkspace(ctx, source, ws)
	if err != nil {
		t.Fatal(err)
	}
	return func(id string) *DBDump {
		dump := cloneDumpTables(original)
		for _, table := range []string{"crews", "agents"} {
			column := "id"
			if table == "agents" {
				column = "crew_id"
			}
			for i, row := range dump.Tables[table] {
				if rowString(row, column) == crew {
					row = maps.Clone(row)
					row[column] = id
					dump.Tables[table][i] = row
				}
			}
		}
		return dump
	}
}

// A crew id names the crew's folder in the storage directory, so a restore
// takes only ids that name a folder of their own. The refusal comes before
// anything is written, on a dry run, a restore and a fork.
func TestRestore_RefusesCrewIDsThatAreNotTheirOwnFolder(t *testing.T) {
	ctx := context.Background()
	dump := crewIDDumps(t)
	targets := NewRestoreFixture(t, openMigratedDBCov(t), "")
	for _, id := range []string{
		"conversations", "Conversations", "attachments", "avatars", "workspace-logos",
		"catalog-cache", "feature-cache", "crews", "workspaces", "workspace", "secrets",
		"homes", "shared", ".runtime", ".memory-locks", "..", "../other", "a/b", `a\b`, "a:b", "", "a\x00b",
	} {
		targets.bundle = plaintextBundleFromDump(t, dump(id), nil)
		for name, opts := range map[string]RestoreOptions{
			"dry run": {DryRun: true}, "restore": {}, "fork": {AsWorkspace: "forked"},
		} {
			target, p, release := targets.Copy(t)
			opts.Path, opts.Actor = p, covAdminActor()
			if _, err := RestoreConfirmed(ctx, target, opts); !errors.Is(err, ErrInvalidManifest) {
				t.Errorf("%q, %s: err = %v, want ErrInvalidManifest", id, name, err)
			}
			if n := countRows(t, target, `SELECT COUNT(*) FROM crews`); n != 0 {
				t.Errorf("%q, %s: %d crew row(s) written", id, name, n)
			}
			release()
		}
	}
}

func TestRestore_KeepsOrdinaryCrewIDs(t *testing.T) {
	ctx := context.Background()
	dump := crewIDDumps(t)
	targets := NewRestoreFixture(t, openMigratedDBCov(t), "")
	for _, id := range []string{"cmb3x9k2f0001qz8h4d7e6a5b", "crew-1", "conversations-2", "3f2504e0-4f89-41d3-9a0c-0305e82c3301"} {
		targets.bundle = plaintextBundleFromDump(t, dump(id), nil)
		target, p, release := targets.Copy(t)
		if _, err := RestoreConfirmed(ctx, target, RestoreOptions{Path: p, Actor: covAdminActor()}); err != nil {
			t.Fatalf("%q: %v", id, err)
		}
		if n := countRows(t, target, `SELECT COUNT(*) FROM crews WHERE id = ?`, id); n != 1 {
			t.Fatalf("%q: restored crew rows = %d, want 1", id, n)
		}
		release()
	}
}
