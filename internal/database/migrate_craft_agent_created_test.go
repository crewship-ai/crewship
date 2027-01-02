package database

import (
	"io"
	"log/slog"
	"path/filepath"
	"testing"
)

// The upgrade keeps a create limit an administrator chose and raises the
// earlier default.
func TestChatRunCreateCapMigrationOnAnInstallationWithData(t *testing.T) {
	db, err := Open("file:" + filepath.Join(t.TempDir(), "cap.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := t.Context()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	if err := applyMigrationsUpTo(ctx, db.DB, 20261224080000-1, logger); err != nil {
		t.Fatal(err)
	}
	// previous is the limit before the administrator's last change, 0 for none.
	for ws, c := range map[string]struct{ limit, previous int }{"default": {3, 0}, "seven": {7, 0}, "chose-3": {3, 10}, "saved-3": {3, 3}} {
		for _, q := range []struct {
			sql  string
			args []any
		}{
			{`INSERT INTO workspaces(id,name,slug) VALUES(?1,?1,?1)`, []any{ws}},
			{`INSERT INTO workspace_artifact_creation_policy(workspace_id,enabled,version,updated_at,chat_run_create_limit) VALUES(?,1,1,'2026-12-20T00:00:00Z',?)`, []any{ws, c.limit}},
			{`INSERT INTO audit_logs(id,workspace_id,action,entity_type,metadata) SELECT 'a-'||?1,?1,'workspace.artifact_creation_policy.update','workspace',
 json_object('previous',json_object('limits',json_object('chat_run_create_limit',?2)),'current',json_object('limits',json_object('chat_run_create_limit',?3))) WHERE ?2<>0`, []any{ws, c.previous, c.limit}},
		} {
			if _, err := db.ExecContext(ctx, q.sql, q.args...); err != nil {
				t.Fatalf("%v\n%s", err, q.sql)
			}
		}
	}
	for range 2 { // a restart applies nothing twice
		// Exercise the shipped migration before the later preservation step.
		if err := MigrateBefore(ctx, db.DB, logger, "preserve_rc5_choices"); err != nil {
			t.Fatalf("upgrade: %v", err)
		}
	}
	for ws, want := range map[string]int{"default": 200, "seven": 7, "chose-3": 3, "saved-3": 200} {
		var got int
		if err := db.QueryRowContext(ctx, `SELECT COALESCE(chat_run_create_cap,200) FROM workspace_artifact_creation_policy WHERE workspace_id=?`, ws).Scan(&got); err != nil || got != want {
			t.Errorf("%s: %d %v, want %d", ws, got, err, want)
		}
	}
}
