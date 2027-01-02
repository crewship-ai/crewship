package database

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// upgradedChats is an upgrade from the released version with chats that adding
// people had closed, and one ordinary group.
func upgradedChats(t *testing.T, before string, closed ...string) (r *attemptRig, snapshot string) {
	t.Helper()
	key := jsonText(append([]string{before}, closed...))
	made, ok := chatUpgrades[key]
	if !ok {
		r, snapshot := upgradeChats(t, before, closed...)
		require.NoError(t, r.db.Close())
		made = filepath.Join(templateDir, "chats-"+strconv.Itoa(len(chatUpgrades)))
		require.NoError(t, os.CopyFS(made, os.DirFS(filepath.Dir(r.path))))
		chatUpgrades[key], chatSnapshots[key] = made, filepath.Base(snapshot)
	}
	dir := t.TempDir()
	require.NoError(t, os.CopyFS(dir, os.DirFS(made)))
	r = &attemptRig{t: t, path: filepath.Join(dir, "source.db")}
	r.reopen()
	return r, filepath.Join(dir, chatSnapshots[key])
}

// Every test gets its own copy of the finished upgrade: running the upgrade
// again for each of them took most of the time of this package. None of these
// tests is parallel.
var chatUpgrades, chatSnapshots = map[string]string{}, map[string]string{}

func upgradeChats(t *testing.T, before string, closed ...string) (r *attemptRig, snapshot string) {
	t.Helper()
	r = newAttemptRig(t)
	g := groupChats{t, r.db.DB}
	g.exec(`INSERT INTO workspaces(id,name,slug) VALUES('ws','Workspace','ws')`)
	g.exec(`INSERT INTO agents(id,workspace_id,name,slug) VALUES('agent','ws','Agent','agent')`)
	for _, user := range []string{"author", "colleague", "second"} {
		g.exec(`INSERT INTO users(id,email) VALUES(?,?)`, user, user+"@example.test")
		g.exec(`INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES(?,'ws',?,'MEMBER')`, "wm-"+user, user)
	}
	g.chat("ordinary")
	g.addPeople("ordinary")
	for _, chat := range closed {
		g.chat(chat)
		g.consent(chat)
		g.addPeople(chat)
	}
	if before != "" {
		g.exec(before)
	}
	require.NoError(t, r.protect())
	snapshot = r.snapshots()[0].Path
	r.finish()
	return r, snapshot
}

const chatPeopleNow = `SELECT c.id||' '||c.visibility||' '||(SELECT group_concat(user_id||' '||role||' '||joined_at,', ') FROM (SELECT * FROM chat_participants p WHERE p.chat_id=c.id ORDER BY user_id)) FROM chats c WHERE c.id IN ('closed','ordinary') ORDER BY c.id`

func TestRestoreSnapshotKeepsRepairedChatsPrivate(t *testing.T) {
	r, snapshot := upgradedChats(t, "", "closed")
	g := groupChats{t, r.db.DB}
	upgraded := g.rows(chatPeopleNow)
	require.Contains(t, upgraded, "closed private author owner 2026-11-02T08:15:00.000Z\n")
	digest, err := fileDigest(snapshot)
	require.NoError(t, err)
	require.NoError(t, r.db.Close())

	access, err := CompareSnapshotAccess(r.path, snapshot)
	require.NoError(t, err)
	require.Empty(t, access.Returns)
	require.Equal(t, SnapshotChats{Chats: []string{"closed"}, People: 2}, access.Chats)
	restored, err := RestoreSnapshotReport(r.path, snapshot)
	require.NoError(t, err)
	require.Equal(t, access.Chats, restored.Chats)
	now, err := fileDigest(snapshot)
	require.NoError(t, err)
	require.Equal(t, digest, now, "the snapshot itself never changes")

	r.reopen()
	g = groupChats{t, r.db.DB}
	require.Equal(t, rc5Version, upgradeInt(t, r.db.DB, `SELECT max(version) FROM _migrations`))
	require.Equal(t, upgraded, g.rows(chatPeopleNow), "the ordinary group stays as it was")
	require.True(t, g.reads("closed", "author"))
	require.False(t, g.reads("closed", "colleague"))

	// The next upgrade has nothing left to repair.
	require.NoError(t, r.protect())
	r.finish()
	require.Equal(t, "0|0\n", g.rows(`SELECT repaired_count,left_closed_count FROM private_artifact_chat_repair_runs`))
	require.Equal(t, upgraded, g.rows(chatPeopleNow))
}

