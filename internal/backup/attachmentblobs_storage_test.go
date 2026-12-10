package backup

import (
	"context"
	"database/sql"
	"testing"

	_ "modernc.org/sqlite"
)

// Only an OUTPUT chat row is "not content-addressed". A blob chat row is
// collected like any other owner, and a row from a bundle written before the
// storage column (no value) is an output row, as every chat row then was.
func TestIsChatAttachmentRow_StorageSplit(t *testing.T) {
	for _, tc := range []struct {
		row  map[string]any
		want bool
	}{
		{map[string]any{"owner_type": "chat"}, true},
		{map[string]any{"owner_type": "chat", "storage": "output"}, true},
		{map[string]any{"owner_type": "chat", "storage": "blob"}, false},
		{map[string]any{"owner_type": "issue"}, false},
		{map[string]any{"owner_type": "issue", "storage": "output"}, false},
	} {
		if got := isChatAttachmentRow(tc.row); got != tc.want {
			t.Errorf("isChatAttachmentRow(%v) = %v, want %v", tc.row, got, tc.want)
		}
	}
	sha := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	order, by, invalid := attachmentRefs(&DBDump{Tables: map[string][]map[string]any{"attachments": {
		{"owner_type": "chat", "storage": "blob", "sha256": sha, "workspace_id": "ws"},
		{"owner_type": "chat", "storage": "output", "sha256": "b" + sha[1:], "workspace_id": "ws"},
	}}})
	if len(order) != 1 || order[0] != sha || len(by[sha]) != 1 || len(invalid) != 0 {
		t.Errorf("attachmentRefs = %v %v %v, want only the blob chat row", order, by, invalid)
	}
}

// The SQL twin agrees with the row predicate, with and without the column.
func TestOutputChatAttachmentSQL(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	if _, err := db.Exec(`CREATE TABLE attachments(id TEXT, owner_type TEXT)`); err != nil {
		t.Fatal(err)
	}
	if has, err := attachmentsHaveStorageColumn(ctx, db); err != nil || has {
		t.Fatalf("old table: has=%v err=%v", has, err)
	}
	if _, err := db.Exec(`INSERT INTO attachments VALUES('c','chat'),('i','issue')`); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM attachments WHERE ` + outputChatAttachmentSQL(false)).Scan(&n); err != nil || n != 1 {
		t.Fatalf("old table: %d %v", n, err)
	}
	if _, err := db.Exec(`ALTER TABLE attachments ADD COLUMN storage TEXT NOT NULL DEFAULT 'output'`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO attachments VALUES('b','chat','blob')`); err != nil {
		t.Fatal(err)
	}
	if has, err := attachmentsHaveStorageColumn(ctx, db); err != nil || !has {
		t.Fatalf("new table: has=%v err=%v", has, err)
	}
	var id string
	if err := db.QueryRow(`SELECT group_concat(id) FROM attachments WHERE ` + outputChatAttachmentSQL(true)).Scan(&id); err != nil || id != "c" {
		t.Fatalf("new table matched %q (%v), want only the output chat row", id, err)
	}
}
