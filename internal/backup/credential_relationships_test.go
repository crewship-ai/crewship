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
				_, err := RestoreConfirmed(ctx, db, opts)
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

// A sign-in that renews itself changes its fields all the time. A restore into
// the same workspace keeps today's, and an older backup stays usable.
func TestRestoreKeepsRenewedCredentialFields(t *testing.T) {
	const renew = `UPDATE credential_fields SET value='2031-01-01' WHERE key='expires_at'; UPDATE credential_fields SET encrypted_value='synthetic-today' WHERE is_secret=1; `
	for name, c := range map[string]struct {
		since string
		says  string
	}{
		"renewed":                   {renew, ""},
		"renewed, one was removed":  {renew + `DELETE FROM credential_fields WHERE key='refresh_token'`, "field refresh_token of credential SIGN_IN (cred)"},
		"renewed, one is no secret": {renew + `UPDATE credential_fields SET is_secret=0,value='plain',encrypted_value=NULL WHERE key='id_token'`, "field id_token of credential SIGN_IN (cred)"},
		"the lease ends otherwise":  {renew + `UPDATE agent_credentials SET expires_at='2032-01-01'`, "agent Agent (a_cov_access), credential SIGN_IN (cred)"},
		"the lease is another one":  {renew + `UPDATE agent_credentials SET lease_request_id='other'`, "agent Agent (a_cov_access), credential SIGN_IN (cred)"},
		"the access was taken away": {renew + `DELETE FROM agent_credentials`, "agent Agent (a_cov_access), credential SIGN_IN (cred)"},
	} {
		t.Run(name, func(t *testing.T) {
			db := openMigratedDBCov(t)
			ws, _ := seedCovWorkspace(t, db, "access")
			exec := func(q string) {
				t.Helper()
				if _, err := db.Exec(q); err != nil {
					t.Fatal(err)
				}
			}
			exec(`INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('owner','ws_cov_access','u_cov_access','OWNER')`)
			exec(`INSERT INTO credentials(id,workspace_id,name,encrypted_value,created_by) VALUES('cred','ws_cov_access','SIGN_IN','fixture','u_cov_access')`)
			exec(`INSERT INTO credential_fields(credential_id,key,is_secret,encrypted_value) VALUES('cred','access_token',1,'synthetic-old'),('cred','refresh_token',1,'synthetic-old'),('cred','id_token',1,'synthetic-old')`)
			exec(`INSERT INTO credential_fields(credential_id,key,is_secret,value) VALUES('cred','expires_at',0,'2030-01-01')`)
			exec(`INSERT INTO agent_credentials(id,agent_id,credential_id,env_var_name,expires_at,lease_request_id) VALUES('grant','a_cov_access','cred','TOKEN','2031-01-01','first')`)
			exec(`INSERT INTO chats(id,agent_id,workspace_id,created_by,title,status) VALUES('chat','a_cov_access','ws_cov_access','u_cov_access','Chat','ACTIVE')`)
			dump, err := DumpWorkspace(t.Context(), db, ws)
			if err != nil {
				t.Fatal(err)
			}
			path := plaintextBundleFromDump(t, dump, AppliedMigrationVersions(t.Context(), db))
			exec(c.since)
			exec(`DELETE FROM chats`)
			fields := func() (all string) {
				t.Helper()
				if err := db.QueryRow(`SELECT group_concat(key||' '||is_secret||' '||COALESCE(value,encrypted_value), '; ') FROM (SELECT * FROM credential_fields ORDER BY key)`).Scan(&all); err != nil {
					t.Fatal(err)
				}
				return all
			}
			today := fields()
			restore := func(opts RestoreOptions) error {
				opts.Actor, opts.AllowPlaintextLegacy, opts.Path = covAdminActor(), true, path
				_, err := RestoreConfirmed(t.Context(), db, opts)
				return err
			}
			for _, dry := range []bool{true, false, false} {
				err := restore(RestoreOptions{DryRun: dry})
				if c.says == "" && err != nil || c.says != "" && (!errors.Is(err, ErrCredentialRelationshipConflict) || !strings.Contains(err.Error(), c.says) || strings.Contains(err.Error(), "synthetic-")) {
					t.Fatalf("dry run %t: %v", dry, err)
				}
			}
			if now := fields(); now != today {
				t.Errorf("the fields are\n%s\nwant\n%s", now, today)
			}
			if got := countRows(t, db, "SELECT count(*) FROM chats WHERE id='chat'"); (got == 1) != (c.says == "") {
				t.Errorf("%d chats", got)
			}
			// Where an old field could be written, its value counts.
			for _, opts := range []RestoreOptions{{Replace: true}, {AsWorkspace: "fork"}} {
				if err := restore(opts); !errors.Is(err, ErrCredentialRelationshipConflict) {
					t.Errorf("%+v: %v", opts, err)
				}
			}
		})
	}
}

