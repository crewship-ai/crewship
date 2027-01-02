package backup

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
)

func TestRecoveredOutputTailKeepsTheCrewAndRefusesAmbiguity(t *testing.T) {
	staged := t.TempDir()
	mkdir := func(rel string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(staged, filepath.FromSlash(rel)), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// Only another crew's shared memory exists in the bundle. A suffix match
	// on shared/.memory/AGENT.md would put c1's pending write into c2.
	mkdir("crews/c2/shared/.memory")
	// A bare shared/.memory at the store root is what the old shortening
	// matched: it drops crews/c1 and would land the write outside any crew.
	mkdir("shared/.memory")
	if got := recoveredOutputTail(staged, "/old/output/crews/c1/shared/.memory/AGENT.md"); got != "" {
		t.Fatalf("tail without c1 in the bundle = %q, want none", got)
	}
	mkdir("crews/c1/shared/.memory")
	if got := recoveredOutputTail(staged, "/old/output/crews/c1/shared/.memory/AGENT.md"); got != filepath.FromSlash("crews/c1/shared/.memory/AGENT.md") {
		t.Fatalf("tail = %q, want the whole crews/c1 path", got)
	}
	// A source root that itself contains crews/<x>/agents gives two readings.
	mkdir("crews/a/agents/crews/b/agents/s/.memory")
	mkdir("crews/b/agents/s/.memory")
	if got := recoveredOutputTail(staged, "/srv/crews/a/agents/crews/b/agents/s/.memory/AGENT.md"); got != "" {
		t.Fatalf("ambiguous tail = %q, want none", got)
	}
	if got := recoveredOutputTail(staged, "/old/output/notes/AGENT.md"); got != "" { // no crews element
		t.Fatalf("non-memory path = %q, want none", got)
	}
}

func TestSettleRecoveredMemoryIntentsConflictsAMissingParentOnTheSameRoot(t *testing.T) {
	ctx := context.Background()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Exec(`CREATE TABLE memory_mutations (id TEXT PRIMARY KEY, canonical_path TEXT, state TEXT, confirmed_at TEXT)`); err != nil {
		t.Fatal(err)
	}
	staged, final := t.TempDir(), filepath.Join(t.TempDir(), "output")
	if err := os.MkdirAll(filepath.Join(staged, "crews", "c1", "agents", "a", ".memory"), 0o755); err != nil {
		t.Fatal(err)
	}
	present := filepath.Join(final, "crews", "c1", "agents", "a", ".memory", "AGENT.md")
	missing := filepath.Join(final, "crews", "c1", "agents", "gone", ".memory", "AGENT.md")
	moved := "/old/output/crews/c1/agents/a/.memory/AGENT.md"
	for id, p := range map[string]string{"present": present, "missing": missing, "moved": moved} {
		if _, err := db.Exec(`INSERT INTO memory_mutations (id, canonical_path, state) VALUES (?, ?, 'intent')`, id, p); err != nil {
			t.Fatal(err)
		}
	}
	rep := &RecoverReport{}
	if err := settleRecoveredMemoryIntents(ctx, rep, db, staged, final); err != nil {
		t.Fatal(err)
	}
	want := map[string][2]string{
		"present": {"intent", present},
		"missing": {"conflicted", missing},
		"moved":   {"intent", present},
	}
	for id, w := range want {
		var state, path string
		if err := db.QueryRow(`SELECT state, canonical_path FROM memory_mutations WHERE id = ?`, id).Scan(&state, &path); err != nil {
			t.Fatal(err)
		}
		if state != w[0] || path != w[1] {
			t.Errorf("%s: state=%q path=%q, want %q %q", id, state, path, w[0], w[1])
		}
	}
	if len(rep.Warnings) != 1 {
		t.Fatalf("warnings = %v, want one for the missing parent", rep.Warnings)
	}
}