// Whatever does not fit the record of the repair stops the restore.
func TestRestoreSnapshotStopsAtAnUnclearChatRepair(t *testing.T) {
	const noFK = `PRAGMA foreign_keys=OFF; `
	for name, tc := range map[string]struct {
		before, today, snapshot string
		also                    []string
		want                    string
	}{
		"group again":              {today: `UPDATE chats SET visibility='group' WHERE id='closed'`, want: "in the current database it is not a private chat"},
		"somebody was added":       {today: `INSERT INTO chat_participants(chat_id,user_id) VALUES('closed','second')`, want: "the people in the current database"},
		"author left it":           {today: `DELETE FROM chat_participants WHERE chat_id='closed'`, want: "its author has another place"},
		"author has another role":  {today: `UPDATE chat_participants SET role='member' WHERE chat_id='closed'`, want: "its author has another place"},
		"origin is gone":           {today: noFK + `DELETE FROM conversation_messages WHERE session_id='closed'`, want: "in the current database it is not"},
		"a person was erased":      {today: `DELETE FROM private_artifact_chat_repair_people WHERE user_id='second'`, want: "may have been erased"},
		"no binding":               {today: `UPDATE _upgrade_attempts SET chat_repair=''`, want: "no record of an upgrade"},
		"another repair":           {today: `UPDATE _upgrade_attempts SET chat_repair=replace(chat_repair,'"repaired":1','"repaired":2')`, want: "no record of an upgrade"},
		"no upgrade record at all": {today: `DROP TABLE _upgrade_attempts`, want: "no record of an upgrade"},
		"killed before the end":    {today: `UPDATE _upgrade_attempts SET state='converting'`, want: "let it finish the upgrade"},
		"two summaries":            {today: `INSERT INTO private_artifact_chat_repair_runs(repair_id,migration_version,source,repaired_count,left_closed_count) SELECT lower(hex(randomblob(16))),migration_version,source,0,0 FROM private_artifact_chat_repair_runs`, want: "2 summaries"},
		"an import is no proof":    {today: noFK + `INSERT INTO private_artifact_chat_repair_runs(repair_id,migration_version,source,repaired_count,left_closed_count) SELECT lower(hex(randomblob(16))),migration_version,'import',5,0 FROM private_artifact_chat_repair_runs; UPDATE _upgrade_attempts SET chat_repair=''`, want: "no record of an upgrade"},
		"another role before":      {snapshot: `UPDATE chat_participants SET role='owner' WHERE chat_id='closed' AND user_id='colleague'`, want: "the people in the snapshot"},
		"joined at another time":   {snapshot: `UPDATE chat_participants SET joined_at='2026-11-03T00:00:00.000Z' WHERE chat_id='closed' AND user_id='colleague'`, want: "the people in the snapshot"},
		"one person more before":   {snapshot: `INSERT INTO chat_participants(chat_id,user_id) VALUES('closed','u1')`, want: "the people in the snapshot"},
		"not a group before":       {snapshot: `UPDATE chats SET visibility='private' WHERE id='closed'`, want: "the snapshot has 0 closed one(s)"},
		"one more closed before":   {snapshot: `UPDATE chats SET private_artifact_author_user_id='author' WHERE id='ordinary'`, want: "the snapshot has 2 closed one(s)"},
		"one of two records left":  {also: []string{"another"}, today: `DELETE FROM private_artifact_chat_repairs WHERE chat_id='another'`, want: "there is no record of what the upgrade did with it"},
		"the only chat is gone":    {today: `PRAGMA foreign_keys=ON; DELETE FROM chats WHERE id='closed'`, want: "1 chat(s) that the upgrade made private again are not in the current database"},
		"one of two chats is gone": {also: []string{"another"}, today: `PRAGMA foreign_keys=ON; DELETE FROM chats WHERE id='another'`, want: "1 chat(s) that the upgrade made private again are not in the current database"},
		"the only record is gone":  {today: `DELETE FROM private_artifact_chat_repairs`, want: "there is no record of what the upgrade did with it"},
		"a person without account": {before: noFK + `INSERT INTO chat_participants(chat_id,user_id) VALUES('closed','nobody')`, want: "3 person(s) were left out and the record names 2"},
	} {
		t.Run(name, func(t *testing.T) {
			r, snapshot := upgradedChats(t, tc.before, append(tc.also, "closed")...)
			require.NoError(t, r.db.Close())
			if tc.today != "" {
				execAt(t, r.path, tc.today)
			}
			if tc.snapshot != "" {
				execAt(t, snapshot, tc.snapshot)
				// The record then names this very file, so only its content differs.
				digest, err := fileDigest(snapshot)
				require.NoError(t, err)
				execAt(t, r.path, `UPDATE _upgrade_attempts SET sha256='`+digest+`'`)
			}
			before, err := fileDigest(r.path)
			require.NoError(t, err)
			_, err = CompareSnapshotAccess(r.path, snapshot)
			require.ErrorContains(t, err, tc.want)
			if strings.Contains(name, "is gone") && strings.Contains(name, "chat") {
				require.ErrorContains(t, err, "Keep the current database "+r.path+" and the copy from before the upgrade "+snapshot+", and write to us")
			}
			_, err = RestoreSnapshotReport(r.path, snapshot)
			require.ErrorContains(t, err, tc.want)
			after, err := fileDigest(r.path)
			require.NoError(t, err)
			require.Equal(t, before, after)
		})
	}
}

