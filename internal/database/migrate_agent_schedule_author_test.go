package database

import (
	"io"
	"log/slog"
	"path/filepath"
	"testing"
)

// The author of an agent's own schedule starts unknown: an upgrade changes
// nothing about a schedule and invents nobody for it, and applying the registry
// again keeps what was recorded since.
func TestAgentScheduleAuthorStartsUnknown(t *testing.T) {
	const version = 20261224110000
	db, err := Open(filepath.Join(t.TempDir(), "author.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx, logger := t.Context(), slog.New(slog.NewTextHandler(io.Discard, nil))
	if err = ensureMigrationsTable(ctx, db.DB); err != nil {
		t.Fatal(err)
	}
	var baseline []migration
	for _, m := range migrations {
		if m.version < version {
			baseline = append(baseline, m)
		}
	}
	exec := func(q string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatal(q, err)
		}
	}
	if err = applyRegistry(ctx, db.DB, baseline, logger); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO workspaces(id,name,slug) VALUES('ws','ws','ws')`)
	exec(`INSERT INTO agents(id,workspace_id,name,slug,schedule_cron,schedule_prompt,schedule_enabled) VALUES('a','ws','A','a','0 9 * * *','Report',1)`)
	exec(`INSERT INTO pipelines(id,workspace_id,slug,name,definition_json,definition_hash) VALUES('p','ws','p','p','{}','h')`)
	exec(`INSERT INTO pipeline_schedules(id,workspace_id,name,target_pipeline_id,cron_expr,creator_kind,creator_user_id,creator_member_id,creator_set_at) VALUES('ps','ws','s','p','0 9 * * *','human','u','m','2026-12-01T00:00:00Z')`)
	count := func(where string) (n int) {
		t.Helper()
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM agents WHERE id='a' AND schedule_cron='0 9 * * *' AND schedule_prompt='Report' AND schedule_enabled=1 AND `+where).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if err = applyRegistry(ctx, db.DB, migrations, logger); err != nil {
		t.Fatal(err)
	}
	if count(`schedule_set_by_user_id IS NULL AND schedule_set_by_member_id IS NULL AND schedule_set_at IS NULL AND schedule_set_config_sha256 IS NULL
 AND webhook_secret_set_by_user_id IS NULL AND webhook_secret_set_by_member_id IS NULL AND webhook_secret_set_at IS NULL AND webhook_secret_set_config_sha256 IS NULL AND persona_revision IS NULL`) != 1 {
		t.Fatal("the upgrade changed the schedule or named an author")
	}
	var definition any
	if err = db.QueryRowContext(ctx, `SELECT creator_setup_sha256 FROM pipeline_schedules WHERE id='ps' AND creator_user_id='u'`).Scan(&definition); err != nil || definition != nil {
		t.Fatalf("an older routine schedule: definition %v %v, want its creator and no definition", definition, err)
	}
	exec(`UPDATE agents SET schedule_set_by_user_id='u',schedule_set_by_member_id='m',schedule_set_at='2026-12-24T12:00:00Z',schedule_set_config_sha256='h',webhook_secret_set_by_user_id='w' WHERE id='a'`)
	if err = applyRegistry(ctx, db.DB, migrations, logger); err != nil {
		t.Fatal(err)
	}
	if count(`schedule_set_by_user_id='u' AND schedule_set_by_member_id='m' AND schedule_set_config_sha256='h' AND webhook_secret_set_by_user_id='w'`) != 1 {
		t.Fatal("applying the registry again lost the author")
	}
}
