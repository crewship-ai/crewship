package backup

import "testing"

// A restore into the workspace itself leaves a missing policy at its default,
// so this is about the ways that are refused for now.
func TestRestoreRC5PolicyOnlyNewLegacyRows(t *testing.T) {
	ctx := t.Context()
	for _, tc := range []struct {
		name             string
		legacy, existing bool
		want             int
	}{
		{"before_limit", true, false, -1}, {"legacy", true, false, 3}, {"modern_null", false, false, -1}, {"same_target", true, true, -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := openMigratedDBCov(t)
			ws, _ := seedCovWorkspace(t, db, "policy")
			execAll(t, db, []any{`INSERT INTO workspace_artifact_creation_policy(workspace_id,enabled,version,updated_at,chat_run_create_limit) VALUES(?,1,1,'now',3)`, ws})
			dump, err := DumpWorkspace(ctx, db, ws)
			if err != nil {
				t.Fatal(err)
			}
			versions := AppliedMigrationVersions(ctx, db)
			if tc.legacy {
				versions = withoutVersions(versions, 20261224080000, 20261225102642)
				delete(dump.Tables["workspace_artifact_creation_policy"][0], "chat_run_create_cap")
			}
			if tc.name == "before_limit" {
				versions = withoutVersions(versions, 20261114000447)
				delete(dump.Tables["workspace_artifact_creation_policy"][0], "chat_run_create_limit")
			}
			bundle := plaintextBundleFromDump(t, dump, versions)
			if !tc.existing {
				execAll(t, db, []any{"DELETE FROM workspace_artifact_creation_policy WHERE workspace_id=?", ws})
			} else {
				execAll(t, db, []any{"DELETE FROM agents WHERE workspace_id=?", ws})
			}
			if _, err := RestoreConfirmed(ctx, db, RestoreOptions{Path: bundle, Actor: covAdminActor(), postponed: true}); err != nil {
				t.Fatal(err)
			}
			var got int
			if err := db.QueryRow("SELECT COALESCE(chat_run_create_cap,-1) FROM workspace_artifact_creation_policy WHERE workspace_id=?", ws).Scan(&got); err != nil || got != tc.want {
				t.Fatalf("restored cap %d, want %d: %v", got, tc.want, err)
			}
		})
	}
}
