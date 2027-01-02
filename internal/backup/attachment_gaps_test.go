package backup

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"
)

const gapsFileName = "private-salary-review.pdf"

// gapsDB opens an in-memory attachments table. withStorage adds the storage
// column of migration 20261208160057; without it the table has the shape of
// a bundle written before that migration.
func gapsDB(t *testing.T, withStorage bool) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	ddl := `CREATE TABLE attachments(id TEXT NOT NULL PRIMARY KEY, workspace_id TEXT NOT NULL,
		owner_type TEXT NOT NULL, chat_id TEXT, filename TEXT NOT NULL, sha256 TEXT NOT NULL, storage_key TEXT NOT NULL`
	if withStorage {
		ddl += `, storage TEXT NOT NULL DEFAULT 'output'`
	}
	if _, err := db.Exec(ddl + `)`); err != nil {
		t.Fatal(err)
	}
	return db
}

func gapsInsert(t *testing.T, db *sql.DB, id, ws, owner, chatID, sha, key, storage string) {
	t.Helper()
	var chat any
	if chatID != "" {
		chat = chatID
	}
	var err error
	if storage == "" {
		_, err = db.Exec(`INSERT INTO attachments(id, workspace_id, owner_type, chat_id, filename, sha256, storage_key) VALUES(?,?,?,?,?,?,?)`,
			id, ws, owner, chat, gapsFileName, sha, key)
	} else {
		_, err = db.Exec(`INSERT INTO attachments(id, workspace_id, owner_type, chat_id, filename, sha256, storage_key, storage) VALUES(?,?,?,?,?,?,?,?)`,
			id, ws, owner, chat, gapsFileName, sha, key, storage)
	}
	if err != nil {
		t.Fatal(err)
	}
}

func gapsSHA(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

// The drill names each attachment whose file does not open: an output chat
// attachment (storage_key in the output store) and a blob chat attachment
// (content-addressed tree), with workspace and chat id, never the file name.
func TestDrillAttachmentsNamesMissingAttachments(t *testing.T) {
	ctx := context.Background()
	db := gapsDB(t, true)
	out := t.TempDir()

	present := gapsSHA("present")
	p := filepath.Join(out, "attachments", "ws-1", present[:2], present)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("present"), 0o600); err != nil {
		t.Fatal(err)
	}
	gapsInsert(t, db, "att-ok", "ws-1", "issue", "", present, "unused", "blob")
	// Old type: an output chat attachment read from storage_key.
	gapsInsert(t, db, "att-output", "ws-1", "chat", "chat-1", gapsSHA("output"), "chats/chat-1/"+gapsFileName, "output")
	// New type: a blob chat attachment read from the content-addressed tree.
	gapsInsert(t, db, "att-blob", "ws-2", "chat", "chat-2", gapsSHA("blob"), "unused", "blob")
	// A second row of the same missing blob is named too, but the file is
	// counted once.
	gapsInsert(t, db, "att-blob-copy", "ws-2", "chat", "chat-3", gapsSHA("blob"), "unused", "blob")

	c := drillAttachments(ctx, db, out)
	if c.Status != DrillStatusFailed || c.Checked != 3 || c.Failed != 2 {
		t.Fatalf("check = %+v, want failed with 3 checked and 2 failed", c)
	}
	want := []MissingAttachment{
		{ID: "att-output", WorkspaceID: "ws-1", ChatID: "chat-1"},
		{ID: "att-blob", WorkspaceID: "ws-2", ChatID: "chat-2"},
		{ID: "att-blob-copy", WorkspaceID: "ws-2", ChatID: "chat-3"},
	}
	if fmt.Sprint(c.MissingAttachments) != fmt.Sprint(want) || c.MissingAttachmentsMore != 0 {
		t.Fatalf("missing = %+v (+%d), want %+v", c.MissingAttachments, c.MissingAttachmentsMore, want)
	}
	for _, id := range []string{"att-output", "att-blob", "att-blob-copy"} {
		if !strings.Contains(c.Detail, id) {
			t.Errorf("detail %q does not name %s", c.Detail, id)
		}
	}
	if strings.Contains(c.Detail, "att-ok") || strings.Contains(c.Detail, gapsFileName) {
		t.Errorf("detail %q names a present attachment or a file name", c.Detail)
	}
}

// A bundle written before the storage column: every chat row is an output
// row, and a missing one is still named.
func TestDrillAttachmentsNamesMissingOutputRowWithoutStorageColumn(t *testing.T) {
	db := gapsDB(t, false)
	gapsInsert(t, db, "att-legacy", "ws-1", "chat", "chat-9", gapsSHA("legacy"), "chats/chat-9/"+gapsFileName, "")
	c := drillAttachments(context.Background(), db, t.TempDir())
	if c.Status != DrillStatusFailed || c.Failed != 1 || len(c.MissingAttachments) != 1 ||
		c.MissingAttachments[0] != (MissingAttachment{ID: "att-legacy", WorkspaceID: "ws-1", ChatID: "chat-9"}) {
		t.Fatalf("check = %+v", c)
	}
	if !strings.Contains(c.Detail, "att-legacy") || strings.Contains(c.Detail, gapsFileName) {
		t.Fatalf("detail = %q", c.Detail)
	}
}

