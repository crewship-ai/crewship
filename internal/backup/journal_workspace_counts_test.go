package backup

import (
	"errors"
	"testing"

	"github.com/crewship-ai/crewship/internal/journal"
)

func TestJournalWorkspaceCounts(t *testing.T) {
	ctx := t.Context()
	db := openMigratedDBCov(t)
	m := &Manifest{Contents: Contents{Workspace: &WorkspaceSummary{ID: "first"}}}
	dump := &DBDump{Tables: map[string][]map[string]any{
		"workspaces": {{"id": "first"}, {"id": "second"}},
		journalEntriesTable: {
			{"id": "a", "workspace_id": "first", "seq": int64(1)},
			{"id": "b", "workspace_id": "first", "seq": int64(2)},
			{"id": "c", "workspace_id": "second", "seq": int64(1)},
		},
	}}
	if err := checkPayloadWorkspaceAnchor(m, dump); !errors.Is(err, ErrPayloadWorkspaceMismatch) {
		t.Fatalf("multi-workspace payload: %v", err)
	}

	// The internal chain helper groups by workspace independently of bundle admission.
	keys, err := journal.SigningKeysForContext(ctx)
	if err != nil {
		t.Fatal(err)
	}
	stats, err := rechainForkedJournalWithKeys(ctx, db, dump, keys, resignProvenance{})
	if err != nil {
		t.Fatal(err)
	}
	rows := dump.Tables[journalEntriesTable]
	if stats.Workspaces != 2 || stats.Entries != 3 || len(rows) != 5 {
		t.Fatalf("workspaces=%d entries=%d total=%d", stats.Workspaces, stats.Entries, len(rows))
	}
	for i, ws := range []string{"first", "second"} {
		row := rows[3+i]
		seq, err := rowInt64(row, "seq")
		if err != nil || rowString(row, "workspace_id") != ws || rowString(row, "entry_type") != string(journal.EntryBackupChainResigned) || seq != int64(3-i) {
			t.Fatalf("unexpected notice %d seq=%d err=%v", i, seq, err)
		}
	}
	t.Log("bundle rejected; helper only: first=2+1 second=1+1")
}
