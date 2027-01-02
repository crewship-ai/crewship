package backup_test

import (
	"path/filepath"
	"testing"

	"filippo.io/age"

	"github.com/crewship-ai/crewship/internal/backup"
	"github.com/crewship-ai/crewship/internal/database"
)

// A restored installation starts without permissions of agents: an old backup
// must not bring back one that has ended since.
func TestArtifactContentConsentsEndWithARestore(t *testing.T) {
	f := newInstanceFixture(t)
	for _, q := range []string{
		`INSERT INTO pages(id,workspace_id,slug,name,owner_user_id,spec_json) VALUES('content-page','ws_e2e_1','garden','Garden','u_admin','{}')`,
		`INSERT INTO chats(id,workspace_id,agent_id,created_by) VALUES('content-chat','ws_e2e_1','a_alice','u_admin')`,
		`INSERT INTO artifact_content_consents(id,workspace_id,page_id,agent_id,granted_by_user_id,granted_at,collections_json) VALUES('c','ws_e2e_1','content-page','a_alice','u_admin','2026-12-23T00:00:00Z','["diary"]')`,
		`INSERT INTO artifact_content_requests(id,workspace_id,chat_id,agent_id,human_user_id,run_id,created_at) VALUES('r','ws_e2e_1','content-chat','a_alice','u_admin','run','2026-12-23T00:00:00Z')`,
	} {
		if _, err := f.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	dump, err := backup.DumpWorkspace(t.Context(), f.db, "ws_e2e_1")
	if err != nil {
		t.Fatal(err)
	}
	created := f.create(t, true)
	dataDir := filepath.Join(t.TempDir(), "recovered")
	report, err := backup.RecoverInstance(t.Context(), backup.RecoverOptions{BundlePath: created.Path, Identities: []age.Identity{f.identity}, DataDir: dataDir, Actor: "u_admin"})
	if err != nil || report.Result != backup.RestoreResultOK {
		t.Fatalf("recovery %#v: %v", report, err)
	}
	recovered, err := database.Open("file:" + filepath.Join(dataDir, "crewship.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer recovered.Close()
	var pages int
	if err := recovered.QueryRow(`SELECT count(*) FROM pages WHERE id='content-page'`).Scan(&pages); err != nil || pages != 1 {
		t.Fatalf("the App itself: %d %v", pages, err)
	}
	for _, table := range []string{"artifact_content_consents", "artifact_content_requests"} {
		if _, carried := dump.Tables[table]; carried {
			t.Errorf("a workspace backup carries %s", table)
		}
		var n int
		if err := recovered.QueryRow(`SELECT count(*) FROM ` + table).Scan(&n); err != nil || n != 0 {
			t.Errorf("%s after a restore: %d %v", table, n, err)
		}
	}
	// Into the workspace that is still there, without --replace.
	if err := backup.RestoreDump(t.Context(), f.db, dump); err != nil {
		t.Fatal(err)
	}
	var reason string
	if err := f.db.QueryRow(`SELECT COALESCE(end_reason,'live') FROM artifact_content_consents WHERE id='c'`).Scan(&reason); err != nil || reason != "restored" {
		t.Errorf("after a restore in place: %q %v", reason, err)
	}
	var audited int
	if err := f.db.QueryRow(`SELECT count(*) FROM audit_logs WHERE action='artifact.content_access_ended' AND json_extract(metadata,'$.reason')='restored'`).Scan(&audited); err != nil || audited != 1 {
		t.Errorf("%d ends audited %v", audited, err)
	}
}
