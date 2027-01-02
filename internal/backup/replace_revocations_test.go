package backup

import (
	"errors"
	"maps"
	"strings"
	"testing"
)

func TestReplaceRefusesTargetRevocations(t *testing.T) {
	const future = "'2099-01-01T00:00:00Z'"
	for _, tc := range []struct {
		table  string
		seed   string
		revoke string
	}{
		{"page_public_tokens",
			"INSERT INTO pages(id,workspace_id,slug,name,owner_user_id,spec_json) VALUES('page','ws_cov_guard','page','Page','u_cov_guard','{}'); INSERT INTO page_public_tokens(id,page_id,token_hash,expires_at,created_by_user_id) VALUES('cap','page','digest'," + future + ",'u_cov_guard')",
			"revoked_at='2026-01-01'"},
		{"workspace_invitations",
			"INSERT INTO workspace_invitations(id,workspace_id,email,invited_by,token,expires_at) VALUES('cap','ws_cov_guard','guest@example.test','u_cov_guard','old-proof'," + future + ")",
			"token='revoked:marker', expires_at='1970-01-01T00:00:00Z'"},
		{"port_exposures",
			"INSERT INTO port_exposures(id,workspace_id,crew_id,agent_id,token,container_id,container_ip,container_port,expires_at) VALUES('cap','ws_cov_guard','c_cov_guard','a_cov_guard','old-proof','container','127.0.0.1',8080," + future + ")",
			"status='REVOKED', revoked_at='2026-01-01'"},
		{"waitpoint_trust_grants",
			"INSERT INTO pipelines(id,workspace_id,slug,name,definition_json,definition_hash) VALUES('pipeline','ws_cov_guard','routine','Routine','{}','hash'); INSERT INTO waitpoint_trust_grants(id,workspace_id,pipeline_id,step_id,definition_hash,granted_by_user_id) VALUES('cap','ws_cov_guard','pipeline','step','hash','u_cov_guard')",
			"revoked_at='2026-01-01'"},
	} {
		t.Run(tc.table, func(t *testing.T) {
			ctx := t.Context()
			db := openMigratedDBCov(t)
			ws, _ := seedCovWorkspace(t, db, "guard")
			if _, err := db.Exec(tc.seed); err != nil {
				t.Fatal(err)
			}
			dump, err := DumpWorkspace(ctx, db, ws)
			if err != nil {
				t.Fatal(err)
			}
			if len(dump.Tables[tc.table]) != 1 {
				t.Fatalf("expected one live %s row in bundle", tc.table)
			}
			path := plaintextBundleFromDump(t, dump, AppliedMigrationVersions(ctx, db))
			if _, err := db.Exec("UPDATE " + tc.table + " SET " + tc.revoke + " WHERE id='cap'"); err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec("UPDATE workspaces SET name='target sentinel' WHERE id=?", ws); err != nil {
				t.Fatal(err)
			}
			for _, dry := range []bool{true, false} {
				_, err := RestoreConfirmed(ctx, db, RestoreOptions{Path: path, Actor: covAdminActor(), AllowPlaintextLegacy: true, Replace: true, DryRun: dry})
				if !errors.Is(err, ErrRevokedTargetReplacement) || !strings.Contains(err.Error(), tc.table) {
					t.Fatalf("dry=%v: %v", dry, err)
				}
			}
			tx, err := db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			_, err = ReplaceWorkspaceContents(ctx, tx, "fresh-id", "cov-guard")
			if !errors.Is(err, ErrRevokedTargetReplacement) {
				t.Fatalf("writer check by slug: %v", err)
			}
			// Check inside the same transaction so rollback cannot hide an early deletion.
			var count int
			if err := tx.QueryRow("SELECT count(*) FROM " + tc.table + " WHERE id='cap'").Scan(&count); err != nil || count != 1 {
				t.Fatalf("target capability count=%d err=%v", count, err)
			}
			var name string
			if err := tx.QueryRow("SELECT name FROM workspaces WHERE id=?", ws).Scan(&name); err != nil || name != "target sentinel" {
				t.Fatalf("workspace=%q err=%v", name, err)
			}
		})
	}
}

func TestReplacePreservesTargetCredentialPolicy(t *testing.T) {
	for _, tc := range []struct{ name, change string }{
		{"revoked", "status='REVOKED'"},
		{"restricted_hosts", `allowed_hosts='["one.example.test"]'`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			db := openMigratedDBCov(t)
			ws, _ := seedCovWorkspace(t, db, "guard")
			exec := func(q string) {
				t.Helper()
				if _, err := db.Exec(q); err != nil {
					t.Fatal(err)
				}
			}
			exec(`INSERT INTO credentials(id,workspace_id,name,encrypted_value,created_by,status,allowed_hosts) VALUES('cap','ws_cov_guard','fixture','fixture','u_cov_guard','ACTIVE','["one.example.test","two.example.test"]')`)
			exec(`INSERT INTO agent_credentials(id,agent_id,credential_id,env_var_name) VALUES('grant','a_cov_guard','cap','FIXTURE')`)
			dump, err := DumpWorkspace(ctx, db, ws)
			if err != nil {
				t.Fatal(err)
			}
			bundle := plaintextBundleFromDump(t, dump, AppliedMigrationVersions(ctx, db))
			opts := RestoreOptions{Path: bundle, Actor: covAdminActor(), AllowPlaintextLegacy: true, Replace: true}
			opts.DryRun = true
			if _, err := RestoreConfirmed(ctx, db, opts); err != nil {
				t.Fatalf("unchanged policy: %v", err)
			}
			if tc.name == "restricted_hosts" {
				duplicate := maps.Clone(dump.Tables["credentials"][0])
				duplicate["allowed_hosts"] = nil
				dump.Tables["credentials"] = append(dump.Tables["credentials"], duplicate)
				invalid := opts
				invalid.Path = plaintextBundleFromDump(t, dump, AppliedMigrationVersions(ctx, db))
				for _, dry := range []bool{true, false} {
					invalid.DryRun = dry
					if _, err := RestoreConfirmed(ctx, db, invalid); !errors.Is(err, ErrInvalidManifest) || !strings.Contains(err.Error(), "duplicate credential ID") {
						t.Fatalf("duplicate credential dry=%v: %v", dry, err)
					}
				}
			}
			exec("UPDATE credentials SET " + tc.change + " WHERE id='cap'")
			exec("UPDATE workspaces SET name='keep target' WHERE id='ws_cov_guard'")
			for _, dry := range []bool{true, false} {
				opts.DryRun = dry
				if _, err := RestoreConfirmed(ctx, db, opts); !errors.Is(err, ErrRevokedTargetReplacement) {
					t.Errorf("dry=%v: got %v, want policy refusal", dry, err)
				}
				if countRows(t, db, "SELECT count(*) FROM credentials WHERE id='cap' AND "+tc.change) != 1 || countRows(t, db, "SELECT count(*) FROM workspaces WHERE name='keep target'") != 1 || countRows(t, db, "SELECT count(*) FROM agent_credentials WHERE id='grant'") != 1 {
					t.Fatal("restore changed protected target")
				}
			}
		})
	}
}
