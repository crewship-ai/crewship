package database

import (
	"io"
	"log/slog"
	"path/filepath"
	"testing"
)

// An installation with artifacts takes the tables without touching them, and
// a permission ends for good with its reason, whoever ends it.
func TestArtifactContentConsentsMigrationEndsPermissionsForGood(t *testing.T) {
	db, err := Open("file:" + filepath.Join(t.TempDir(), "consents.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := t.Context()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	const consents = 20261223030000
	if err := applyMigrationsUpTo(ctx, db.DB, consents-1, logger); err != nil {
		t.Fatal(err)
	}
	exec := func(q string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatalf("%v\n%s", err, q)
		}
	}
	refused := func(q string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, q); err == nil {
			t.Errorf("accepted: %s", q)
		}
	}
	one := func(want, q string) {
		t.Helper()
		var got string
		if err := db.QueryRowContext(ctx, q).Scan(&got); err != nil || got != want {
			t.Errorf("%s = %q %v, want %q", q, got, err, want)
		}
	}
	exec(`INSERT INTO users(id,email) VALUES('cc-u','a@example.test'),('cc-v','b@example.test')`)
	exec(`INSERT INTO workspaces(id,name,slug) VALUES('cc-ws','A','cc'),('cc-two','B','cd')`)
	exec(`INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('cc-m','cc-ws','cc-u','MEMBER'),('cc-n','cc-two','cc-u','MEMBER')`)
	exec(`INSERT INTO crews(id,workspace_id,name,slug) VALUES('cc-crew','cc-ws','Crew','crew'),('cc-crew-2','cc-ws','Other','other')`)
	exec(`INSERT INTO agents(id,workspace_id,crew_id,name,slug) VALUES('cc-a','cc-ws','cc-crew','Flora','flora')`)
	exec(`INSERT INTO chats(id,workspace_id,agent_id,created_by) VALUES('cc-chat','cc-ws','cc-a','cc-u')`)
	exec(`INSERT INTO pages(id,workspace_id,slug,name,owner_user_id,spec_json) VALUES('cc-p','cc-ws','garden','Garden','cc-u','{}')`)
	for range 2 {
		if err := Migrate(ctx, db.DB, logger); err != nil {
			t.Fatalf("upgrade: %v", err)
		}
	}
	one("1", `SELECT count(*) FROM pages WHERE id='cc-p'`)

	const live = `SELECT count(*) FROM artifact_content_consents WHERE ended_at IS NULL`
	grant := func(id string) {
		t.Helper()
		exec(`INSERT INTO artifact_content_consents(id,workspace_id,page_id,agent_id,granted_by_user_id,granted_at,collections_json) VALUES('` + id + `','cc-ws','cc-p','cc-a','cc-u','2026-12-23T00:00:00Z','["diary"]')`)
		one("1", live)
	}
	grant("start")
	refused(`INSERT INTO artifact_content_consents(id,workspace_id,page_id,agent_id,granted_by_user_id,granted_at,collections_json) VALUES('second','cc-ws','cc-p','cc-a','cc-u','2026-12-23T00:00:00Z','["diary"]')`)
	refused(`UPDATE artifact_content_consents SET agent_id='other' WHERE id='start'`)
	refused(`UPDATE artifact_content_consents SET collections_json='["diary","form"]' WHERE id='start'`)
	refused(`INSERT INTO artifact_content_consents(id,workspace_id,page_id,agent_id,granted_by_user_id,granted_at,collections_json,ended_at,end_reason) VALUES('none','cc-ws','cc-p','cc-a','cc-u','2026-12-23T00:00:00Z','[]','2026-12-23T00:00:00Z','withdrawn')`)
	refused(`UPDATE artifact_content_consents SET ended_at='2026-12-23T00:00:00Z' WHERE id='start'`) // without a reason
	exec(`UPDATE artifact_content_consents SET ended_at='2026-12-23T00:00:00Z',end_reason='withdrawn',ended_by_user_id='cc-u' WHERE id='start'`)
	refused(`UPDATE artifact_content_consents SET ended_at=NULL,end_reason=NULL WHERE id='start'`)
	one("cc-u", `SELECT user_id FROM audit_logs WHERE action='artifact.content_access_ended'`)

	for _, end := range []struct{ id, reason, by, back string }{
		{"handed-over", "owner_changed", `UPDATE pages SET owner_user_id='cc-v' WHERE id='cc-p'`, `UPDATE pages SET owner_user_id='cc-u' WHERE id='cc-p'`},
		{"left", "owner_left", `DELETE FROM workspace_members WHERE id='cc-m'`, `INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('cc-m','cc-ws','cc-u','MEMBER')`},
		{"restricted", "owner_left", `UPDATE workspace_members SET access_mode='restricted' WHERE id='cc-m'`, `UPDATE workspace_members SET access_mode='trusted' WHERE id='cc-m'`},
		{"restricted-elsewhere", "owner_left", `UPDATE workspace_members SET access_mode='restricted' WHERE id='cc-n'`, `UPDATE workspace_members SET access_mode='trusted' WHERE id='cc-n'`},
		{"suspended", "owner_left", `UPDATE users SET suspended_at='2026-12-23T00:00:00Z' WHERE id='cc-u'`, `UPDATE users SET suspended_at=NULL WHERE id='cc-u'`},
		{"agent", "agent_removed", `UPDATE agents SET deleted_at='2026-12-23T00:00:00Z' WHERE id='cc-a'`, `UPDATE agents SET deleted_at=NULL WHERE id='cc-a'`},
		{"moved", "agent_moved", `UPDATE agents SET crew_id='cc-crew-2' WHERE id='cc-a'`, `UPDATE agents SET crew_id='cc-crew' WHERE id='cc-a'`},
		{"no-crew", "agent_moved", `UPDATE agents SET crew_id=NULL WHERE id='cc-a'`, `UPDATE agents SET crew_id='cc-crew' WHERE id='cc-a'`},
	} {
		grant(end.id)
		exec(end.by)
		exec(end.back)
		one("0", live)
		one(end.reason, `SELECT end_reason FROM artifact_content_consents WHERE id='`+end.id+`'`)
	}
	one("9", `SELECT count(*) FROM audit_logs WHERE action='artifact.content_access_ended' AND entity_id='cc-p' AND json_extract(metadata,'$.agent_id')='cc-a'`)

	// Leaving another workspace touches nothing here.
	grant("stays")
	exec(`DELETE FROM workspace_members WHERE id='cc-n'`)
	exec(`UPDATE pages SET name='Novak garden' WHERE id='cc-p'`)
	exec(`UPDATE agents SET name='Flora B',crew_id='cc-crew' WHERE id='cc-a'`)
	exec(`UPDATE workspace_members SET role='ADMIN' WHERE id='cc-m'`)
	one("1", live)

	exec(`INSERT INTO artifact_content_requests(id,workspace_id,chat_id,agent_id,human_user_id,run_id,created_at) VALUES('r','cc-ws','cc-chat','cc-a','cc-u','run','2026-12-23T00:00:00Z')`)
	refused(`INSERT INTO artifact_content_requests(id,workspace_id,chat_id,agent_id,human_user_id,run_id,created_at) VALUES('r2','cc-ws','cc-chat','cc-a','cc-u','run','2026-12-23T00:00:00Z')`)
	refused(`UPDATE artifact_content_requests SET state='allowed' WHERE id='r'`)
	exec(`DELETE FROM pages WHERE id='cc-p'`)
	one("0", `SELECT count(*) FROM artifact_content_consents`)
}
