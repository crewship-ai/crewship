package backup

import (
	"archive/tar"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"filippo.io/age"
	"github.com/crewship-ai/crewship/internal/backup/agetest"
)

// plaintextBundleFromDump writes an unencrypted bundle whose payload is dump
// and whose manifest anchors the dump's workspace and lists versions as the
// migrations the source had applied.
func plaintextBundleFromDump(t *testing.T, dump *DBDump, versions []int) string {
	t.Helper()
	body, err := json.Marshal(dump)
	if err != nil {
		t.Fatal(err)
	}
	m := &Manifest{
		FormatVersion:           FormatVersion,
		Scope:                   ScopeWorkspace,
		CompatibleTargets:       []Target{TargetAnyInstance},
		CreatedAt:               time.Now().UTC(),
		CreatedBy:               Actor{UserID: "u_cov"},
		SchemaMigrationVersions: versions,
		Contents: Contents{Workspace: &WorkspaceSummary{
			ID:   firstWorkspaceID(dump),
			Slug: firstWorkspaceSlug(dump),
			Name: firstWorkspaceSlug(dump),
		}},
	}
	payload := buildPayloadTarZst(t, []payloadEntry{{name: "db/dump.json", body: body}})
	return writeRawBundle(t, t.TempDir(), m, payload, WriteBundleOptions{NoEncrypt: true}, "")
}

// withoutVersions is applied minus the given versions: the manifest of a
// bundle taken before those migrations existed.
func withoutVersions(applied []int, drop ...int) []int {
	out := make([]int, 0, len(applied))
	for _, v := range applied {
		if !slices.Contains(drop, v) {
			out = append(out, v)
		}
	}
	return out
}

