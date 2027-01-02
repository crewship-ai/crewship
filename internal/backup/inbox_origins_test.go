package backup_test

import (
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/backup"
)

// A bundle can come from anywhere, so it cannot say who reads an Inbox item.
func TestRestoreLeavesOutInboxOrigins(t *testing.T) {
	source := openMigratedDB(t)
	workspaceID := seedWorkspace(t, source)
	for id, key := range map[string]string{"plain": "run_origin", "escaped": `run\u005forigin`} {
		if _, err := source.Exec(`INSERT INTO inbox_items(id,workspace_id,kind,source_id,title,payload_json) VALUES(?,?,'message',?,?,?)`,
			"item-"+id, workspaceID, "gone-"+id+":tell", id, `{"subkind":"routine_update","pipeline_run_id":"gone-`+id+`","`+key+`":{"run":"gone-`+id+`","shared":true}}`); err != nil {
			t.Fatal(err)
		}
	}
	const passphrase = "inbox-origins-pass-123"
	actor := backup.Actor{UserID: "u_admin", Email: "admin@e2e.test", Role: "ADMIN"}
	created, err := backup.CreateBackup(t.Context(), source, backup.CreateOptions{
		Scope: backup.ScopeWorkspace, WorkspaceID: workspaceID, OutputDir: t.TempDir(), Actor: actor, Passphrase: passphrase,
	})
	if err != nil {
		t.Fatal(err)
	}
	for name, as := range map[string]string{"same workspace": "", "copy": "origins-copy"} {
		t.Run(name, func(t *testing.T) {
			target := openMigratedDB(t)
			if _, err := backup.RestoreConfirmed(t.Context(), target, backup.RestoreOptions{Path: created.Path, Passphrase: passphrase, Actor: actor, AsWorkspace: as}); err != nil {
				t.Fatal(err)
			}
			rows, err := target.Query(`SELECT title, payload_json, json_extract(payload_json,'$.run_origin') IS NOT NULL FROM inbox_items`)
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			n := 0
			for rows.Next() {
				var title, payload string
				var set bool
				if err := rows.Scan(&title, &payload, &set); err != nil {
					t.Fatal(err)
				}
				n++
				if set || !strings.Contains(payload, `"routine_update"`) {
					t.Errorf("restored %s with %s", title, payload)
				}
			}
			if err := rows.Err(); err != nil || n != 2 {
				t.Errorf("restored %d items, %v", n, err)
			}
		})
	}
}
