package testutil

import (
	"database/sql"
	"testing"
	"time"
)

// rc5BackupMade is when rc.5 wrote internal/backup/testdata/rc5.
var rc5BackupMade = time.Date(2026, 12, 27, 1, 39, 30, 0, time.UTC)

// RenewRC5Backup moves every date that lies ahead in the restored rc.5 backup
// by the time that passed since it was made. The backup stays as rc.5 wrote it,
// so without this an approval in it that waits a day has expired.
func RenewRC5Backup(t testing.TB, db *sql.DB) {
	t.Helper()
	passed := int64(time.Since(rc5BackupMade).Seconds())
	for _, at := range []struct{ table, column string }{
		{"pipeline_waitpoints", "timeout_at"}, {"pipeline_schedules", "next_run_at"},
		{"user_sessions", "expires_at"}, {"pipeline_run_idempotency", "expires_at"},
	} {
		result, err := db.Exec(`UPDATE `+at.table+` SET `+at.column+`=strftime('%Y-%m-%dT%H:%M:%fZ',`+at.column+`,?||' seconds') WHERE julianday(`+at.column+`)>julianday(?)`,
			passed, rc5BackupMade.Format(time.RFC3339))
		if err != nil {
			t.Fatalf("renew %s.%s: %v", at.table, at.column, err)
		}
		if n, err := result.RowsAffected(); err != nil || (n == 0 && at.table == "pipeline_waitpoints") {
			t.Fatalf("renew %s.%s: %d rows, %v", at.table, at.column, n, err)
		}
	}
}
