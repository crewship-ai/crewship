package database

import (
	"io"
	"log/slog"
	"path/filepath"
	"testing"

	"github.com/crewship-ai/crewship/internal/featureflags"
)

const craftAgentToolsDeckVersion = 20261224070000

// craftAgentToolsDeckOnVersion turns them on where nobody chose otherwise.
const craftAgentToolsDeckOnVersion = 20261224120000

// DeckCraft's agent tools are on by default on a fresh and on an upgraded instance. Whatever an administrator
// chose, for the instance or for one workspace, before either migration or between them, stays.
func TestCraftAgentToolsDeckCraftOnByDefaultKeepsChoices(t *testing.T) {
	const key = "craft_agent_tools_deckcraft"
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	for _, tc := range []struct {
		name, before, between string
		// want is for a workspace without a choice, one turned off and one turned on.
		want [3]bool
	}{
		{name: "nobody chose", want: [3]bool{true, false, true}},
		{name: "turned off by an administrator", between: `UPDATE feature_flags SET enabled=0, updated_at='2026-12-24T10:00:00Z' WHERE key='craft_agent_tools_deckcraft'`, want: [3]bool{false, false, true}},
		{name: "turned on by an administrator", between: `UPDATE feature_flags SET enabled=1, updated_at='2026-12-24T10:00:00Z' WHERE key='craft_agent_tools_deckcraft'`, want: [3]bool{true, false, true}},
		{name: "a partial rollout", between: `UPDATE feature_flags SET percentage=0 WHERE key='craft_agent_tools_deckcraft'`, want: [3]bool{false, false, true}},
		{name: "an administrator's own row, off", before: `INSERT INTO feature_flags(id,key,description,enabled,percentage) VALUES('ours','craft_agent_tools_deckcraft','ours',0,100)`, want: [3]bool{false, false, true}},
		{name: "an administrator's own row, on", before: `INSERT INTO feature_flags(id,key,description,enabled,percentage) VALUES('ours','craft_agent_tools_deckcraft','ours',1,100)`, want: [3]bool{true, false, true}},
		{name: "deleted by an administrator", between: `DELETE FROM feature_flags WHERE key='craft_agent_tools_deckcraft'`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, err := Open(filepath.Join(t.TempDir(), "deck.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			ctx := t.Context()
			if err = ensureMigrationsTable(ctx, db.DB); err != nil {
				t.Fatal(err)
			}
			exec := func(q string, args ...any) {
				t.Helper()
				if _, err := db.ExecContext(ctx, q, args...); err != nil {
					t.Fatalf("%s: %v", q, err)
				}
			}
			until := func(limit int) {
				t.Helper()
				var some []migration
				for _, m := range migrations {
					if m.version < limit {
						some = append(some, m)
					}
				}
				if err := applyRegistry(ctx, db.DB, some, logger); err != nil {
					t.Fatal(err)
				}
			}
			until(craftAgentToolsDeckVersion)
			if tc.before != "" {
				exec(tc.before)
			}
			until(craftAgentToolsDeckOnVersion)
			if tc.between != "" {
				exec(tc.between)
			}
			workspaces := []string{"ws-none", "ws-off", "ws-on"}
			for i, ws := range workspaces {
				exec(`INSERT INTO workspaces(id,name,slug) VALUES(?,?,?)`, ws, ws, ws)
				if i > 0 {
					exec(`INSERT INTO feature_flag_overrides(id,flag_id,workspace_id,enabled) SELECT ?,id,?,? FROM feature_flags WHERE key=?`, "o-"+ws, ws, i-1, key)
				}
			}
			if err = applyRegistry(ctx, db.DB, migrations, logger); err != nil {
				t.Fatal(err)
			}
			again := 0
			for _, m := range migrations {
				if m.version == craftAgentToolsDeckVersion && tc.name != "deleted by an administrator" || m.version == craftAgentToolsDeckOnVersion {
					exec(m.sql) // again: nothing changes
					again++
				}
			}
			if again == 0 {
				t.Fatal("the migrations are not registered")
			}
			for i, ws := range workspaces {
				got, err := featureflags.IsEnabled(ctx, db.DB, ws, key)
				if err != nil {
					t.Fatal(err)
				}
				if got != tc.want[i] {
					t.Errorf("%s: %v, want %v", ws, got, tc.want[i])
				}
			}
		})
	}
}
