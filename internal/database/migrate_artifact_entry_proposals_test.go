package database

import (
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
)

// Entries from before keep what the team and clients see of them, with their
// photos, and nothing is taken for a proposal.
func TestArtifactEntryProposalsMigrationLeavesEntriesAlone(t *testing.T) {
	db, err := Open("file:" + filepath.Join(t.TempDir(), "proposals.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := t.Context()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	const proposals = 20261224050000
	sha := strings.Repeat("a", 64)
	if err := applyMigrationsUpTo(ctx, db.DB, proposals-1, logger); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO users(id,email) VALUES('u','a@example.test')`,
		`INSERT INTO workspaces(id,name,slug) VALUES('ws','A','ws')`,
		`INSERT INTO pages(id,workspace_id,slug,name,owner_user_id,spec_json) VALUES('p','ws','garden','Garden','u','{}')`,
		`INSERT INTO artifact_version_heads(workspace_id,page_id,latest_version) VALUES('ws','p',1)`,
		`INSERT INTO artifact_data_collections(workspace_id,page_id,name) VALUES('ws','p','diary')`,
		`INSERT INTO artifact_file_blobs(workspace_id,page_id,sha256,size_bytes) VALUES('ws','p','` + sha + `',5)`,
		`INSERT INTO artifact_data_documents(workspace_id,page_id,collection,id,version,value_json,updated_by,updated_at,awaits_show,shown_at,shown_by_user_id) VALUES
			('ws','p','diary','agent-waits',2,'{"t":1}','agent:a:r','2026-12-22',1,NULL,NULL),
			('ws','p','diary','person-hid',3,'{"t":2}','u','2026-12-22',1,NULL,NULL),
			('ws','p','diary','shown',4,'{"t":3}','agent:a:r','2026-12-22',0,'2026-12-22','u'),
			('ws','p','diary','plain',5,'{"t":4}','u','2026-12-22',0,NULL,NULL)`,
		`INSERT INTO artifact_entry_photos SELECT workspace_id,page_id,collection,id,0,'` + sha + `',9,6,'` + sha + `',9,6,'image/jpeg','Beds','agent:a:r',updated_at,NULL FROM artifact_data_documents WHERE id<>'plain'`,
	} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatalf("%v\n%s", err, q)
		}
	}
	read := func() (out string) {
		t.Helper()
		if err := db.QueryRowContext(ctx, `SELECT group_concat(id||version||value_json||updated_by||updated_at||awaits_show||COALESCE(shown_at,'-')||COALESCE(shown_by_user_id,'-')||(SELECT count(*) FROM artifact_entry_photos f WHERE f.document_id=d.id),';') FROM (SELECT * FROM artifact_data_documents ORDER BY id) d`).Scan(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	before := read()
	for range 2 {
		if err := Migrate(ctx, db.DB, logger); err != nil {
			t.Fatalf("upgrade: %v", err)
		}
	}
	if after := read(); after != before {
		t.Errorf("before %s\nafter  %s", before, after)
	}
	var known, waiting int
	if err := db.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM artifact_data_documents WHERE client_state IS NOT NULL),(SELECT count(*) FROM artifact_entry_proposals)`).Scan(&known, &waiting); err != nil || known+waiting != 0 {
		t.Errorf("%d entries reclassified, %d proposals %v", known, waiting, err)
	}
	// Clients go on seeing what they saw, and no list is hidden as a whole.
	var clients string
	var copies int
	if err := db.QueryRowContext(ctx, `SELECT (SELECT group_concat(id||value_json||by_agent,';') FROM (SELECT * FROM artifact_client_documents ORDER BY id)),
		(SELECT count(*) FROM artifact_entry_approved)+(SELECT count(*) FROM artifact_data_collections WHERE hidden_from_clients<>0)`).Scan(&clients, &copies); err != nil || clients != `plain{"t":4}0;shown{"t":3}1` || copies != 0 {
		t.Errorf("clients see %s, %d copies or hidden lists %v", clients, copies, err)
	}
	var photos string
	if err := db.QueryRowContext(ctx, `SELECT group_concat(document_id||alt) FROM artifact_client_photos`).Scan(&photos); err != nil || photos != "shownBeds" {
		t.Errorf("clients see the photos %s %v", photos, err)
	}

	// An earlier form counts only while its entry waits, and nothing of a hidden
	// list does.
	const seen = `SELECT COALESCE((SELECT group_concat(id,';') FROM (SELECT id FROM artifact_client_documents ORDER BY id)),'')||'/'||(SELECT count(*) FROM artifact_client_photos)`
	for _, step := range []struct{ change, want string }{
		{`INSERT INTO artifact_entry_approved SELECT workspace_id,page_id,collection,id,'{}',0 FROM artifact_data_documents WHERE id<>'plain'`, "plain;shown/1"},
		{`INSERT INTO artifact_entry_approved_photos SELECT workspace_id,page_id,collection,document_id,position+5,sha256,width,height,small_sha256,small_width,small_height,media_type,alt FROM artifact_entry_photos WHERE document_id='shown'`, "plain;shown/1"},
		{`UPDATE artifact_data_documents SET awaits_show=1,client_state='pending',shown_at=NULL,shown_by_user_id=NULL WHERE id='shown'`, "plain;shown/1"},
		{`UPDATE artifact_data_collections SET hidden_from_clients=1`, "/0"},
	} {
		var got string
		if _, err := db.ExecContext(ctx, step.change); err != nil {
			t.Fatalf("%v: %s", err, step.change)
		}
		if err := db.QueryRowContext(ctx, seen).Scan(&got); err != nil || got != step.want {
			t.Errorf("clients see %q %v, want %q after %s", got, err, step.want, step.change)
		}
	}
}
