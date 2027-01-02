package backup_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"filippo.io/age"

	"github.com/crewship-ai/crewship/internal/backup"
	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/database"
)

// A backup the released rc.5 made comes back whole on this version, and the runs
// that were waiting in it keep what is known about their start: a person and a
// schedule prove where a run came from, an automation of that version does not.
func TestRecoverInstanceBackupOfRC5(t *testing.T) {
	ctx := context.Background()
	key, err := os.Open(filepath.Join("testdata", "compat", "TEST-ONLY-age-identity.txt"))
	if err != nil {
		t.Fatal(err)
	}
	defer key.Close()
	identities, err := age.ParseIdentities(key)
	if err != nil {
		t.Fatal(err)
	}
	bundle := filepath.Join("testdata", "rc5", "instance.tar.zst")
	checked, err := backup.Verify(ctx, bundle)
	if err != nil || !checked.Valid || checked.Manifest.CrewshipVersionAtBackup != "v0.1.0-rc.5" {
		t.Fatalf("verify = %+v, %v", checked, err)
	}
	rep, err := backup.RecoverInstance(ctx, backup.RecoverOptions{BundlePath: bundle, Identities: identities, DataDir: filepath.Join(t.TempDir(), "recovered"), Actor: "test"})
	if err != nil {
		t.Fatalf("RecoverInstance: %v", err)
	}
	if rep.MigrationsApplied == 0 || !rep.RecoveryKit || rep.VaultEnvelopes["v1"] != 3 {
		t.Errorf("migrations %d, kit %v, vault %v", rep.MigrationsApplied, rep.RecoveryKit, rep.VaultEnvelopes)
	}
	// rc.5 itself wrote nine persona versions into the history without content.
	for _, item := range rep.Incomplete {
		if item.Kind != "memory_blob_missing" || item.Count != 9 {
			t.Errorf("incomplete: %+v", item)
		}
	}
	db, err := database.Open("file:" + rep.DatabasePath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	one := func(query string, args ...any) string {
		t.Helper()
		var out string
		if err := db.QueryRowContext(ctx, query, args...).Scan(&out); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
		return out
	}
	if got := one(`PRAGMA integrity_check`); got != "ok" {
		t.Errorf("integrity_check = %s", got)
	}
	if got := one(`SELECT COUNT(*) FROM pragma_foreign_key_check`); got != "0" {
		t.Errorf("%s broken references", got)
	}
	for _, table := range []string{"workspaces", "users", "workspace_members", "crews", "agents", "credentials", "missions", "mission_comments", "mission_activity",
		"pipelines", "pipeline_versions", "pipeline_runs", "pipeline_waitpoints", "pipeline_schedules", "pending_runs", "automations", "pages", "page_panels", "chats", "execution_origins"} {
		var n int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+table).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if want := checked.Manifest.Contents.TableRowCounts[table]; want == 0 || n != want {
			t.Errorf("%s: %d rows, the backup has %d", table, n, want)
		}
	}

	workspace := one(`SELECT id FROM workspaces`)
	for start, known := range map[string]bool{"manual": true, "schedule": true, "automation": false} {
		run := one(`SELECT r.id FROM pipeline_runs r JOIN pipeline_waitpoints w ON w.pipeline_run_id=r.id WHERE r.status='waiting' AND w.status='pending' AND r.triggered_via=?`, start)
		closed, err := chataudience.RunStartedByClosedEvent(ctx, db.DB, workspace, run)
		if err != nil || closed == known {
			t.Errorf("%s: closed event %v, %v", start, closed, err)
		}
		shared, err := chataudience.RoutineRunIsShared(ctx, db.DB, workspace, run)
		if err != nil || shared != known {
			t.Errorf("%s: shared %v, %v", start, shared, err)
		}
		for name, want := range map[string]bool{"admin": true, "manager": true, "member": known, "viewer": known} {
			user := one(`SELECT id FROM users WHERE email=?`, name+"-baseline@crewship.local")
			reads, err := chataudience.CanReadRoutineRun(ctx, db.DB, workspace, run, user)
			if err != nil || reads != want {
				t.Errorf("%s reads the %s run: %v, %v", name, start, reads, err)
			}
			var withheld int
			args := append([]any{run}, chataudience.JournalTextWithheldArgs(user)...)
			if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM journal_entries WHERE trace_id=? AND `+chataudience.JournalTextWithheldSQL, args...).Scan(&withheld); err != nil {
				t.Fatal(err)
			}
			if (withheld == 0) != want {
				t.Errorf("%s gets %d entries of the %s run without their text", name, withheld, start)
			}
		}
	}
}
