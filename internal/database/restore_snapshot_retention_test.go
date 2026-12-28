package database

import (
	"database/sql"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// retentionSet writes a window as the server stores it; NULL is not set.
func retentionSet(window retentionWindow, value string) string {
	switch {
	case window.inJSON:
		if value == "NULL" {
			return `UPDATE workspaces SET memory_config='{"other":[1,{"a":null}],"big":12345678901234567890}';`
		}
		return `UPDATE workspaces SET memory_config='{"other":[1,{"a":null}],"versions_retention_days":` + value + `,"big":12345678901234567890}';`
	case window.column != "":
		return `UPDATE workspaces SET ` + window.column + `=` + value + `;`
	default:
		return `INSERT INTO retention_settings(workspace_id,key,days) VALUES('w1','` + window.Key + `',` + value + `);`
	}
}

func TestRestoreSnapshotKeepsTheLongerRetention(t *testing.T) {
	original, originalSnapshot := accessFixture(t)
	type side struct {
		set  string
		days int // what the version makes of it
	}
	for _, window := range RetentionWindows {
		sides := []side{{"30", 30}, {"200", 200}, {"NULL", window.Now}}
		if window.column != "" {
			zero := window.Now
			if window.zero {
				zero = 0
			}
			sides = append(sides, side{"0", zero})
		} else {
			sides = append(sides, side{"", 0}) // no row
		}
		for _, today := range sides {
			for _, old := range sides {
				t.Run(fmt.Sprintf("%s/%s-%s", window.Key, today.set, old.set), func(t *testing.T) {
					dbPath, snapshot := copyFixture(t, original, originalSnapshot)
					if today.set != "" {
						execAt(t, dbPath, retentionSet(window, today.set))
					}
					if old.set != "" {
						execAt(t, snapshot, retentionSet(window, old.set))
					}
					want := longerRetention(today.days, old.days)
					access, err := CompareSnapshotAccess(dbPath, snapshot)
					require.NoError(t, err)
					require.Empty(t, access.Returns)
					if today.days == old.days {
						require.Empty(t, access.Work.Retention)
					} else {
						require.Equal(t, []SnapshotRetention{{Workspace: "Team (team)", Data: window.data, Today: today.days, Snapshot: old.days, Restored: want}}, access.Work.Retention)
					}
					result, err := RestoreSnapshotReport(dbPath, snapshot)
					require.NoError(t, err)
					require.Equal(t, access.Work.Retention, result.Work.Retention)

					restored := openAt(t, dbPath)
					all, _, err := readRetention(restored, true)
					require.NoError(t, err)
					for _, other := range RetentionWindows {
						if other.Key == window.Key {
							require.Equal(t, want, all["w1"].days[other.Key])
						} else {
							require.Equal(t, other.RC5, all["w1"].days[other.Key], other.Key)
						}
					}
					if window.inJSON {
						require.Equal(t, `[1,{"a":null}] 12345678901234567890`, column(t, dbPath, `SELECT memory_config->'$.other'||' '||(memory_config->'$.big') FROM workspaces`))
					}
				})
			}
		}
	}
}

func TestRestoreSnapshotStopsWhenRetentionCannotBeKept(t *testing.T) {
	original, originalSnapshot := accessFixture(t)
	for name, tc := range map[string]struct{ now, old, want string }{
		"no document to write to":        {`UPDATE workspaces SET memory_config='{"versions_retention_days":90}'`, `UPDATE workspaces SET memory_config='[1]'`, "Memory version history would still be shorter"},
		"document that is damaged":       {`UPDATE workspaces SET memory_config='{"versions_retention_days":90}'`, `UPDATE workspaces SET memory_config='{"a"'`, "Memory version history"},
		"more days than a server counts": {`UPDATE workspaces SET run_retention_days=200000`, ``, "cannot count that far"},
		"different times over the limit": {`UPDATE workspaces SET run_retention_days=200000`, `UPDATE workspaces SET run_retention_days=300000`, "cannot count that far"},
		"version without the setting":    {`UPDATE workspaces SET approvals_retention_days=365`, `ALTER TABLE workspaces DROP COLUMN approvals_retention_days`, "cannot keep Approvals in Team (team) as long as today"},
		"setting that does not change":   {`UPDATE workspaces SET audit_log_retention_days=0`, `UPDATE workspaces SET audit_log_retention_days=9; CREATE TRIGGER again AFTER UPDATE OF audit_log_retention_days ON workspaces WHEN NEW.audit_log_retention_days=0 BEGIN UPDATE workspaces SET audit_log_retention_days=9 WHERE id=NEW.id; END`, "Audit log would still be shorter"},
	} {
		t.Run(name, func(t *testing.T) {
			dbPath, snapshot := copyFixture(t, original, originalSnapshot)
			execAt(t, dbPath, tc.now)
			if tc.old != "" {
				execAt(t, snapshot, tc.old)
			}
			before, err := os.ReadFile(dbPath)
			require.NoError(t, err)
			_, err = RestoreSnapshotReport(dbPath, snapshot)
			require.ErrorContains(t, err, tc.want)
			after, err := os.ReadFile(dbPath)
			require.NoError(t, err)
			require.Equal(t, before, after)
		})
	}
}

func TestRestoreSnapshotRecordsRetention(t *testing.T) {
	dbPath, snapshot := accessFixture(t)
	execAt(t, snapshot, `UPDATE workspaces SET run_retention_days=400`)
	result, err := RestoreSnapshotReport(dbPath, snapshot)
	require.NoError(t, err)
	record, err := os.ReadFile(result.Record)
	require.NoError(t, err)
	require.Contains(t, strings.Join(strings.Fields(string(record)), ""), `"days_today":90,"days_in_snapshot":400,"days_restored":400`)
}

func openAt(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return db
}
