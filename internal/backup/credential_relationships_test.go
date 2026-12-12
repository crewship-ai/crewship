package backup

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
)

func TestRestoreDeletedCredentialRelationships(t *testing.T) {
	for _, tc := range []struct {
		table, insert, change string
	}{
		{"agent_credentials",
			"INSERT INTO agent_credentials(id,agent_id,credential_id,env_var_name) VALUES('grant','a_cov_access','cred','TOKEN')",
			"UPDATE agent_credentials SET id='renewed', expires_at='2030-01-01'"},
		{"credential_fields",
			"INSERT INTO credential_fields(credential_id,key,is_secret,encrypted_value) VALUES('cred','part',1,'synthetic-original')",
			"UPDATE credential_fields SET encrypted_value='synthetic-replacement'"},
		{"credential_crews",
			"INSERT INTO credential_crews(credential_id,crew_id) VALUES('cred','c_cov_access')", ""},
		{"credential_bindings",
			"INSERT INTO credential_bindings(id,workspace_id,credential_id,scope,slot) VALUES('binding','ws_cov_access','cred','WORKSPACE','TOKEN')",
			"UPDATE credential_bindings SET slot='NEW_TOKEN'"},
	} {
		t.Run(tc.table, func(t *testing.T) {
			ctx := t.Context()
			db := openMigratedDBCov(t)
			ws, _ := seedCovWorkspace(t, db, "access")
			exec := func(q string) {
				t.Helper()
				if _, err := db.Exec(q); err != nil {
					t.Fatal(err)
				}
			}
			exec("INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('owner','ws_cov_access','u_cov_access','OWNER')")
			exec("INSERT INTO credentials(id,workspace_id,name,encrypted_value,created_by) VALUES('cred','ws_cov_access','TOKEN','fixture','u_cov_access')")
			exec(tc.insert)
			take := func() (*DBDump, string) {
				t.Helper()
				d, err := DumpWorkspace(ctx, db, ws)
				if err != nil {
					t.Fatal(err)
				}
				if len(d.Tables[tc.table]) != 1 {
					t.Fatal("missing source relation")
				}
				return d, plaintextBundleFromDump(t, d, AppliedMigrationVersions(ctx, db))
			}
			dump, path := take()
			restore := func(db *sql.DB, path string, opts RestoreOptions) error {
				opts.Actor = covAdminActor()
				opts.AllowPlaintextLegacy = true
				opts.Path = path
				_, err := RestoreBackup(ctx, db, opts)
				return err
			}
			fresh := openMigratedDBCov(t)
			if err := restore(fresh, path, RestoreOptions{}); err != nil {
				t.Fatalf("fresh target: %v", err)
			}
			if countRows(t, fresh, "SELECT count(*) FROM "+tc.table+" WHERE credential_id='cred'") != 1 {
				t.Fatal("fresh target lost relationship")
			}
			exec("DELETE FROM " + tc.table + " WHERE credential_id='cred'")
			exec("UPDATE workspaces SET name='keep target' WHERE id='ws_cov_access'")
			for _, opts := range []RestoreOptions{{DryRun: true}, {}, {Replace: true, DryRun: true}, {Replace: true}, {AsWorkspace: "fork"}} {
				err := restore(db, path, opts)
				if !errors.Is(err, ErrCredentialRelationshipConflict) || !strings.Contains(err.Error(), tc.table) || strings.Contains(err.Error(), "synthetic-") {
					t.Fatalf("restore refusal: %v", err)
				}
			}
			// A deletion committed between preflight and import is checked in
			// the write transaction, before the replace hook can delete anything.
			preInsert := false
			_, err := RestoreDumpTxHooks(ctx, db, dump, &RestoreDumpHooks{PreInsert: func(context.Context, *sql.Tx) error { preInsert = true; return nil }})
			if preInsert || !errors.Is(err, ErrCredentialRelationshipConflict) {
				t.Fatalf("preInsert=%v err=%v", preInsert, err)
			}
			if countRows(t, db, "SELECT count(*) FROM "+tc.table+" WHERE credential_id='cred'") != 0 || countRows(t, db, "SELECT count(*) FROM workspaces WHERE name='keep target'") != 1 {
				t.Fatal("refusal changed target")
			}
			// The operator grants access again. A new snapshot is admissible;
			// the old grant or field cannot overwrite changed authority.
			exec(tc.insert)
			if tc.change != "" {
				exec(tc.change)
				if err := restore(db, path, RestoreOptions{Replace: true}); !errors.Is(err, ErrCredentialRelationshipConflict) {
					t.Fatalf("old bundle after regrant: %v", err)
				}
			}
			_, current := take()
			if err := restore(db, current, RestoreOptions{Replace: true}); err != nil {
				t.Fatalf("approved relationship: %v", err)
			}
			if countRows(t, db, "SELECT count(*) FROM "+tc.table+" WHERE credential_id='cred'") != 1 {
				t.Fatal("regrant lost")
			}
		})
	}
}
