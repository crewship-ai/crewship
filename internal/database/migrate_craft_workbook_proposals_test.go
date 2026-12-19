package database

import (
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
)

func TestCraftWorkbookProposalsUpgrade(t *testing.T) {
	ctx := t.Context()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	db, err := Open(filepath.Join(t.TempDir(), "proposals.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := MigrateBefore(ctx, db.DB, logger, "craft_workbook_proposals"); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO users(id,email) VALUES('u','u@example.test')`,
		`INSERT INTO workspaces(id,name,slug) VALUES('ws','Workspace','ws')`,
		`INSERT INTO pages(id,workspace_id,slug,name,owner_user_id,spec_json) VALUES('p','ws','page','Page','u','{}')`,
		`INSERT INTO craft_native_documents(page_id,workspace_id,application_id,engine_revision,engine_sha256,editor_bundle) VALUES('p','ws','gridcraft',hex(zeroblob(20)),hex(zeroblob(32)),hex(zeroblob(32)))`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	insert := func(id, app string, content []byte) error {
		_, err := db.Exec(`INSERT INTO craft_native_proposals(id,page_id,workspace_id,application_id,engine_pin,author_actor_id,request_id,base_version,content_hash,content) VALUES(?,'p','ws',?,hex(zeroblob(32)),'agent:a',?,1,'sha256:'||hex(zeroblob(32)),?)`, id, app, id, content)
		return err
	}
	used := func() int64 {
		var total, ws int64
		if err := db.QueryRow(`SELECT g.used_bytes,w.used_bytes FROM artifact_storage_global g,artifact_storage_workspaces w WHERE w.workspace_id='ws'`).Scan(&total, &ws); err != nil || total != ws {
			t.Fatalf("storage %d/%d: %v", total, ws, err)
		}
		return total
	}
	if err := insert("old", "gridcraft", []byte("original")); err != nil {
		t.Fatal(err)
	}
	before := used()
	// Just above the old CHECK. The native store validates ZIP contents separately.
	big := make([]byte, (32<<20)+1)
	copy(big, "PK")
	refused := func(app string) {
		t.Helper()
		if err := insert("new", app, big); err == nil || !strings.Contains(err.Error(), "CHECK") {
			t.Fatalf("expected size CHECK for %s: %v", app, err)
		}
	}
	refused("gridcraft")
	if err := Migrate(ctx, db.DB, logger); err != nil {
		t.Fatal(err)
	}
	var original string
	if err := db.QueryRow("SELECT content FROM craft_native_proposals WHERE id='old'").Scan(&original); err != nil || original != "original" || used() != before {
		t.Fatalf("upgrade changed history or charges: %q, %v", original, err)
	}
	refused("wordcraft")
	big[0] = '{'
	refused("gridcraft")
	big[0] = 'P'
	if err := insert("new", "gridcraft", big); err != nil {
		t.Fatal(err)
	}
	if used() < before+int64(len(big)) {
		t.Fatal("large proposal was not charged")
	}
	if _, err := db.Exec("UPDATE craft_native_proposals SET content=x'00' WHERE id='new'"); err == nil || !strings.Contains(err.Error(), "immutable") {
		t.Fatalf("content mutation: %v", err)
	}
	if _, err := db.Exec("DELETE FROM craft_native_proposals WHERE id='new'"); err != nil || used() != before {
		t.Fatalf("delete charge: %v", err)
	}
	var status string
	if err := db.QueryRow("PRAGMA integrity_check").Scan(&status); err != nil || status != "ok" {
		t.Fatalf("integrity: %q, %v", status, err)
	}
}
