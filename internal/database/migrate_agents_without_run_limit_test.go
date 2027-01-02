package database

import "testing"

// Only 1800, the value written when nobody chose one, becomes "no limit", and a
// restore of an older bundle does the same to the agents it brought.
func TestAgentsWithoutRunLimit(t *testing.T) {
	f := newReplayFixture(t)
	f.exec(`INSERT INTO workspaces (id, name, slug) VALUES ('ws', 'W', 'w'), ('other', 'O', 'o')`)
	f.exec(`INSERT INTO agents (id, workspace_id, name, slug, timeout_seconds) VALUES
		('default', 'ws', 'A', 'a', 1800), ('chosen', 'ws', 'B', 'b', 1801), ('elsewhere', 'other', 'C', 'c', 1800), ('there-before', 'ws', 'D', 'd', 1800)`)
	scope := NewRestoreReplayScope([]string{"ws"}, []int{agentsWithoutRunLimitVersion})
	for _, id := range []string{"default", "chosen"} {
		scope.Inserted["agents"] = append(scope.Inserted["agents"], int64(f.count(`SELECT rowid FROM agents WHERE id = ?`, id)))
	}
	tx, err := f.conn.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := RestoreReplayFor(agentsWithoutRunLimitVersion)(t.Context(), tx, scope); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]int{"default": 0, "chosen": 1801, "elsewhere": 1800, "there-before": 1800} {
		if got := f.count(`SELECT timeout_seconds FROM agents WHERE id = ?`, id); got != want {
			t.Errorf("%s: %d, want %d", id, got, want)
		}
	}
}