// The list stops at 20 names and counts the rest.
func TestDrillAttachmentsCapsNamedMissingAttachments(t *testing.T) {
	db := gapsDB(t, true)
	for i := 0; i < 25; i++ {
		gapsInsert(t, db, fmt.Sprintf("att-%02d", i), "ws-1", "issue", "", gapsSHA(fmt.Sprint(i)), "unused", "blob")
	}
	c := drillAttachments(context.Background(), db, t.TempDir())
	if c.Failed != 25 || len(c.MissingAttachments) != maxNamedMissingAttachments || c.MissingAttachmentsMore != 5 {
		t.Fatalf("check: failed %d, named %d, more %d", c.Failed, len(c.MissingAttachments), c.MissingAttachmentsMore)
	}
	if !strings.Contains(c.Detail, "(and 5 more)") || strings.Contains(c.Detail, "att-20") {
		t.Fatalf("detail = %q", c.Detail)
	}
}

// The backup's attachment_missing item names the affected attachment ids
// per workspace, for an output chat attachment and a blob attachment, and
// never a file name.
func TestCheckStagedAttachmentsNamesMissingAttachmentIDs(t *testing.T) {
	ctx := context.Background()
	db := gapsDB(t, true)
	present := gapsSHA("present")
	outputKey := "chats/chat-ok/present.txt"
	store := &stagedStore{byPath: map[string]IndexEntry{
		"attachments/ws-1/" + present[:2] + "/" + present: {SHA256: present},
		outputKey: {SHA256: present},
	}}
	gapsInsert(t, db, "att-ok", "ws-1", "issue", "", present, "unused", "blob")
	gapsInsert(t, db, "att-ok-chat", "ws-1", "chat", "chat-ok", present, outputKey, "output")
	gapsInsert(t, db, "att-output", "ws-1", "chat", "chat-1", gapsSHA("output"), "chats/chat-1/"+gapsFileName, "output")
	gapsInsert(t, db, "att-blob", "ws-2", "chat", "chat-2", gapsSHA("blob"), "unused", "blob")
	gapsInsert(t, db, "att-blob-copy", "ws-2", "chat", "chat-3", gapsSHA("blob"), "unused", "blob")

	included, missing, err := checkStagedAttachments(ctx, db, store)
	if err != nil {
		t.Fatal(err)
	}
	if included != 1 || missing.total() != 2 {
		t.Fatalf("included %d, missing %d; want 1 and 2", included, missing.total())
	}
	items := missing.items(IncompleteAttachmentMissing, "attachment file(s) missing")
	if len(items) != 2 {
		t.Fatalf("items = %+v", items)
	}
	byWS := map[string]IncompleteItem{}
	for _, it := range items {
		byWS[it.Workspace] = it
		if strings.Contains(it.Detail, gapsFileName) || strings.Contains(it.Detail, "att-ok") {
			t.Errorf("item %+v names a file name or a present attachment", it)
		}
	}
	if it := byWS["ws-1"]; it.Count != 1 || !strings.Contains(it.Detail, "attachment ids: att-output") {
		t.Errorf("ws-1 item = %+v", it)
	}
	if it := byWS["ws-2"]; it.Count != 1 || !strings.Contains(it.Detail, "attachment ids: att-blob, att-blob-copy") {
		t.Errorf("ws-2 item = %+v", it)
	}
}

// The manifest item caps its id list at 20 per workspace.
func TestCheckStagedAttachmentsCapsNamedIDs(t *testing.T) {
	db := gapsDB(t, true)
	for i := 0; i < 23; i++ {
		gapsInsert(t, db, fmt.Sprintf("att-%02d", i), "ws-1", "issue", "", gapsSHA(fmt.Sprint(i)), "unused", "blob")
	}
	_, missing, err := checkStagedAttachments(context.Background(), db, nil)
	if err != nil {
		t.Fatal(err)
	}
	items := missing.items(IncompleteAttachmentMissing, "missing")
	if len(items) != 1 || items[0].Count != 23 || !strings.Contains(items[0].Detail, "att-19 (and 3 more)") || strings.Contains(items[0].Detail, "att-20") {
		t.Fatalf("items = %+v", items)
	}
}

// Files attached to artifact versions are checked in both instance checks. They
// share the count with attachments but have no attachment id to name.
func TestInstanceChecksCoverArtifactFiles(t *testing.T) {
	ctx := context.Background()
	db := gapsDB(t, true)
	if _, err := db.Exec(`CREATE TABLE artifact_file_blobs(workspace_id TEXT, page_id TEXT, sha256 TEXT, size_bytes INTEGER)`); err != nil {
		t.Fatal(err)
	}
	present, missing := gapsSHA("present"), gapsSHA("missing")
	for _, row := range [][2]string{{"p1", present}, {"p2", present}, {"p1", missing}} {
		if _, err := db.Exec(`INSERT INTO artifact_file_blobs VALUES('ws-1',?,?,7)`, row[0], row[1]); err != nil {
			t.Fatal(err)
		}
	}
	gapsInsert(t, db, "att-same-file", "ws-1", "issue", "", missing, "unused", "blob")
	out := t.TempDir()
	p := filepath.Join(out, "attachments", "ws-1", present[:2], present)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("present"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := drillAttachments(ctx, db, out)
	if c.Status != DrillStatusFailed || c.Checked != 2 || c.Failed != 1 || len(c.MissingAttachments) != 1 || c.MissingAttachments[0].ID != "att-same-file" {
		t.Fatalf("drill = %+v", c)
	}
	staged := &stagedStore{byPath: map[string]IndexEntry{"attachments/ws-1/" + present[:2] + "/" + present: {SHA256: present}}}
	included, gaps, err := checkStagedAttachments(ctx, db, staged)
	if err != nil || included != 1 || gaps.missingByWorkspace["ws-1"] != 1 {
		t.Fatalf("staged check = %d %+v %v", included, gaps, err)
	}
}
