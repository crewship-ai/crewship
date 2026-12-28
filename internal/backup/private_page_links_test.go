package backup

import "testing"

// A public link never comes out of a restore working: its password stayed behind.
func TestRestoreEndsPublicLinks(t *testing.T) {
	const private = "UPDATE pages SET private_audience=1 WHERE id='page';"
	for _, tc := range []struct {
		name, target string
		fork         bool
		rows, live   int
	}{
		{"private here, the link was deleted", private + "DELETE FROM page_public_tokens", false, 0, 0},
		{"private here, the link was revoked", private + "UPDATE page_public_tokens SET revoked_at='2026-01-01T00:00:00Z'; DELETE FROM agents WHERE id='a_cov_guard'", false, 1, 0},
		// The row is not the bundle's: the target decides about it, not the restore.
		{"private here, the target has the link itself", private + "DELETE FROM agents WHERE id='a_cov_guard'", false, 1, 1},
		{"shared here, the link was deleted", "DELETE FROM page_public_tokens", false, 0, 0},
		{"a fork brings no working link", "", true, 2, 0},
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
			exec("INSERT INTO pages(id,workspace_id,slug,name,owner_user_id,spec_json) VALUES('page','ws_cov_guard','page','Page','u_cov_guard','{}'); INSERT INTO page_public_tokens(id,page_id,token_hash,expires_at,created_by_user_id) VALUES('cap','page','hash','2099-01-01T00:00:00Z','u_cov_guard')")
			dump, err := DumpWorkspace(ctx, db, ws)
			if err != nil {
				t.Fatal(err)
			}
			opts := RestoreOptions{Path: plaintextBundleFromDump(t, dump, AppliedMigrationVersions(ctx, db)), Actor: covAdminActor(), AllowPlaintextLegacy: true}
			if tc.fork {
				opts.AsWorkspace = "forked"
			}
			if tc.target != "" {
				exec(tc.target)
			}
			if _, err := RestoreConfirmed(ctx, db, opts); err != nil {
				t.Fatal(err)
			}
			query, args := "SELECT count(*) FROM page_public_tokens WHERE revoked_at IS NULL", []any{}
			if tc.fork {
				query += " AND id<>?"
				args = append(args, "cap")
			}
			var rows, live int
			if err := db.QueryRow("SELECT count(*) FROM page_public_tokens").Scan(&rows); err != nil || rows != tc.rows {
				t.Fatalf("link rows %d, want %d: %v", rows, tc.rows, err)
			}
			if err := db.QueryRow(query, args...).Scan(&live); err != nil || live != tc.live {
				t.Errorf("working links %d, want %d (%v)", live, tc.live, err)
			}
		})
	}
}