func countRows(t *testing.T, db *sql.DB, q string, args ...any) int {
	t.Helper()
	var n int
	if err := db.QueryRow(q, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return n
}

// the manifest is not protected by the key, so a bundle whose manifest
// says "not encrypted" must not be read when the caller brought a key.
func TestRestore_RefusesPlaintextBundleWhenKeySupplied(t *testing.T) {
	ctx := context.Background()
	m := &Manifest{
		FormatVersion:     FormatVersion,
		Scope:             ScopeWorkspace,
		CompatibleTargets: []Target{TargetAnyInstance},
		CreatedAt:         time.Now().UTC(),
		CreatedBy:         Actor{UserID: "u_cov"},
	}
	p := writeRawBundle(t, t.TempDir(), m, emptyPayloadTarZst(t), WriteBundleOptions{NoEncrypt: true}, "")

	for _, dry := range []bool{true, false} {
		for name, opts := range map[string]RestoreOptions{
			"passphrase": {Passphrase: "the-real-passphrase"},
			"identity":   {Identities: covIdentities(t)},
		} {
			opts.Path, opts.Actor, opts.DryRun = p, covAdminActor(), dry
			_, err := RestoreConfirmed(ctx, openMigratedDBCov(t), opts)
			if !errors.Is(err, ErrPlaintextBundleRefused) || !errors.Is(err, ErrInvalidManifest) {
				t.Fatalf("%s dry=%v: err = %v, want ErrPlaintextBundleRefused", name, dry, err)
			}
			if !strings.Contains(err.Error(), "Nothing was restored") {
				t.Errorf("%s: refusal does not say what happened: %v", name, err)
			}
		}
	}

	// A legacy plaintext bundle still restores when the caller says so, or
	// when no key was supplied at all.
	for name, opts := range map[string]RestoreOptions{
		"explicit legacy": {Passphrase: "x", AllowPlaintextLegacy: true},
		"no key":          {},
	} {
		opts.Path, opts.Actor, opts.DryRun = p, covAdminActor(), true
		var logged []string
		opts.Logger = func(s string) { logged = append(logged, s) }
		if _, err := RestoreConfirmed(ctx, openMigratedDBCov(t), opts); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !slices.ContainsFunc(logged, func(s string) bool { return strings.Contains(s, "unencrypted legacy bundle") }) {
			t.Errorf("%s: a plaintext restore was not reported: %v", name, logged)
		}
	}
}

func covIdentities(t *testing.T) []age.Identity {
	t.Helper()
	id, err := agetest.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	return []age.Identity{id}
}

// a bundle whose manifest names one workspace and whose payload carries
// another is refused before any write, on a dry run too, and with --replace
// the other workspace is left untouched.
func TestRestoreBackup_RefusesPayloadWorkspaceMismatch(t *testing.T) {
	ctx := context.Background()
	source := openMigratedDBCov(t)
	victimWS, victimCrew := seedCovWorkspace(t, source, "victim")
	dump, err := DumpWorkspace(ctx, source, victimWS)
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(dump)
	if err != nil {
		t.Fatal(err)
	}
	payload := buildPayloadTarZst(t, []payloadEntry{{name: "db/dump.json", body: body}})
	bundle := func(anchor WorkspaceSummary) string {
		m := &Manifest{
			FormatVersion:     FormatVersion,
			Scope:             ScopeWorkspace,
			CompatibleTargets: []Target{TargetAnyInstance},
			CreatedAt:         time.Now().UTC(),
			CreatedBy:         Actor{UserID: "u_cov"},
			Contents:          Contents{Workspace: &anchor},
		}
		return writeRawBundle(t, t.TempDir(), m, payload, WriteBundleOptions{NoEncrypt: true}, "")
	}

	for name, anchor := range map[string]WorkspaceSummary{
		"other workspace id":   {ID: "ws_mine", Slug: "cov-victim"},
		"other workspace name": {ID: victimWS, Slug: "mine"},
	} {
		p := bundle(anchor)
		for _, opts := range []RestoreOptions{{DryRun: true}, {}, {Replace: true}, {Replace: true, DryRun: true}} {
			opts.Path, opts.Actor = p, covAdminActor()
			target := openMigratedDBCov(t)
			seedCovWorkspace(t, target, "victim")
			_, err := RestoreConfirmed(ctx, target, opts)
			if !errors.Is(err, ErrPayloadWorkspaceMismatch) || !errors.Is(err, ErrInvalidManifest) {
				t.Fatalf("%s %+v: err = %v, want ErrPayloadWorkspaceMismatch", name, opts, err)
			}
			if !strings.Contains(err.Error(), anchor.ID) {
				t.Errorf("%s: refusal does not name the manifest's workspace: %v", name, err)
			}
			if n := countRows(t, target, `SELECT COUNT(*) FROM crews WHERE id = ?`, victimCrew); n != 1 {
				t.Fatalf("%s %+v: the other workspace's crew was touched (%d rows)", name, opts, n)
			}
		}
	}

	// A row of another workspace inside an otherwise matching payload.
	forged := *dump
	forged.Tables = map[string][]map[string]any{}
	for table, rows := range dump.Tables {
		forged.Tables[table] = rows
	}
	crews := slices.Clone(dump.Tables["crews"])
	foreignCrew := map[string]any{}
	for k, v := range crews[0] {
		foreignCrew[k] = v
	}
	foreignCrew["id"], foreignCrew["slug"], foreignCrew["workspace_id"] = "c_foreign", "foreign", "ws_someone_else"
	forged.Tables["crews"] = append(crews, foreignCrew)
	p := plaintextBundleFromDump(t, &forged, nil)
	_, err = RestoreConfirmed(ctx, openMigratedDBCov(t), RestoreOptions{Path: p, Actor: covAdminActor(), DryRun: true})
	if !errors.Is(err, ErrPayloadWorkspaceMismatch) || !strings.Contains(err.Error(), "crews: 1 row(s)") || !strings.Contains(err.Error(), "ws_someone_else") {
		t.Fatalf("foreign row: err = %v", err)
	}

	// The intact bundle passes.
	if _, err := RestoreConfirmed(ctx, openMigratedDBCov(t), RestoreOptions{Path: plaintextBundleFromDump(t, dump, nil), Actor: covAdminActor(), DryRun: true}); err != nil {
		t.Fatalf("an intact bundle was refused: %v", err)
	}
}

// an rc.1-rc.3 bundle predates the MCP binding approval marker and the
// routine http step approvals. Restoring it re-applies both, scoped to the
// restored workspace, while a bundle that already carries those migrations is
// restored exactly as it is.
func TestRestore_PreRC4Bundle_ReplaysMCPAndRoutineApprovals(t *testing.T) {
	ctx := context.Background()
	source := openMigratedDBCov(t)
	ws, crew := seedCovWorkspace(t, source, "prerc4")
	user, agent := "u_cov_prerc4", "a_cov_prerc4"
	// Whoever restores owns the restored workspace, so their approvals count.
	author := Actor{UserID: user, Email: "prerc4@cov.test", Role: "ADMIN"}
	const def = `{"name":"r","steps":[{"id":"one","type":"http","http":{"method":"GET","url":"https://api.partner.com/a","credential_ref":{"type":"API_KEY"}}}]}`
	execAll(t, source,
		[]any{`INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('m_prerc4',?,?,'ADMIN')`, ws, user},
		[]any{`INSERT INTO credentials(id,workspace_id,name,encrypted_value,type,provider,sensitivity,scope,status,created_by,created_at)
			VALUES('cred_prerc4',?,'key','cipher','API_KEY','CUSTOM','STANDARD','WORKSPACE','ACTIVE',?,'2026-01-01T00:00:00Z')`, ws, user},
		[]any{`INSERT INTO workspace_mcp_servers(id,workspace_id,name,display_name,transport,endpoint)
			VALUES('srv_prerc4',?,'srv','d','streamable-http','https://mcp.example.com')`, ws},
		[]any{`INSERT INTO agent_mcp_bindings(id,agent_id,mcp_server_id,mcp_server_scope,credential_id)
			VALUES('b_prerc4',?,'srv_prerc4','workspace','cred_prerc4')`, agent},
		[]any{`INSERT INTO pipelines(id,workspace_id,slug,name,dsl_version,definition_json,definition_hash,authored_via,author_crew_id)
			VALUES('p_prerc4',?,'p-prerc4','p','1','{}','h','user_api',?)`, ws, crew},
		[]any{`INSERT INTO pipeline_versions(id,pipeline_id,version,definition_json,definition_hash,author_type,author_id)
			VALUES('v_prerc4','p_prerc4',1,?,'hash1','user',?)`, def, user},
	)
	if n := countRows(t, source, `SELECT COUNT(*) FROM agent_mcp_bindings WHERE id='b_prerc4' AND credential_approved_by IS NULL`); n != 1 {
		t.Fatalf("fixture: the binding must start without an approval, as an rc.3 bundle carries it")
	}
	if n := countRows(t, source, `SELECT COUNT(*) FROM routine_http_credential_approvals`); n != 0 {
		t.Fatalf("fixture: the routine must start without step approvals")
	}
	dump, err := DumpWorkspace(ctx, source, ws)
	if err != nil {
		t.Fatal(err)
	}
	applied := AppliedMigrationVersions(ctx, source)
	approval := func(db *sql.DB) string {
		var v sql.NullString
		if err := db.QueryRow(`SELECT credential_approved_by FROM agent_mcp_bindings WHERE id='b_prerc4'`).Scan(&v); err != nil {
			t.Fatal(err)
		}
		if !v.Valid {
			return "<null>"
		}
		return v.String
	}

	t.Run("bundle predates the migrations", func(t *testing.T) {
		p := plaintextBundleFromDump(t, dump, withoutVersions(applied, 20261205151434, 20261205185757))
		dry, err := RestoreConfirmed(ctx, openMigratedDBCov(t), RestoreOptions{Path: p, Actor: author, DryRun: true})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(dry.MigrationReplays, []int{20261205151434, 20261205185757}) {
			t.Errorf("dry run MigrationReplays = %v", dry.MigrationReplays)
		}
		target := openMigratedDBCov(t)
		res, err := RestoreConfirmed(ctx, target, RestoreOptions{Path: p, Actor: author})
		if err != nil {
			t.Fatalf("restore: %v", err)
		}
		if got := approval(target); got != "legacy" {
			t.Errorf("binding credential_approved_by = %q, want legacy (what an in-place upgrade wrote)", got)
		}
		if n := countRows(t, target, `SELECT COUNT(*) FROM routine_http_credential_approvals
			WHERE pipeline_id='p_prerc4' AND credential_id='cred_prerc4' AND approved_by=? AND definition_hash='hash1'`, user); n != 1 {
			t.Errorf("routine step approvals = %d, want 1", n)
		}
		if !slices.Equal(res.MigrationReplays, []int{20261205151434, 20261205185757}) {
			t.Errorf("MigrationReplays = %v", res.MigrationReplays)
		}
	})

	t.Run("bundle already carries the migrations", func(t *testing.T) {
		target := openMigratedDBCov(t)
		res, err := RestoreConfirmed(ctx, target, RestoreOptions{Path: plaintextBundleFromDump(t, dump, applied), Actor: author})
		if err != nil {
			t.Fatalf("restore: %v", err)
		}
		if got := approval(target); got != "<null>" {
			t.Errorf("binding credential_approved_by = %q, want it restored as the bundle carries it", got)
		}
		if n := countRows(t, target, `SELECT COUNT(*) FROM routine_http_credential_approvals`); n != 0 {
			t.Errorf("approvals added to a bundle that did not predate the migration: %d", n)
		}
		if len(res.MigrationReplays) != 0 {
			t.Errorf("MigrationReplays = %v, want none", res.MigrationReplays)
		}
	})
}

// the approval replays are scoped by workspace, and a plain restore lands
// in the live workspace of the same name. The replays approve the bundle's
// rows, but a binding or routine the target already held unapproved stays
// unapproved: after the upgrade that is a deliberate state, not a gap.
func TestRestore_PreRC4Bundle_ReplayLeavesTargetOwnRowsUnapproved(t *testing.T) {
	ctx := context.Background()
	db := openMigratedDBCov(t)
	ws, crew := seedCovWorkspace(t, db, "guard")
	user, agent := "u_cov_guard", "a_cov_guard"
	const def = `{"name":"r","steps":[{"id":"one","type":"http","http":{"method":"GET","url":"https://api.partner.com/a","credential_ref":{"type":"API_KEY"}}}]}`
	execAll(t, db,
		[]any{`INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('m_guard',?,?,'ADMIN')`, ws, user},
		[]any{`INSERT INTO credentials(id,workspace_id,name,encrypted_value,type,provider,sensitivity,scope,status,created_by,created_at)
			VALUES('cred_guard',?,'key','cipher','API_KEY','CUSTOM','STANDARD','WORKSPACE','ACTIVE',?,'2026-01-01T00:00:00Z')`, ws, user},
		[]any{`INSERT INTO workspace_mcp_servers(id,workspace_id,name,display_name,transport,endpoint)
			VALUES('srv_guard',?,'srv','d','streamable-http','https://mcp.example.com')`, ws},
		[]any{`INSERT INTO workspace_mcp_servers(id,workspace_id,name,display_name,transport,endpoint)
			VALUES('srv_guard_native',?,'srv-native','d','streamable-http','https://mcp2.example.com')`, ws},
		[]any{`INSERT INTO agent_mcp_bindings(id,agent_id,mcp_server_id,mcp_server_scope,credential_id)
			VALUES('b_guard',?,'srv_guard','workspace','cred_guard')`, agent},
	)
	dump, err := DumpWorkspace(ctx, db, ws)
	if err != nil {
		t.Fatal(err)
	}
	bundle := plaintextBundleFromDump(t, dump, withoutVersions(AppliedMigrationVersions(ctx, db), 20261205151434, 20261205185757))
	// After the bundle was taken: the bundle's binding is gone here (so the
	// restore lands it), and the workspace gained its own unapproved binding
	// (a MANAGER's) and an admin-authored routine without step approvals.
	execAll(t, db,
		[]any{`DELETE FROM agent_mcp_bindings WHERE id='b_guard'`},
		[]any{`INSERT INTO agent_mcp_bindings(id,agent_id,mcp_server_id,mcp_server_scope,credential_id)
			VALUES('b_guard_native',?,'srv_guard_native','workspace','cred_guard')`, agent},
		[]any{`INSERT INTO pipelines(id,workspace_id,slug,name,dsl_version,definition_json,definition_hash,authored_via,author_crew_id)
			VALUES('p_guard_native',?,'p-guard-native','p','1','{}','h','user_api',?)`, ws, crew},
		[]any{`INSERT INTO pipeline_versions(id,pipeline_id,version,definition_json,definition_hash,author_type,author_id)
			VALUES('v_guard_native','p_guard_native',1,?,'hash1','user',?)`, def, user},
	)
	res, err := RestoreConfirmed(ctx, db, RestoreOptions{Path: bundle, Actor: covAdminActor(), postponed: true})
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	if !slices.Equal(res.MigrationReplays, []int{20261205151434, 20261205185757}) {
		t.Fatalf("MigrationReplays = %v; the replays must run for the guard to be tested", res.MigrationReplays)
	}
	approval := func(id string) string {
		var v sql.NullString
		if err := db.QueryRow(`SELECT credential_approved_by FROM agent_mcp_bindings WHERE id=?`, id).Scan(&v); err != nil {
			t.Fatalf("%s: %v", id, err)
		}
		if !v.Valid {
			return "<null>"
		}
		return v.String
	}
	if got := approval("b_guard"); got != "legacy" {
		t.Errorf("restored binding credential_approved_by = %q, want legacy", got)
	}
	if got := approval("b_guard_native"); got != "<null>" {
		t.Errorf("the target's own unapproved binding became %q; a restore must not approve it", got)
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM routine_http_credential_approvals WHERE pipeline_id='p_guard_native'`); n != 0 {
		t.Errorf("the target's own routine gained %d step approval(s) from the restore replay", n)
	}
}

// A legacy bundle can supply a new skill, or an assignment to an existing
// unowned skill. Only a skill the restore actually inserts gets an owner.
func TestRestore_SkillReplayPreservesExistingUnownedSkills(t *testing.T) {
	ctx := context.Background()
	db := openMigratedDBCov(t)
	ws, _ := seedCovWorkspace(t, db, "skillguard")
	execAll(t, db,
		[]any{`INSERT INTO skills(id,name,slug,display_name) VALUES
			('sk_new','new','new','New'), ('sk_existing','existing','existing','Existing')`},
		[]any{`INSERT INTO agent_skills(id,agent_id,skill_id) VALUES
			('as_new','a_cov_skillguard','sk_new'), ('as_existing','a_cov_skillguard','sk_existing')`},
	)
	dump, err := DumpWorkspace(ctx, db, ws)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range dump.Tables["skills"] {
		delete(row, "workspace_id")
	}
	bundle := plaintextBundleFromDump(t, dump, withoutVersions(AppliedMigrationVersions(ctx, db), replaySkillOwnership))
	// sk_existing now has no holders. sk_local was never in the bundle,
	// but the restored workspace alone holds it on the target.
	execAll(t, db,
		[]any{`DELETE FROM agent_skills WHERE id IN ('as_new','as_existing')`},
		[]any{`DELETE FROM skills WHERE id = 'sk_new'`},
		[]any{`INSERT INTO skills(id,name,slug,display_name) VALUES ('sk_local','local','local','Local')`},
		[]any{`INSERT INTO agent_skills(id,agent_id,skill_id) VALUES ('as_local','a_cov_skillguard','sk_local')`},
	)
	res, err := RestoreConfirmed(ctx, db, RestoreOptions{Path: bundle, Actor: covAdminActor()})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(res.MigrationReplays, []int{replaySkillOwnership}) {
		t.Fatalf("migration replays = %v", res.MigrationReplays)
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM skills WHERE id = 'sk_new' AND workspace_id = ?`, ws); n != 1 {
		t.Error("newly restored skill did not get its owner")
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM skills WHERE id IN ('sk_existing','sk_local') AND workspace_id IS NULL`); n != 2 {
		t.Errorf("%d of the 2 unowned skills that were here are still unowned", n)
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM skills s JOIN agent_skills h ON h.skill_id = s.id
		WHERE s.id IN ('sk_existing','sk_local') AND s.workspace_id IS NULL AND h.agent_id = 'a_cov_skillguard'`); n != 1 {
		t.Errorf("existing unowned skills still held after restore = %d, want the one assigned here", n)
	}
}

// a bundle from before 20261119175019 carries grants of tombstoned
// agents. The restore drops them, with one REVOKE audit row each, inside the
// restore transaction; a live agent's grant is kept.
func TestRestore_PreRevokeBundleDropsTombstonedAgentGrants(t *testing.T) {
	ctx := context.Background()
	source := openMigratedDBCov(t)
	ws, crew := seedCovWorkspace(t, source, "prerevoke")
	user, live := "u_cov_prerevoke", "a_cov_prerevoke"
	execAll(t, source,
		[]any{`INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('m_prerevoke',?,?,'OWNER')`, ws, user},
		[]any{`INSERT INTO credentials(id,workspace_id,name,encrypted_value,type,provider,created_by) VALUES('cred_prerevoke',?,'TOKEN','cipher','API_KEY','CUSTOM',?)`, ws, user},
		[]any{`INSERT INTO agents(id,crew_id,workspace_id,name,slug,status) VALUES('a_dead_prerevoke',?,?,'Dead','dead-prerevoke','IDLE')`, crew, ws},
		[]any{`INSERT INTO agent_credentials(id,agent_id,credential_id,env_var_name) VALUES('ac_dead_prerevoke','a_dead_prerevoke','cred_prerevoke','TOKEN')`},
		[]any{`INSERT INTO agent_credentials(id,agent_id,credential_id,env_var_name) VALUES('ac_live_prerevoke',?,'cred_prerevoke','TOKEN')`, live},
		// Tombstoned the way an rc.1 build did it: the grant stays behind.
		[]any{`UPDATE agents SET deleted_at='2026-11-01T00:00:00Z' WHERE id='a_dead_prerevoke'`},
	)
	if n := countRows(t, source, `SELECT COUNT(*) FROM agent_credentials WHERE id='ac_dead_prerevoke'`); n != 1 {
		t.Fatalf("fixture: the tombstoned agent's grant must survive in the source, as in an rc.1 bundle")
	}
	dump, err := DumpWorkspace(ctx, source, ws)
	if err != nil {
		t.Fatal(err)
	}
	applied := AppliedMigrationVersions(ctx, source)

	target := openMigratedDBCov(t)
	res, err := RestoreConfirmed(ctx, target, RestoreOptions{
		Path: plaintextBundleFromDump(t, dump, withoutVersions(applied, 20261119175019)), Actor: covAdminActor(),
	})
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	if n := countRows(t, target, `SELECT COUNT(*) FROM agent_credentials WHERE id='ac_dead_prerevoke'`); n != 0 {
		t.Error("the tombstoned agent's grant came back with the restore")
	}
	if n := countRows(t, target, `SELECT COUNT(*) FROM agent_credentials WHERE id='ac_live_prerevoke'`); n != 1 {
		t.Error("the live agent's grant was dropped")
	}
	if n := countRows(t, target, `SELECT COUNT(*) FROM credential_audit WHERE event_type='REVOKE'
		AND json_extract(metadata_json,'$.assignment_id')='ac_dead_prerevoke' AND json_extract(metadata_json,'$.restored')=1`); n != 1 {
		t.Errorf("REVOKE audit rows for the dropped grant = %d, want 1", n)
	}
	if !slices.Contains(res.MigrationReplays, 20261119175019) {
		t.Errorf("MigrationReplays = %v", res.MigrationReplays)
	}
	// The grant was inserted and then revoked, so it is not an insert shortfall.
	for _, s := range res.RowsInsertedShortfalls {
		if s.Table == "agent_credentials" {
			t.Errorf("revoked grant reported as a shortfall: %+v", s)
		}
	}
}

// the backup's id belongs to one live workspace and its name to another
// (renamed, then the old name reused). Replacing would wipe both; it is
// refused, naming both, and nothing is deleted.
func TestReplaceWorkspaceContents_RefusesWhenIDAndSlugMatchDifferentWorkspaces(t *testing.T) {
	ctx := context.Background()
	db := newReplaceTestDB(t)
	if _, err := db.Exec(`INSERT INTO workspaces (id, slug) VALUES ('ws_bundle', 'renamed'), ('ws_other', 'team')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO crews (id, workspace_id) VALUES ('c_bundle', 'ws_bundle'), ('c_other', 'ws_other')`); err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	_, err = ReplaceWorkspaceContents(ctx, tx, "ws_bundle", "team")
	_ = tx.Rollback()
	var te *RestoreTargetError
	if !errors.As(err, &te) || !errors.Is(err, ErrRestoreNameTaken) {
		t.Fatalf("err = %v, want a RestoreTargetError refusing the replace", err)
	}
	for _, want := range []string{"ws_bundle", "renamed", "ws_other", "team", "nothing was changed"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal does not name %q: %v", want, err)
		}
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM crews`); n != 2 {
		t.Errorf("crews left = %d, want 2", n)
	}

	// A deleted workspace on the id side is what the replace brings back:
	// both are wiped, as before.
	mig := openMigratedDBCov(t)
	execAll(t, mig,
		[]any{`INSERT INTO workspaces (id, name, slug, deleted_at) VALUES ('ws_old', 'Old', 'renamed-old', '2026-11-01T00:00:00Z')`},
		[]any{`INSERT INTO workspaces (id, name, slug) VALUES ('ws_new', 'New', 'team-new')`},
	)
	tx, err = mig.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	deleted, err := ReplaceWorkspaceContents(ctx, tx, "ws_old", "team-new")
	if err != nil {
		t.Fatalf("replace over a deleted id match: %v", err)
	}
	if deleted["workspaces"] != 2 {
		t.Errorf("deleted = %v, want both workspaces", deleted)
	}
}

// the restore target names every workspace a replace wipes, and refuses
// the id/name split before the restore reads the payload.
func TestValidateRestoreTarget_ReplaceNamesEveryWorkspaceItWipes(t *testing.T) {
	ctx := context.Background()
	m := &Manifest{FormatVersion: FormatVersion, Scope: ScopeWorkspace, Contents: Contents{Workspace: &WorkspaceSummary{ID: "ws_bundle", Slug: "team"}}}
	slugs := func(state SlugState) SlugLookup {
		return func(context.Context, string) (SlugState, error) { return state, nil }
	}
	byID := func(slug string, state SlugState) WorkspaceIDLookup {
		return func(context.Context, string) (string, SlugState, error) { return slug, state, nil }
	}
	for _, tc := range []struct {
		name     string
		slug     SlugState
		idSlug   string
		idState  SlugState
		refused  bool
		mentions []string
	}{
		{"same workspace", SlugLive, "team", SlugLive, false, []string{"replaces workspace team"}},
		{"renamed and name reused", SlugLive, "renamed", SlugLive, true, []string{"renamed (id ws_bundle)", "team"}},
		{"renamed, old one deleted", SlugLive, "renamed", SlugDeleted, false, []string{"two workspaces", "renamed (id ws_bundle, deleted)", "team"}},
		{"renamed, name free", SlugFree, "renamed", SlugLive, false, []string{"renamed (id ws_bundle)", "renamed back to team"}},
		{"id unknown", SlugFree, "", SlugFree, false, []string{"is not on this server"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := RestoreTargetSpec{postponed: true, Target: TargetReplace, WorkspaceByID: byID(tc.idSlug, tc.idState)}
			detail, err := ValidateRestoreTarget(ctx, m, spec, slugs(tc.slug))
			if (err != nil) != tc.refused {
				t.Fatalf("err = %v, want refused=%v", err, tc.refused)
			}
			text := detail
			if err != nil {
				text = err.Error()
				if !errors.Is(err, ErrRestoreNameTaken) {
					t.Errorf("refusal is not a conflict: %v", err)
				}
			}
			for _, want := range tc.mentions {
				if !strings.Contains(text, want) {
					t.Errorf("%q does not mention %q", text, want)
				}
			}
		})
	}
}

// The extraction's dropped absolute links reach the restore
// report, dry run included.
func TestRestoreBackup_ReportsLinksTheExtractionLeftOut(t *testing.T) {
	m := &Manifest{
		FormatVersion:     FormatVersion,
		Scope:             ScopeWorkspace,
		CompatibleTargets: []Target{TargetAnyInstance},
		CreatedAt:         time.Now().UTC(),
		CreatedBy:         Actor{UserID: "u_cov"},
	}
	payload := buildPayloadTarZst(t, []payloadEntry{
		{name: "memory/web/report.md", body: []byte("# report")},
		{name: "memory/web/runs/r1/.local/bin/tool", typeflag: tar.TypeSymlink, linkname: "/home/agent/.local/pipx/venvs/tool/bin/tool"},
	})
	p := writeRawBundle(t, t.TempDir(), m, payload, WriteBundleOptions{NoEncrypt: true}, "")
	res, err := RestoreConfirmed(context.Background(), openMigratedDBCov(t), RestoreOptions{Path: p, Actor: covAdminActor(), DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(res.Incomplete, func(it IncompleteItem) bool { return it.Kind == IncompleteLinkSkipped && it.Count == 1 }) {
		t.Fatalf("Incomplete = %+v, want the skipped link", res.Incomplete)
	}
	if ClassifyRestore(res, nil) != RestoreResultPartial {
		t.Error("a restore that leaves links out must classify as partial")
	}
}

// A bundle row skipped because the target kept its revocation
// is reported as kept, not a second time as a shortfall.
func TestExpectedInsertCountsKeeping_DiscountsKeptRevocations(t *testing.T) {
	recorded := map[string]int{"pipeline_webhooks": 3, "credentials": 1, "crews": 2}
	got := expectedInsertCountsKeeping(recorded, 0, 0, map[string]int{"pipeline_webhooks": 1, "credentials": 5})
	if got["pipeline_webhooks"] != 2 || got["credentials"] != 0 || got["crews"] != 2 {
		t.Fatalf("expected = %v", got)
	}
	if s := compareRowCounts(got, map[string]int{"pipeline_webhooks": 2, "credentials": 0, "crews": 2}); len(s) != 0 {
		t.Errorf("kept revocations reported as shortfalls: %+v", s)
	}
	if s := compareRowCounts(got, map[string]int{"pipeline_webhooks": 1, "credentials": 0, "crews": 2}); len(s) != 1 {
		t.Errorf("a shortfall the revocations do not explain must still surface: %+v", s)
	}
}

// What the data path counted reaches RestoreResult.
func TestRestoreBackup_ResultCarriesKeptRevocationsAndCreatedUsers(t *testing.T) {
	ctx := context.Background()
	source := openMigratedDBCov(t)
	execAll(t, source,
		[]any{`INSERT INTO workspaces(id,name,slug) VALUES('keep-w','Keep','keep')`},
		[]any{`INSERT INTO users(id,email) VALUES('keep-u','keep@example.test')`},
		[]any{`INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES('keep-m','keep-w','keep-u','OWNER')`},
		[]any{`INSERT INTO pipelines(id,workspace_id,name,slug,definition_json,definition_hash) VALUES('keep-p','keep-w','Keep','keep','{}','hash')`},
		[]any{`INSERT INTO pipeline_webhooks(id,workspace_id,name,target_pipeline_id,token,token_hash) VALUES('keep-hook','keep-w','Hook','keep-p','redacted:keep-hook','hash-1')`},
	)
	dump, err := DumpWorkspace(ctx, source, "keep-w")
	if err != nil {
		t.Fatal(err)
	}
	p := plaintextBundleFromDump(t, dump, AppliedMigrationVersions(ctx, source))

	target := openMigratedDBCov(t)
	first, err := RestoreConfirmed(ctx, target, RestoreOptions{Path: p, Actor: covAdminActor()})
	if err != nil {
		t.Fatalf("first restore: %v", err)
	}
	if first.UsersCreated != 1 {
		t.Errorf("UsersCreated = %d, want 1", first.UsersCreated)
	}
	execAll(t, target,
		[]any{`UPDATE pipeline_webhooks SET deleted_at='2026-12-01T00:00:00Z', enabled=0 WHERE id='keep-hook'`},
		[]any{`DELETE FROM workspace_members WHERE id='keep-m'`},
	)
	second, err := RestoreConfirmed(ctx, target, RestoreOptions{Path: p, Actor: covAdminActor()})
	if err != nil && !errors.Is(err, ErrNoOpRestore) {
		t.Fatalf("second restore: %v", err)
	}
	if second == nil || second.RevokedRowsKept["pipeline_webhooks"] != 1 {
		t.Fatalf("RevokedRowsKept = %+v", second)
	}
	if n := countRows(t, target, `SELECT COUNT(*) FROM pipeline_webhooks WHERE id='keep-hook' AND deleted_at IS NOT NULL`); n != 1 {
		t.Error("the revoked webhook was revived")
	}
}