// A repair that found nothing is no reason to stop, however the upgrade ended
// and whether anybody recorded it.
func TestRestoreSnapshotWithoutARepairedChat(t *testing.T) {
	for name, today := range map[string]string{"finished": "", "killed before the end": `UPDATE _upgrade_attempts SET state='converting'`, "no binding": `UPDATE _upgrade_attempts SET chat_repair=''`} {
		t.Run(name, func(t *testing.T) {
			r, snapshot := upgradedChats(t, "")
			require.NoError(t, r.db.Close())
			if today != "" {
				execAt(t, r.path, today)
			}
			restored, err := RestoreSnapshotReport(r.path, snapshot)
			require.NoError(t, err)
			require.Empty(t, restored.Chats)
		})
	}
}

// A summary of nothing has to be true.
func TestRestoreSnapshotStopsWhenAnEmptyRepairHasRecords(t *testing.T) {
	for name, tc := range map[string]struct{ today, snapshot, want string }{
		"a record now": {today: `INSERT INTO private_artifact_chat_repairs(chat_id,workspace_id,author_user_id,agent_id,previous_visibility,removed_count,source,repair_id)
			SELECT 'ordinary','ws','author','agent','group',0,'upgrade',repair_id FROM private_artifact_chat_repair_runs`, want: "which was not closed in the snapshot"},
		"a closed chat before": {snapshot: `UPDATE chats SET private_artifact_author_user_id='author' WHERE id='ordinary'`, want: "the snapshot has 1 closed one(s)"},
	} {
		t.Run(name, func(t *testing.T) {
			r, snapshot := upgradedChats(t, "")
			require.NoError(t, r.db.Close())
			if tc.today != "" {
				execAt(t, r.path, tc.today)
			}
			if tc.snapshot != "" {
				execAt(t, snapshot, tc.snapshot)
			}
			_, err := CompareSnapshotAccess(r.path, snapshot)
			require.ErrorContains(t, err, tc.want)
			require.ErrorContains(t, RestoreSnapshot(r.path, snapshot), tc.want)
		})
	}
}

// A valid snapshot of another upgrade is not proof, although it has the same
// chats and the same people.
func TestRestoreSnapshotChatRepairNeedsTheSnapshotOfItsUpgrade(t *testing.T) {
	r, snapshot := upgradedChats(t, "", "closed")
	require.NoError(t, r.db.Close())
	other := regexp.MustCompile(`\d{8}T\d{6}Z\.bak$`).ReplaceAllString(snapshot, "20260101T000000Z.bak")
	require.NotEqual(t, snapshot, other)
	require.NoError(t, copyDatabaseFile(snapshot, other))
	execAt(t, other, `UPDATE _upgrade_attempts SET id='another-upgrade'`)
	digest, err := fileDigest(other)
	require.NoError(t, err)
	execAt(t, r.path, `INSERT INTO _upgrade_attempts(id,state,doubt,snapshot,sha256,source,target,started_at,finished_at)
		SELECT 'another-upgrade','done','','`+filepath.Base(other)+`','`+digest+`',source,target,started_at,finished_at FROM _upgrade_attempts`)
	manifest, err := readManifest(snapshot)
	require.NoError(t, err)
	manifest.ID, manifest.Snapshot, manifest.SHA256 = "another-upgrade", filepath.Base(other), digest
	require.NoError(t, os.WriteFile(manifestPath(other), []byte(jsonText(manifest)), 0o600))
	require.NoError(t, SnapshotDoubt(t.Context(), r.path, other), "its origin is proven, for the other upgrade")

	for _, restore := range []func() error{
		func() error { _, err := CompareSnapshotAccess(r.path, other); return err },
		func() error { return RestoreSnapshot(r.path, other) },
	} {
		require.ErrorContains(t, restore(), "not the one from before the upgrade that made this repair")
	}
	require.NoError(t, RestoreSnapshot(r.path, snapshot), "the right one still works")
}

// What else changed in the chats since is compared as before.
func TestRestoreSnapshotRepairHidesNoOtherChange(t *testing.T) {
	r, snapshot := upgradedChats(t, "", "closed")
	require.NoError(t, r.db.Close())
	execAt(t, r.path, `DELETE FROM chat_participants WHERE chat_id='ordinary' AND user_id='second'`)
	access, err := CompareSnapshotAccess(r.path, snapshot)
	require.NoError(t, err)
	require.Len(t, access.Returns, 1)
	require.Contains(t, access.Returns[0], "in chat ordinary")
	require.Error(t, RestoreSnapshot(r.path, snapshot))
}
