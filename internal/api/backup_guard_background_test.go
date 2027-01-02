package api

import (
	"context"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/backup"
)

// A run can outlive the dispatcher that started it: a shutdown that cannot
// confirm the stop does not wait for the run to return. Such a run holds the
// process-wide backup guard, so the test server waits for its own runs before
// the next test starts, and a backup of another workspace never meets them.
func TestVerticalRig_WaitsForARunThatHoldsTheBackupGuard(t *testing.T) {
	var ws string
	t.Run("run that returns late", func(t *testing.T) {
		rig := newVerticalRig(t)
		ws = rig.wsID
		release, err := refuseIfBackupInProgress(context.Background(), rig.db, ws)
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			time.Sleep(300 * time.Millisecond)
			release()
		}()
	})
	if ws == "test-workspace-id" {
		t.Fatal("the server shares its workspace id with every other test")
	}
	release, err := backup.DefaultGuard().BeginBackup(ws)
	if err != nil {
		t.Fatalf("a run of the finished test still holds the guard: %v", err)
	}
	release()
}
