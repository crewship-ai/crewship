package database

import (
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const backupPlanSeed = `INSERT INTO backup_plans(id,name,preset,scope,cadence,next_run_at) VALUES('b1','Nightly','complete','instance','daily','2026-12-01T03:00:00Z');`

func TestRestoreSnapshotSwitchesOffChangedBackupPlans(t *testing.T) {
	copies := seededAccessCopies(t, backupPlanSeed)
	const changed = "Nightly: its time, content, destination or what it keeps changed since the snapshot"
	for _, tc := range []struct{ name, live, old, want, row string }{
		{"unchanged", ``, ``, "", "1 2026-12-01T03:00:00Z"},
		{"ran since, and has another name", `UPDATE backup_plans SET name='Night',next_run_at='2026-12-28T03:00:00Z',last_run_at='2026-12-27T03:00:00Z',updated_at='2026-12-27T03:00:00Z'`, ``, "", "1 2026-12-28T03:00:00.000000000Z"},
		{"another time", `UPDATE backup_plans SET time_of_day='04:00'`, ``, changed, "0 -"},
		{"switched off", `UPDATE backup_plans SET enabled=0`, ``, "Nightly: switched off by a person", "0 -"},
		{"deleted", `DELETE FROM backup_plans`, ``, "Nightly: deleted since the snapshot", "0 -"},
		{"another destination", `UPDATE backup_plans SET destinations='["local","d2"]'`, ``, changed, "0 -"},
		{"another scope", `UPDATE backup_plans SET scope='workspaces',workspace_ids='["w1"]'`, ``, changed, "0 -"},
		{"another content", `UPDATE backup_plans SET contents='["files"]'`, ``, changed, "0 -"},
		{"keeps more", `UPDATE backup_plans SET keep_daily=30`, ``, changed, "0 -"},
		{"another cadence", `UPDATE backup_plans SET cadence='weekly'`, ``, changed, "0 -"},
		{"another weekday", `UPDATE backup_plans SET weekday=3`, ``, changed, "0 -"},
		{"another monthday", `UPDATE backup_plans SET monthday=3`, ``, changed, "0 -"},
		{"another cron_expr", `UPDATE backup_plans SET cron_expr='0 * * * *'`, ``, changed, "0 -"},
		{"another timezone", `UPDATE backup_plans SET timezone='Europe/Prague'`, ``, changed, "0 -"},
		{"another preset", `UPDATE backup_plans SET preset='custom'`, ``, changed, "0 -"},
		{"another env_mode", `UPDATE backup_plans SET env_mode='complete'`, ``, changed, "0 -"},
		{"another env_cadence", `UPDATE backup_plans SET env_cadence='every'`, ``, changed, "0 -"},
		{"another recipient_ids", `UPDATE backup_plans SET recipient_ids='["k"]'`, ``, changed, "0 -"},
		{"another keep_min", `UPDATE backup_plans SET keep_min=9`, ``, changed, "0 -"},
		{"another keep_weekly", `UPDATE backup_plans SET keep_weekly=9`, ``, changed, "0 -"},
		{"another keep_monthly", `UPDATE backup_plans SET keep_monthly=9`, ``, changed, "0 -"},
		{"another busy_wait_minutes", `UPDATE backup_plans SET busy_wait_minutes=9`, ``, changed, "0 -"},
		{"another busy_retry_minutes", `UPDATE backup_plans SET busy_retry_minutes=9`, ``, changed, "0 -"},
		{"another hold_cap_minutes", `UPDATE backup_plans SET hold_cap_minutes=9`, ``, changed, "0 -"},
		{"another stale_alert_hours", `UPDATE backup_plans SET stale_alert_hours=9`, ``, changed, "0 -"},
		{"off in the snapshot", ``, `UPDATE backup_plans SET enabled=0`, "", "0 2026-12-01T03:00:00Z"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dbPath, snapshot := copies(t)
			if tc.live != "" {
				execAt(t, dbPath, tc.live)
			}
			if tc.old != "" {
				execAt(t, snapshot, tc.old)
			}
			access, err := CompareSnapshotAccess(dbPath, snapshot)
			require.NoError(t, err)
			require.Equal(t, tc.want, strings.Join(access.Work.Backups, ";"))
			result, err := RestoreSnapshotReport(dbPath, snapshot)
			require.NoError(t, err)
			require.Equal(t, access.Work.Backups, result.Work.Backups)
			require.Equal(t, tc.row, column(t, dbPath, `SELECT enabled||' '||COALESCE(next_run_at,'-') FROM backup_plans`))
			record, err := os.ReadFile(result.Record)
			require.NoError(t, err)
			require.Contains(t, string(record), tc.want)
		})
	}
	dbPath, snapshot := copies(t)
	execAt(t, dbPath, `UPDATE backup_plans SET enabled=0`)
	execAt(t, snapshot, `CREATE TRIGGER again AFTER UPDATE OF enabled ON backup_plans WHEN NEW.enabled=0 BEGIN UPDATE backup_plans SET enabled=1 WHERE id=NEW.id; END`)
	_, err := RestoreSnapshotReport(dbPath, snapshot)
	require.ErrorContains(t, err, "would still run")
	require.Equal(t, "0", column(t, dbPath, `SELECT enabled FROM backup_plans`))
}

func TestRestoreSnapshotPointsOutSwitchedFeatures(t *testing.T) {
	dbPath, snapshot := accessFixture(t)
	const flags = `INSERT INTO feature_flags(id,key,enabled) VALUES('f1','same',1),('f2','switched',1);`
	execAt(t, dbPath, flags+`UPDATE feature_flags SET enabled=0 WHERE id='f2'; INSERT INTO craft_application_settings(subject,desired,updated_at) VALUES('sheetcraft','disabled','2026-12-27T00:00:00Z')`)
	execAt(t, snapshot, flags)
	access, err := CompareSnapshotAccess(dbPath, snapshot)
	require.NoError(t, err)
	require.Empty(t, access.Returns)
	require.Contains(t, strings.Join(access.Notes, "\n"), "Check them after the restore: sheetcraft, switched.")
}
