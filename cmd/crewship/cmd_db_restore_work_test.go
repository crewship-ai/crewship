//go:build !clionly

package main

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/crewship-ai/crewship/internal/database"
)

func TestRestoreSnapshotSaysWhatBecomesOfWork(t *testing.T) {
	work := database.SnapshotWork{
		Stopped: []string{"routine run: 2"}, Resend: []string{"queued chat message: 1"},
		Held: []string{"delayed routine run: 3"}, Holds: []string{"queue", "webhooks"},
	}
	before := snapshotWorkBefore(work)
	for _, want := range []string{"ends for good", "routine run: 2", "send them again", "queued chat message: 1", "delayed routine run: 3", "on hold: queue, webhooks", "WARNING"} {
		require.Contains(t, before, want)
	}
	after := snapshotWorkAfter(work)
	for _, want := range []string{"holds list", "holds resume queue", "holds resume webhooks", "every hold at once", "\"unknown\""} {
		require.Contains(t, after, want)
	}
	require.NotContains(t, after, "holds resume all")

	work.Holds = []string{"all", "queue"}
	require.Contains(t, snapshotWorkAfter(work), "holds resume all")

	services := database.SnapshotWork{Services: []database.SnapshotService{{Workspace: "Team", Crew: "crew", Name: "db", Reason: "stopped by a person"}}}
	for _, text := range []string{snapshotWorkBefore(services), snapshotWorkAfter(services)} {
		require.Contains(t, text, "db of crew crew in Team: stopped by a person")
	}
	require.Contains(t, snapshotWorkAfter(services), "crewship crew service-state <crew> <service> running <version>")

	backups := database.SnapshotWork{Backups: []string{"Nightly: switched off by a person"}}
	for _, text := range []string{snapshotWorkBefore(backups), snapshotWorkAfter(backups)} {
		require.Contains(t, text, "Nightly: switched off by a person")
	}

	schedules := database.SnapshotWork{Schedules: []string{"Weekly: changed since the snapshot"}}
	for _, text := range []string{snapshotWorkBefore(schedules), snapshotWorkAfter(schedules)} {
		require.Contains(t, text, "Weekly: changed since the snapshot")
	}
	listed := snapshotWorkBefore(database.SnapshotWork{Skipped: []string{"Nightly at three"}, Agents: []string{"scout"}})
	require.Contains(t, listed, "The run itself may not have happened:\n  - Nightly at three")
	require.Contains(t, listed, "with those of the snapshot:\n  - scout")

	require.Empty(t, snapshotWorkBefore(database.SnapshotWork{}))
	require.Empty(t, snapshotWorkAfter(database.SnapshotWork{}))
}
