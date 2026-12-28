package backup

import (
	"slices"
	"testing"

	"github.com/crewship-ai/crewship/internal/chataudience"
)

// A bundle from before the repair brings a chat that is closed for everybody.
// The restore opens it for its author, and records that it was an import.
func TestRestoreReplayRepairsPrivateArtifactGroupChat(t *testing.T) {
	ctx := t.Context()
	db := openMigratedDBCov(t)
	ws, _ := seedCovWorkspace(t, db, "locked")
	var version int
	if err := db.QueryRow(`SELECT version FROM _migrations WHERE name='private_artifact_group_chats'`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	execAll(t, db,
		[]any{`INSERT INTO users(id,email) VALUES('u_cov_guest','guest@cov.test')`},
		[]any{`INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('wm_a',?,'u_cov_locked','MEMBER'),('wm_g',?,'u_cov_guest','MEMBER')`, ws, ws},
		[]any{`INSERT INTO chats(id,workspace_id,agent_id,created_by,visibility,private_artifact_author_user_id) VALUES('locked',?,'a_cov_locked','u_cov_locked','group','u_cov_locked')`, ws},
		[]any{`INSERT INTO chat_participants(chat_id,user_id,role) VALUES('locked','u_cov_locked','owner'),('locked','u_cov_guest','member')`})
	dump, err := DumpWorkspace(ctx, db, ws)
	if err != nil {
		t.Fatal(err)
	}
	bundle := plaintextBundleFromDump(t, dump, withoutVersions(AppliedMigrationVersions(ctx, db), version))
	execAll(t, db, []any{`DELETE FROM chats WHERE id='locked'`})
	res, err := RestoreConfirmed(ctx, db, RestoreOptions{Path: bundle, Actor: covAdminActor()})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(res.MigrationReplays, version) {
		t.Fatalf("replays %v", res.MigrationReplays)
	}
	if countRows(t, db, `SELECT count(*) FROM chats WHERE id='locked' AND visibility='private'`) != 1 ||
		countRows(t, db, `SELECT count(*) FROM chat_participants WHERE chat_id='locked' AND user_id='u_cov_guest'`) != 0 ||
		countRows(t, db, `SELECT count(*) FROM private_artifact_chat_repairs WHERE chat_id='locked' AND source='import' AND removed_count=1`) != 1 {
		t.Error("the restored chat was not repaired")
	}
	for user, want := range map[string]bool{"u_cov_locked": true, "u_cov_guest": false} {
		if ok, err := chataudience.CanRead(ctx, db, "locked", user); err != nil || ok != want {
			t.Errorf("%s reads the restored chat: %v %v", user, ok, err)
		}
	}
}
