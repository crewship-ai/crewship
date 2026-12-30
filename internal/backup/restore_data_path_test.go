package backup

import (
	"context"
	"database/sql"
	"slices"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/resourcelifecycle"
	"github.com/crewship-ai/crewship/internal/testutil"
)

func execAll(t *testing.T, db *sql.DB, stmts ...[]any) {
	t.Helper()
	for _, s := range stmts {
		if _, err := db.Exec(s[0].(string), s[1:]...); err != nil {
			t.Fatalf("%s: %v", s[0], err)
		}
	}
}

func bindingIDs(rows []map[string]any) []string {
	ids := make([]string, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, rowString(row, "id"))
	}
	return ids
}

// A crew Bedrock rule and the AGENT binding it hands down must survive a
// restore onto a database that does not hold the rule yet. The child id sorts
// before the parent and the scope index returns AGENT before CREW, so a dump
// in index order put the child first and trg_bedrock_binding_metadata_insert
// aborted the whole restore.
func TestRestoreDump_BedrockInheritedBindingOrder_FreshDB(t *testing.T) {
	source := openMigratedDBCov(t)
	ws, crew := seedCovWorkspace(t, source, "bedrock-order")
	user, agent := "u_cov_bedrock-order", "a_cov_bedrock-order"
	execAll(t, source,
		[]any{`INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('bedrock-order-owner',?,?,'OWNER')`, ws, user},
		[]any{`INSERT INTO credentials(id,workspace_id,name,encrypted_value,created_by,provider,type) VALUES('bedrock-order-cred',?,'bedrock-account','cipher',?,'AWS_BEDROCK','PROVIDER_LOGIN')`, ws, user},
		[]any{`INSERT INTO credential_bindings(id,workspace_id,credential_id,scope,crew_id,slot,created_by,bedrock_model) VALUES('zz-parent',?,'bedrock-order-cred','CREW',?,'AWS_BEARER_TOKEN_BEDROCK',?,'anthropic.claude-test')`, ws, crew, user},
		[]any{`INSERT INTO credential_bindings(id,workspace_id,credential_id,scope,agent_id,slot,created_by,inherited_from_binding_id) VALUES('aa-child',?,'bedrock-order-cred','AGENT',?,'AWS_BEARER_TOKEN_BEDROCK',?,'zz-parent')`, ws, agent, user},
	)
	dump, err := DumpWorkspace(t.Context(), source, ws)
	if err != nil {
		t.Fatal(err)
	}
	got := bindingIDs(dump.Tables["credential_bindings"])
	if p, c := slices.Index(got, "zz-parent"), slices.Index(got, "aa-child"); p < 0 || c < 0 || p > c {
		t.Fatalf("dump is not in insertion order: %v", got)
	}

	// A bundle written before the dump was ordered: child first.
	legacy := *dump
	legacy.Tables = map[string][]map[string]any{}
	for table, rows := range dump.Tables {
		legacy.Tables[table] = rows
	}
	reversed := slices.Clone(dump.Tables["credential_bindings"])
	slices.Reverse(reversed)
	legacy.Tables["credential_bindings"] = reversed

	for name, d := range map[string]*DBDump{"current": dump, "legacy-order": &legacy} {
		t.Run(name, func(t *testing.T) {
			target := openMigratedDBCov(t)
			if err := RestoreDump(t.Context(), target, d); err != nil {
				t.Fatalf("restore onto a fresh database: %v", err)
			}
			var parent string
			if err := target.QueryRow(`SELECT COALESCE(inherited_from_binding_id,'') FROM credential_bindings WHERE id='aa-child'`).Scan(&parent); err != nil || parent != "zz-parent" {
				t.Fatalf("inherited binding did not land with its rule: parent=%q err=%v", parent, err)
			}
		})
	}
}

func TestParentFirstRowsOrdersChildrenAfterParents(t *testing.T) {
	rows := []map[string]any{
		{"id": "c2", "p": "c1"},
		{"id": "c1", "p": "root"},
		{"id": "x"},
		{"id": "root"},
		{"id": "orphan", "p": "not-in-bundle"},
	}
	got := bindingIDs(parentFirstRows(rows, "p"))
	pos := func(id string) int { return slices.Index(got, id) }
	if len(got) != len(rows) || pos("root") > pos("c1") || pos("c1") > pos("c2") || pos("x") < 0 || pos("orphan") < 0 {
		t.Fatalf("parent-first order wrong: %v", got)
	}
	cycle := bindingIDs(parentFirstRows([]map[string]any{{"id": "a", "p": "b"}, {"id": "b", "p": "a"}}, "p"))
	if len(cycle) != 2 {
		t.Fatalf("a reference cycle lost rows: %v", cycle)
	}
}

