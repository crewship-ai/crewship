package retention

import (
	"context"
	"testing"

	"github.com/crewship-ai/crewship/internal/database"
)

// The restore of a snapshot cannot import this package, so its list of windows
// is compared here with the one the server uses.
func TestRestoreSnapshotKnowsEveryWindow(t *testing.T) {
	defaults := ProductDefaults()
	if len(database.RetentionWindows) != len(Keys) {
		t.Fatalf("the restore knows %d windows, the server has %d", len(database.RetentionWindows), len(Keys))
	}
	for _, window := range database.RetentionWindows {
		days, ok := defaults[Key(window.Key)]
		if !ok {
			t.Errorf("%s is not a window of the server", window.Key)
		} else if want := days; (want == nil && window.Now != 0) || (want != nil && *want != window.Now) {
			t.Errorf("%s: the restore uses %d days, the server %v", window.Key, window.Now, val(want))
		}
	}
	db := newDB(t)
	exec(t, db, `UPDATE workspaces SET run_retention_days=0,approvals_retention_days=0,credential_audit_retention_days=0,audit_log_retention_days=0,page_retention_days=0,memory_config='{"versions_retention_days":0}'`)
	loaded, err := Load(context.Background(), db, "ws1")
	if err != nil {
		t.Fatal(err)
	}
	read, err := database.WorkspaceRetention(db, "ws1")
	if err != nil {
		t.Fatal(err)
	}
	for key, days := range loaded {
		if want := days; (want == nil) != (read[string(key)] == 0) || (want != nil && *want != read[string(key)]) {
			t.Errorf("%s set to zero: the restore reads %d days, the server %v", key, read[string(key)], val(want))
		}
	}
}
