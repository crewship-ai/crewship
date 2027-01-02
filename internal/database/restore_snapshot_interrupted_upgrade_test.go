package database

import (
	"log/slog"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// upgradeSteps are the migrations between rc.5 and this version that run before
// the server starts.
func upgradeSteps() []migration {
	var steps []migration
	for _, m := range migrations {
		if m.version > rc5Version && !m.postDeploy {
			steps = append(steps, m)
		}
	}
	return steps
}

// A migration that fails in the middle of an upgrade leaves the steps before it
// applied and its own work undone. Nobody's access changed, so the way back to
// the snapshot is open.
func TestRestoreSnapshotAfterAnInterruptedUpgrade(t *testing.T) {
	log := slog.New(slog.DiscardHandler)
	db, path := upgradeFixture(t)
	mustExec(t, db.DB, accessSeed)
	require.NoError(t, SnapshotBeforeMigrate(t.Context(), db, log))
	snapshots, err := ListSnapshots(path)
	require.NoError(t, err)
	require.Len(t, snapshots, 1)
	require.NoError(t, captureUpgradeChoices(t.Context(), db.DB))

	steps := upgradeSteps()
	require.Greater(t, len(steps), 10)
	done := steps[:len(steps)/2]
	last := done[len(done)-1].version
	broken := migration{version: last + 1, name: "breaks_in_the_middle", sql: `
		CREATE TABLE half_done(id TEXT);
		UPDATE users SET email='half-'||email;
		DELETE FROM workspace_members;
		INSERT INTO there_is_no_such_table VALUES(1);`}
	applied, err := applyRegistryCount(t.Context(), db.DB, append(append([]migration{}, done...), broken), log)
	require.ErrorContains(t, err, "breaks_in_the_middle")
	require.Equal(t, len(done), applied)
	require.Equal(t, last, upgradeInt(t, db.DB, `SELECT max(version) FROM _migrations`), "the upgrade did not stop in the middle")
	require.Zero(t, upgradeInt(t, db.DB, `SELECT count(*) FROM sqlite_master WHERE name='half_done'`))
	require.NoError(t, db.Close())

	tokens, err := RestoreSnapshotTokens(path, snapshots[0].Path)
	require.NoError(t, err)
	require.Equal(t, SnapshotCLITokens{Kept: 1}, tokens)

	restored, err := Open("file:" + path)
	require.NoError(t, err)
	defer restored.Close()
	require.Equal(t, rc5Version, upgradeInt(t, restored.DB, `SELECT max(version) FROM _migrations`))
	require.Equal(t, 2, upgradeInt(t, restored.DB, `SELECT count(*) FROM workspace_members`))

	// The same half-upgraded database, but a member was removed in the meantime.
	stopped, stoppedPath := upgradeFixture(t)
	mustExec(t, stopped.DB, accessSeed)
	require.NoError(t, SnapshotBeforeMigrate(t.Context(), stopped, log))
	require.NoError(t, captureUpgradeChoices(t.Context(), stopped.DB))
	_, err = applyRegistryCount(t.Context(), stopped.DB, append(append([]migration{}, done...), broken), log)
	require.Error(t, err)
	mustExec(t, stopped.DB, `DELETE FROM workspace_members WHERE id='m2'`)
	require.NoError(t, stopped.Close())
	snapshots, err = ListSnapshots(stoppedPath)
	require.NoError(t, err)
	require.ErrorContains(t, RestoreSnapshot(stoppedPath, snapshots[0].Path), "would bring back access")
}

// Wherever the upgrade from rc.5 stops, its database can be compared, and the
// upgrade itself changed nobody's access. The one exception is on purpose: it
// clears the default connector of Composio. Only the record of a finished
// upgrade lets a restore keep that (TestRestoreSnapshotKeepsComposioOff). This
// database went step by step and has none, so there a restore has to stop.
func TestEveryUpgradeStepKeepsAccessComparable(t *testing.T) {
	log := slog.New(slog.DiscardHandler)
	db, path := upgradeFixture(t)
	mustExec(t, db.DB, accessSeed)
	var skipped []string
	for _, statement := range strings.Split(resourceSeed, ";\n") {
		_, err := db.Exec(statement)
		if err != nil && (strings.Contains(err.Error(), "no such table") || strings.Contains(err.Error(), "no column named") || strings.Contains(err.Error(), "FOREIGN KEY")) {
			table, _, _ := strings.Cut(strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(statement), "INSERT INTO ")), "(")
			skipped = append(skipped, table)
			continue
		}
		require.NoError(t, err, statement)
	}
	require.ElementsMatch(t, []string{
		// rc.5 does not have these yet.
		"routine_version_approvals", "artifact_content_consents", "craft_agent_created_documents", "chat_attachment_documents", "page_rule_authors",
		// These need a published page or an issue around them.
		"mission_comments", "page_project_live", "artifact_library_publications", "artifact_data_collections", "artifact_data_documents",
	}, skipped)
	// What the upgrade gives by itself. It goes away with the restore.
	given := []string{
		`skill of an agent "crewship-craft for agent"`,
		`approved version of a routine "routine version 1"`,
	}
	snapshot := path + tokenSnapshotSuffix
	require.NoError(t, snapshotDatabase(t.Context(), db.DB, snapshot))
	require.NoError(t, captureUpgradeChoices(t.Context(), db.DB))
	for _, step := range upgradeSteps() {
		_, err := applyRegistryCount(t.Context(), db.DB, []migration{step}, log)
		require.NoError(t, err)
		access, err := CompareSnapshotAccess(path, snapshot)
		require.NoError(t, err, "after %s", step.name)
		var returns []string
		if step.version >= composioOwnKeysVersion {
			returns = []string{`Composio key "team" changes back: default user`}
		}
		require.Equal(t, returns, access.Returns, "after %s", step.name)
		require.Subset(t, given, access.Lost, "after %s", step.name)
	}
}