// A workspace bundle never grants instance authority, and never carries a
// lockout into the target. A user already on the target keeps its own row.
func TestRestoreDump_DropsBundleInstanceRole(t *testing.T) {
	source := openMigratedDBCov(t)
	ws, _ := seedCovWorkspace(t, source, "instance-role")
	user := "u_cov_instance-role"
	execAll(t, source,
		[]any{`INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('instance-role-owner',?,?,'OWNER')`, ws, user},
		[]any{`UPDATE users SET instance_role='ADMIN', failed_login_count=4, locked_until='2099-01-01T00:00:00Z' WHERE id=?`, user},
	)
	dump, err := DumpWorkspace(t.Context(), source, ws)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range dump.Tables["users"] {
		if _, has := row["instance_role"]; has {
			t.Fatal("a new bundle carries the role")
		}
		// An older version wrote all of it.
		row["instance_role"], row["failed_login_count"], row["locked_until"] = "ADMIN", 4, "2099-01-01T00:00:00Z"
	}

	target := openMigratedDBCov(t)
	stats, err := RestoreDumpTx(t.Context(), target, dump, nil)
	if err != nil {
		t.Fatal(err)
	}
	var role sql.NullString
	var failed int
	var locked sql.NullString
	if err := target.QueryRow(`SELECT instance_role, failed_login_count, locked_until FROM users WHERE id=?`, user).Scan(&role, &failed, &locked); err != nil {
		t.Fatal(err)
	}
	if role.Valid || failed != 0 || locked.Valid {
		t.Fatalf("bundle user kept instance state: role=%v failed=%d locked=%v", role, failed, locked)
	}
	if stats.UsersCreated < 1 || stats.InstanceRolesDropped != 1 {
		t.Fatalf("created users not reported: %+v", stats)
	}

	existing := openMigratedDBCov(t)
	execAll(t, existing, []any{`INSERT INTO users(id,email,full_name,instance_role) VALUES(?,?,?,'ADMIN')`, user, "instance-role@cov.test", "Cov"})
	stats, err = RestoreDumpTx(t.Context(), existing, dump, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := existing.QueryRow(`SELECT instance_role FROM users WHERE id=?`, user).Scan(&role); err != nil || role.String != "ADMIN" {
		t.Fatalf("restore changed a target user's own instance role: %v %v", role, err)
	}
	if stats.InstanceRolesDropped != 0 {
		t.Fatalf("an ignored user was reported as created: %+v", stats)
	}
}

// --as-workspace and cross-host restores never land the crew's environment,
// and the target need not have the recorded image. At the dump layer that is
// a restore whose PreCommit does not rewrite cached_image. The rows commit,
// and the crew is marked for a rebuild and reported.
func TestForkRestoreWithoutTargetImageCommitsAndMarksRebuild(t *testing.T) {
	source := openMigratedDBCov(t)
	ws, crew := seedCovWorkspace(t, source, "fork-rebuild")
	id := "sha256:" + strings.Repeat("e", 64)
	execAll(t, source, []any{`UPDATE crews SET cached_image=?, config_hash='source-hash' WHERE id=?`, id, crew})
	dump, err := DumpWorkspace(t.Context(), source, ws)
	if err != nil {
		t.Fatal(err)
	}
	target := openMigratedDBCov(t)
	target.SetMaxOpenConns(1)
	daemon := &emptyDaemon{}
	resourcelifecycle.Images(target).SetReferenceProtector(daemon)
	stats, err := RestoreDumpTxHooks(t.Context(), target, dump, nil)
	if err != nil {
		t.Fatalf("missing image of an environment the restore did not land refused the workspace: %v", err)
	}
	if !slices.Equal(stats.EnvironmentRebuilds, []string{"crew-fork-rebuild"}) {
		t.Fatalf("rebuild not reported: %v", stats.EnvironmentRebuilds)
	}
	var cached, hash sql.NullString
	if err := target.QueryRow(`SELECT cached_image, config_hash FROM crews WHERE id=?`, crew).Scan(&cached, &hash); err != nil {
		t.Fatal(err)
	}
	if cached.Valid || hash.Valid {
		t.Fatalf("crew not marked for rebuild: cached=%v hash=%v", cached, hash)
	}
	asked := false
	for _, ref := range daemon.refs {
		if ref.Ref == id {
			asked = true
			if ref.Required || !ref.IfPresent {
				t.Fatalf("unlanded environment must be kept only if present: %+v", ref)
			}
		}
	}
	if !asked {
		t.Fatal("restore did not ask to keep the recorded environment")
	}
}

// An environment the restore did land stays exact: its image must exist.
func TestRestoreWithLandedEnvironmentStillRequiresItsImage(t *testing.T) {
	source := openMigratedDBCov(t)
	ws, crew := seedCovWorkspace(t, source, "landed-env")
	execAll(t, source, []any{`UPDATE crews SET cached_image=? WHERE id=?`, "sha256:" + strings.Repeat("1", 64), crew})
	dump, err := DumpWorkspace(t.Context(), source, ws)
	if err != nil {
		t.Fatal(err)
	}
	target := openMigratedDBCov(t)
	target.SetMaxOpenConns(1)
	resourcelifecycle.Images(target).SetReferenceProtector(&emptyDaemon{})
	landed := "sha256:" + strings.Repeat("2", 64)
	var restoreTx *sql.Tx
	_, err = RestoreDumpTxHooks(t.Context(), target, dump, &RestoreDumpHooks{
		PostInsert: func(_ context.Context, tx *sql.Tx) error { restoreTx = tx; return nil },
		PreCommit: func(ctx context.Context) error {
			// What selectRestoredEnvironments does for a landed environment.
			_, err := restoreTx.ExecContext(ctx, `UPDATE crews SET cached_image=? WHERE id=?`, landed, crew)
			return err
		},
	})
	if err == nil || !strings.Contains(err.Error(), landed) {
		t.Fatalf("a landed environment whose image is missing was admitted: %v", err)
	}
}

// The dry run and the real restore agree on a bundle whose crew image the
// target lacks: both succeed, and the real one reports the rebuild.
func TestDryRunMatchesRestoreForMissingImage(t *testing.T) {
	source := openMigratedDBCov(t)
	ws, crew := seedCovWorkspace(t, source, "dry-image")
	execAll(t, source, []any{`UPDATE crews SET cached_image=? WHERE id=?`, "sha256:" + strings.Repeat("3", 64), crew})
	dump, err := DumpWorkspace(t.Context(), source, ws)
	if err != nil {
		t.Fatal(err)
	}
	target := openMigratedDBCov(t)
	target.SetMaxOpenConns(1)
	resourcelifecycle.Images(target).SetReferenceProtector(&emptyDaemon{})
	dryErr := dryRunRestorePreflight(t.Context(), target, dump, nil, false)
	stats, realErr := RestoreDumpTxHooks(t.Context(), target, dump, nil)
	if dryErr != nil || realErr != nil {
		t.Fatalf("dry run and restore disagree: dry=%v real=%v", dryErr, realErr)
	}
	if len(stats.EnvironmentRebuilds) != 1 {
		t.Fatalf("rebuild not reported: %v", stats.EnvironmentRebuilds)
	}
}

// A webhook deleted on the target after the bundle was taken stays deleted:
// its token leaked, and restoring older data must not make it answer again.
func TestRestoreDump_DoesNotReviveTargetDeletedWebhook(t *testing.T) {
	source := testutil.MigratedSQLDB(t)
	execAll(t, source,
		[]any{`INSERT INTO workspaces(id,name,slug) VALUES('revoke-w','Revoke','revoke')`},
		[]any{`INSERT INTO pipelines(id,workspace_id,name,slug,definition_json,definition_hash) VALUES('revoke-p','revoke-w','Revoke','revoke','{}','hash')`},
		[]any{`INSERT INTO pipeline_webhooks(id,workspace_id,name,target_pipeline_id,token,token_hash) VALUES('revoke-hook','revoke-w','Leaked','revoke-p','redacted:revoke-hook','leaked-hash')`},
	)
	dump, err := DumpWorkspace(t.Context(), source, "revoke-w")
	if err != nil {
		t.Fatal(err)
	}
	target := testutil.MigratedSQLDB(t)
	if err := RestoreDump(t.Context(), target, dump); err != nil {
		t.Fatal(err)
	}
	execAll(t, target, []any{`UPDATE pipeline_webhooks SET deleted_at='2026-12-01T00:00:00Z', enabled=0 WHERE id='revoke-hook'`})
	stats, err := RestoreDumpTx(t.Context(), target, dump, nil)
	if err != nil {
		t.Fatal(err)
	}
	var deleted sql.NullString
	var enabled int
	if err := target.QueryRow(`SELECT deleted_at, enabled FROM pipeline_webhooks WHERE id='revoke-hook'`).Scan(&deleted, &enabled); err != nil {
		t.Fatal(err)
	}
	if !deleted.Valid || enabled != 0 {
		t.Fatalf("restore revived a deleted webhook: deleted=%v enabled=%d", deleted, enabled)
	}
	if stats.RevokedRowsKept["pipeline_webhooks"] != 1 {
		t.Fatalf("kept revocation not reported: %v", stats.RevokedRowsKept)
	}
}

// A credential deleted on the target after the bundle was taken stays deleted
// and scrubbed; the bundle's cipher does not come back.
func TestRestoreDump_DoesNotReviveTargetDeletedCredential(t *testing.T) {
	source := testutil.MigratedSQLDB(t)
	execAll(t, source,
		[]any{`INSERT INTO workspaces(id,name,slug) VALUES('revoke-cw','Revoke','revoke-c')`},
		[]any{`INSERT INTO users(id,email) VALUES('revoke-u','revoke@example.test')`},
		[]any{`INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('revoke-m','revoke-cw','revoke-u','OWNER')`},
		[]any{`INSERT INTO credentials(id,workspace_id,name,encrypted_value,created_by) VALUES('revoke-c','revoke-cw','TOKEN','leaked-cipher','revoke-u')`},
	)
	dump, err := DumpWorkspace(t.Context(), source, "revoke-cw")
	if err != nil {
		t.Fatal(err)
	}
	target := testutil.MigratedSQLDB(t)
	if err := RestoreDump(t.Context(), target, dump); err != nil {
		t.Fatal(err)
	}
	execAll(t, target, []any{`UPDATE credentials SET deleted_at='2026-12-01T00:00:00Z' WHERE id='revoke-c'`})
	stats, err := RestoreDumpTx(t.Context(), target, dump, nil)
	if err != nil {
		t.Fatal(err)
	}
	var deleted sql.NullString
	var cipher string
	if err := target.QueryRow(`SELECT deleted_at, COALESCE(encrypted_value,'') FROM credentials WHERE id='revoke-c'`).Scan(&deleted, &cipher); err != nil {
		t.Fatal(err)
	}
	if !deleted.Valid || cipher == "leaked-cipher" {
		t.Fatalf("restore revived a deleted credential: deleted=%v cipher=%q", deleted, cipher)
	}
	if stats.RevokedRowsKept["credentials"] != 1 {
		t.Fatalf("kept revocation not reported: %v", stats.RevokedRowsKept)
	}
}

// Deleting a crew retires its auto-managed sidecar credentials (#2771).
// Restoring that crew brings them back with it; a credential someone deleted
// on purpose stays deleted.
func TestRestoreDump_RevivedCrewKeepsItsServiceCredentials(t *testing.T) {
	source := openMigratedDBCov(t)
	ws, crew := seedCovWorkspace(t, source, "crew-revive")
	user := "u_cov_crew-revive"
	execAll(t, source,
		[]any{`INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('crew-revive-owner',?,?,'OWNER')`, ws, user},
		[]any{`INSERT INTO credentials(id,workspace_id,name,encrypted_value,created_by,provider,created_by_actor_type,provisioned_for_service) VALUES('crew-revive-auto',?,'PG_PASSWORD','cipher',?,'AUTO_MANAGED','system','crew-crew-revive/postgres')`, ws, user},
		[]any{`INSERT INTO credentials(id,workspace_id,name,encrypted_value,created_by) VALUES('crew-revive-manual',?,'LEAKED','cipher',?)`, ws, user},
	)
	dump, err := DumpWorkspace(t.Context(), source, ws)
	if err != nil {
		t.Fatal(err)
	}
	target := openMigratedDBCov(t)
	if err := RestoreDump(t.Context(), target, dump); err != nil {
		t.Fatal(err)
	}
	execAll(t, target,
		[]any{`UPDATE credentials SET deleted_at='2026-11-30T00:00:00Z' WHERE id='crew-revive-manual'`},
		[]any{`UPDATE agents SET deleted_at='2026-12-01T00:00:00Z' WHERE crew_id=?`, crew},
		[]any{`UPDATE crews SET deleted_at='2026-12-01T00:00:00Z' WHERE id=?`, crew},
		[]any{`UPDATE credentials SET deleted_at='2026-12-01T00:00:02Z' WHERE id='crew-revive-auto'`},
	)
	stats, err := RestoreDumpTx(t.Context(), target, dump, nil)
	if err != nil {
		t.Fatal(err)
	}
	state := func(id string) bool {
		var deleted sql.NullString
		if err := target.QueryRow(`SELECT deleted_at FROM credentials WHERE id=?`, id).Scan(&deleted); err != nil {
			t.Fatal(err)
		}
		return deleted.Valid && deleted.String != ""
	}
	var crewDeleted sql.NullString
	if err := target.QueryRow(`SELECT deleted_at FROM crews WHERE id=?`, crew).Scan(&crewDeleted); err != nil || crewDeleted.Valid {
		t.Fatalf("crew not revived: %v %v", crewDeleted, err)
	}
	if state("crew-revive-auto") {
		t.Fatal("revived crew lost its auto-managed service credential")
	}
	if !state("crew-revive-manual") {
		t.Fatal("restore revived a credential deleted on purpose")
	}
	if stats.RevokedRowsKept["credentials"] != 1 {
		t.Fatalf("kept revocation not reported: %v", stats.RevokedRowsKept)
	}
}