// Whoever restores a workspace does not learn what a credential of another one
// is called.
func TestCredentialConflictNamesNothingOfAnotherWorkspace(t *testing.T) {
	db := openMigratedDBCov(t)
	seedCovWorkspace(t, db, "access")
	if _, err := db.Exec(`INSERT INTO credentials(id,workspace_id,name,encrypted_value,created_by) VALUES('cred','ws_cov_access','THEIR_NAME','fixture','u_cov_access')`); err != nil {
		t.Fatal(err)
	}
	batches, err := credentialRelationBatches(&DBDump{WorkspaceID: "another", Tables: map[string][]map[string]any{
		"agent_credentials": {{"id": "grant", "agent_id": "a_cov_access", "credential_id": "cred", "env_var_name": "TOKEN"}},
	}}, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := checkCredentialRelations(t.Context(), db, batches); !errors.Is(err, ErrCredentialRelationshipConflict) || strings.Contains(err.Error(), "THEIR_NAME") || !strings.Contains(err.Error(), "agent a_cov_access, credential cred.") {
		t.Fatal(err)
	}
}

// A backup of one crew holds no credentials, so whatever happened to them since
// does not matter to it.
func TestRestoreOfOneCrewLeavesCredentialsAlone(t *testing.T) {
	for name, since := range map[string]string{
		"renewed":    `UPDATE credential_fields SET encrypted_value='synthetic-today'`,
		"taken away": `DELETE FROM credential_fields; DELETE FROM agent_credentials`,
	} {
		t.Run(name, func(t *testing.T) {
			db := openMigratedDBCov(t)
			_, crew := seedCovWorkspace(t, db, "access")
			for _, q := range []string{
				`INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('owner','ws_cov_access','u_cov_access','OWNER')`,
				`INSERT INTO credentials(id,workspace_id,name,encrypted_value,created_by) VALUES('cred','ws_cov_access','SIGN_IN','fixture','u_cov_access')`,
				`INSERT INTO credential_fields(credential_id,key,is_secret,encrypted_value) VALUES('cred','access_token',1,'synthetic-old')`,
				`INSERT INTO agent_credentials(id,agent_id,credential_id,env_var_name) VALUES('grant','a_cov_access','cred','TOKEN')`,
				`INSERT INTO chats(id,agent_id,workspace_id,created_by,title,status) VALUES('chat','a_cov_access','ws_cov_access','u_cov_access','Chat','ACTIVE')`,
			} {
				if _, err := db.Exec(q); err != nil {
					t.Fatal(err)
				}
			}
			const passphrase = "one-crew-and-its-credentials"
			created, err := CreateBackup(t.Context(), db, CreateOptions{Scope: ScopeCrew, CrewID: crew, OutputDir: t.TempDir(), Actor: covAdminActor(), Passphrase: passphrase})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec(since + `; DELETE FROM chats`); err != nil {
				t.Fatal(err)
			}
			keys := func() (all string) {
				t.Helper()
				if err := db.QueryRow(`SELECT (SELECT count(*) FROM agent_credentials)||' '||COALESCE((SELECT encrypted_value FROM credential_fields),'none')`).Scan(&all); err != nil {
					t.Fatal(err)
				}
				return all
			}
			today := keys()
			for _, dry := range []bool{true, false, false} {
				if _, err := RestoreConfirmed(t.Context(), db, RestoreOptions{Path: created.Path, Passphrase: passphrase, Actor: covAdminActor(), DryRun: dry}); err != nil {
					t.Fatalf("dry run %t: %v", dry, err)
				}
			}
			if now := keys(); now != today {
				t.Errorf("credentials are %q, want %q", now, today)
			}
			if countRows(t, db, "SELECT count(*) FROM chats WHERE id='chat'") != 1 {
				t.Error("the chat did not return")
			}
		})
	}
}
