package database

import (
	"context"
	"database/sql"
	"io/fs"
	"path"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// replayFixture pins one connection with foreign keys off, so a test can seed
// only the rows a replay reads, and hands out transactions on that same
// connection.
type replayFixture struct {
	t    *testing.T
	conn *sql.Conn
}

func newReplayFixture(t *testing.T) *replayFixture {
	t.Helper()
	db := openMigratedTestDB(t)
	conn, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if _, err := conn.ExecContext(context.Background(), `PRAGMA foreign_keys = OFF`); err != nil {
		t.Fatal(err)
	}
	return &replayFixture{t: t, conn: conn}
}

func (f *replayFixture) exec(q string, args ...any) {
	f.t.Helper()
	if _, err := f.conn.ExecContext(context.Background(), q, args...); err != nil {
		f.t.Fatalf("%s: %v", q, err)
	}
}

func (f *replayFixture) count(q string, args ...any) int {
	f.t.Helper()
	var n int
	if err := f.conn.QueryRowContext(context.Background(), q, args...).Scan(&n); err != nil {
		f.t.Fatalf("%s: %v", q, err)
	}
	return n
}

func (f *replayFixture) replay(version int, workspaceIDs ...string) {
	f.t.Helper()
	fn := RestoreReplayFor(version)
	if fn == nil {
		f.t.Fatalf("no restore replay registered for v%d", version)
	}
	ctx := context.Background()
	tx, err := f.conn.BeginTx(ctx, nil)
	if err != nil {
		f.t.Fatal(err)
	}
	defer tx.Rollback()
	scope := NewRestoreReplayScope(workspaceIDs, []int{version})
	// Treat all fixture rows as newly inserted to exercise the workspace
	// filter independently of the insertion filter.
	for table := range scope.Inserted {
		rows, err := tx.QueryContext(ctx, "SELECT rowid FROM "+table)
		if err != nil {
			f.t.Fatal(err)
		}
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				f.t.Fatal(err)
			}
			scope.Inserted[table] = append(scope.Inserted[table], id)
		}
		if err := rows.Err(); err != nil {
			f.t.Fatal(err)
		}
		rows.Close()
	}
	if err := fn(ctx, tx, scope); err != nil {
		f.t.Fatalf("replay v%d: %v", version, err)
	}
	if err := tx.Commit(); err != nil {
		f.t.Fatal(err)
	}
}

func TestRestoreReplayFor_RegistersTheFileMigrationsThatRewriteRows(t *testing.T) {
	known := knownMigrationVersionSet()
	for _, v := range []int{20261119163553, 20261119175019, 20261205151434, 20261205185757,
		20261211090100, 20261211090200, 20261211090301, 20261211090401, 20261211100200,
		20261217183356, 20261222003000, 20261224145858, 20261225021448, privateArtifactGroupChatsVersion, agentsWithoutRunLimitVersion} {
		if RestoreReplayFor(v) == nil {
			t.Errorf("v%d has no restore replay", v)
		}
	}
	for v := range restoreReplays {
		if !known[v] {
			t.Errorf("restore replay registered for v%d, which is not a migration of this binary", v)
		}
	}
	if RestoreReplayFor(1) != nil {
		t.Error("v1 must not have a restore replay")
	}
}

// A bundle from before #5529 carries grants of tombstoned agents. The replay
// removes them (with a REVOKE audit row) in the restored workspace only, and a
// second run writes nothing.
func TestRestoreReplay_RevokesTombstonedAgentGrantsInRestoredWorkspaceOnly(t *testing.T) {
	f := newReplayFixture(t)
	for _, ws := range []string{"ws_a", "ws_b"} {
		f.exec(`INSERT INTO workspaces (id, name, slug) VALUES (?, ?, ?)`, ws, ws, strings.ReplaceAll(ws, "_", "-"))
		f.exec(`INSERT INTO credentials (id, workspace_id, name, encrypted_value, created_by) VALUES (?, ?, 'TOKEN', 'opaque', 'u')`, "cred_"+ws, ws)
		f.exec(`INSERT INTO agents (id, workspace_id, name, slug, deleted_at) VALUES (?, ?, 'Deleted', 'deleted', '2026-11-01T00:00:00Z')`, "ag_dead_"+ws, ws)
		f.exec(`INSERT INTO agents (id, workspace_id, name, slug) VALUES (?, ?, 'Live', 'live')`, "ag_live_"+ws, ws)
		f.exec(`INSERT INTO agent_credentials (id, agent_id, credential_id, env_var_name) VALUES (?, ?, ?, 'TOKEN')`, "ac_dead_"+ws, "ag_dead_"+ws, "cred_"+ws)
		f.exec(`INSERT INTO agent_credentials (id, agent_id, credential_id, env_var_name) VALUES (?, ?, ?, 'TOKEN')`, "ac_live_"+ws, "ag_live_"+ws, "cred_"+ws)
	}
	revokes := func(assignment string) int {
		return f.count(`SELECT COUNT(*) FROM credential_audit WHERE event_type = 'REVOKE'
			AND json_extract(metadata_json, '$.assignment_id') = ?`, assignment)
	}

	for pass := 0; pass < 2; pass++ {
		f.replay(20261119175019, "ws_a")
		if n := f.count(`SELECT COUNT(*) FROM agent_credentials WHERE id = 'ac_dead_ws_a'`); n != 0 {
			t.Errorf("pass %d: the tombstoned agent's grant in the restored workspace survived", pass)
		}
		if n := revokes("ac_dead_ws_a"); n != 1 {
			t.Errorf("pass %d: %d REVOKE rows for the removed grant, want exactly 1", pass, n)
		}
		if n := f.count(`SELECT COUNT(*) FROM agent_credentials WHERE id IN ('ac_live_ws_a', 'ac_live_ws_b')`); n != 2 {
			t.Errorf("pass %d: a live agent's grant was removed (%d of 2 left)", pass, n)
		}
		if n := f.count(`SELECT COUNT(*) FROM agent_credentials WHERE id = 'ac_dead_ws_b'`); n != 1 {
			t.Errorf("pass %d: the replay reached a workspace that was not restored", pass)
		}
		if n := revokes("ac_dead_ws_b"); n != 0 {
			t.Errorf("pass %d: audit written for a workspace that was not restored", pass)
		}
	}

	// No workspace: nothing happens at all.
	f.replay(20261119175019)
	if n := f.count(`SELECT COUNT(*) FROM agent_credentials WHERE id = 'ac_dead_ws_b'`); n != 1 {
		t.Error("an empty scope touched rows")
	}
}

// A bundle from before 20261205151434 lands credential_approved_by NULL. The
// replay gives restored bindings the marker an in-place upgrade gave them, and
// leaves approved bindings and other workspaces alone.
func TestRestoreReplay_MCPBindingApprovalScopedToRestoredNullBindings(t *testing.T) {
	f := newReplayFixture(t)
	for _, ws := range []string{"ws_a", "ws_b"} {
		f.exec(`INSERT INTO workspaces (id, name, slug) VALUES (?, ?, ?)`, ws, ws, strings.ReplaceAll(ws, "_", "-"))
		f.exec(`INSERT INTO agents (id, workspace_id, name, slug) VALUES (?, ?, 'A', 'a')`, "ag_"+ws, ws)
		f.exec(`INSERT INTO credentials (id, workspace_id, name, encrypted_value, type, provider, sensitivity, created_by)
			VALUES (?, ?, 'plain', 'enc', 'API_KEY', 'CUSTOM', 'STANDARD', 'u')`, "c_plain_"+ws, ws)
		f.exec(`INSERT INTO credentials (id, workspace_id, name, encrypted_value, type, provider, sensitivity, created_by)
			VALUES (?, ?, 'sealed', 'enc', 'API_KEY', 'CUSTOM', 'SEALED', 'u')`, "c_sealed_"+ws, ws)
		f.exec(`INSERT INTO workspace_mcp_servers (id, workspace_id, name, display_name, transport, endpoint)
			VALUES (?, ?, 'srv', 'd', 'streamable-http', 'https://mcp.example.com')`, "s_"+ws, ws)
		f.exec(`INSERT INTO workspace_mcp_servers (id, workspace_id, name, display_name, transport, endpoint)
			VALUES (?, ?, 'srv2', 'd', 'streamable-http', 'https://mcp.example.com')`, "s2_"+ws, ws)
		f.exec(`INSERT INTO agent_mcp_bindings (id, agent_id, mcp_server_id, mcp_server_scope, credential_id)
			VALUES (?, ?, ?, 'workspace', ?)`, "b_plain_"+ws, "ag_"+ws, "s_"+ws, "c_plain_"+ws)
		f.exec(`INSERT INTO agent_mcp_bindings (id, agent_id, mcp_server_id, mcp_server_scope, credential_id)
			VALUES (?, ?, ?, 'workspace', ?)`, "b_sealed_"+ws, "ag_"+ws, "s2_"+ws, "c_sealed_"+ws)
	}
	// An admin approval already recorded must never be overwritten.
	f.exec(`INSERT INTO workspace_mcp_servers (id, workspace_id, name, display_name, transport, endpoint)
		VALUES ('s3_ws_a', 'ws_a', 'srv3', 'd', 'streamable-http', 'https://mcp.example.com')`)
	f.exec(`INSERT INTO agent_mcp_bindings (id, agent_id, mcp_server_id, mcp_server_scope, credential_id, credential_approved_by)
		VALUES ('b_approved', 'ag_ws_a', 's3_ws_a', 'workspace', 'c_plain_ws_a', 'u-admin')`)

	approval := func(id string) string {
		t.Helper()
		var v sql.NullString
		if err := f.conn.QueryRowContext(context.Background(),
			`SELECT credential_approved_by FROM agent_mcp_bindings WHERE id = ?`, id).Scan(&v); err != nil {
			t.Fatal(err)
		}
		if !v.Valid {
			return "<null>"
		}
		return v.String
	}
	for pass := 0; pass < 2; pass++ {
		f.replay(20261205151434, "ws_a")
		for id, want := range map[string]string{
			"b_plain_ws_a":  "legacy",
			"b_sealed_ws_a": "<null>",
			"b_approved":    "u-admin",
			"b_plain_ws_b":  "<null>",
			"b_sealed_ws_b": "<null>",
		} {
			if got := approval(id); got != want {
				t.Errorf("pass %d: %s credential_approved_by = %q, want %q", pass, id, got, want)
			}
		}
	}
}

// A bundle from before 20261205185757 has no step approvals. The replay
// approves the admin-authored steps of restored routines (every step, not just
// the first), skips a routine that already has approvals, and stays inside the
// restored workspace.
func TestRestoreReplay_RoutineApprovalsScopedToRestoredRoutines(t *testing.T) {
	f := newReplayFixture(t)
	const def = `{"name":"r","steps":[
		{"id":"one","type":"http","http":{"method":"GET","url":"https://api.partner.com/a","credential_ref":{"type":"API_KEY"}}},
		{"id":"two","type":"http","http":{"method":"POST","url":"https://api.partner.com/b","credential_ref":{"type":"API_KEY"}}}]}`
	for _, ws := range []string{"ws_a", "ws_b"} {
		f.exec(`INSERT INTO workspaces (id, name, slug) VALUES (?, ?, ?)`, ws, ws, strings.ReplaceAll(ws, "_", "-"))
		f.exec(`INSERT INTO workspace_members (id, workspace_id, user_id, role) VALUES (?, ?, 'u-admin', 'ADMIN')`, "m_"+ws, ws)
		f.exec(`INSERT INTO credentials (id, workspace_id, name, type, provider, scope, status, encrypted_value, created_at, created_by)
			VALUES (?, ?, 'key', 'API_KEY', 'NONE', 'WORKSPACE', 'ACTIVE', 'x', '2026-01-01T00:00:00Z', 'u-admin')`, "cred_"+ws, ws)
		f.exec(`INSERT INTO pipelines (id, workspace_id, slug, name, dsl_version, definition_json, definition_hash, authored_via, author_crew_id)
			VALUES (?, ?, ?, ?, '1', '{}', 'h', 'user_api', '')`, "p_"+ws, ws, "p-"+ws, "p_"+ws)
		f.exec(`INSERT INTO pipeline_versions (id, pipeline_id, version, definition_json, definition_hash, author_type, author_id)
			VALUES (?, ?, 1, ?, 'hash1', 'user', 'u-admin')`, "v_"+ws, "p_"+ws, def)
	}
	// A routine that already carries an approval was approved under the
	// current rules; the replay must not add to it.
	f.exec(`INSERT INTO pipelines (id, workspace_id, slug, name, dsl_version, definition_json, definition_hash, authored_via, author_crew_id)
		VALUES ('p_approved', 'ws_a', 'p-approved', 'p_approved', '1', '{}', 'h', 'user_api', '')`)
	f.exec(`INSERT INTO pipeline_versions (id, pipeline_id, version, definition_json, definition_hash, author_type, author_id)
		VALUES ('v_approved', 'p_approved', 1, ?, 'hash2', 'user', 'u-admin')`, def)
	f.exec(`INSERT INTO routine_http_credential_approvals
		(pipeline_id, workspace_id, credential_id, credential_type, url_template, approved_by, approved_at)
		VALUES ('p_approved', 'ws_a', 'cred_ws_a', 'api_key', 'https://api.partner.com/a', 'u-admin', '2026-12-06T00:00:00Z')`)

	rows := func(pipeline string) int {
		return f.count(`SELECT COUNT(*) FROM routine_http_credential_approvals WHERE pipeline_id = ?`, pipeline)
	}
	for pass := 0; pass < 2; pass++ {
		f.replay(20261205185757, "ws_a")
		if n := rows("p_ws_a"); n != 2 {
			t.Errorf("pass %d: restored routine has %d step approvals, want 2 (one per credential step)", pass, n)
		}
		if n := f.count(`SELECT COUNT(*) FROM routine_http_credential_approvals
			WHERE pipeline_id = 'p_ws_a' AND credential_id = 'cred_ws_a' AND approved_by = 'u-admin' AND definition_hash = 'hash1'`); n != 2 {
			t.Errorf("pass %d: approvals not bound to the resolved credential and the approved version (%d)", pass, n)
		}
		if n := rows("p_approved"); n != 1 {
			t.Errorf("pass %d: a routine that already had an approval got %d rows, want 1", pass, n)
		}
		if n := rows("p_ws_b"); n != 0 {
			t.Errorf("pass %d: the replay reached a workspace that was not restored (%d rows)", pass, n)
		}
	}
}

// A bundle from before 20261119163553 can carry a live grant whose issuer held
// standing only through the page's owning crew, which is deleted or sits in
// another workspace. The replay retires it in the restored workspace only,
// leaves grants with other standing alone, and a second run changes nothing.
func TestRestoreReplay_RetiresPageGrantsOfGoneOwnerCrewInRestoredWorkspaceOnly(t *testing.T) {
	f := newReplayFixture(t)
	f.exec(`INSERT INTO users(id,email,full_name) VALUES('admin','a@x.test','A'),('dead','d@x.test','D'),('live','l@x.test','L'),('reader','r@x.test','R')`)
	for _, ws := range []string{"ws_a", "ws_b"} {
		f.exec(`INSERT INTO workspaces (id, name, slug) VALUES (?, ?, ?)`, ws, ws, strings.ReplaceAll(ws, "_", "-"))
		for _, u := range []string{"admin", "dead", "live", "reader"} {
			role := "MEMBER"
			if u == "admin" {
				role = "ADMIN"
			}
			f.exec(`INSERT INTO workspace_members(id,workspace_id,user_id,role) VALUES(?,?,?,?)`, "m_"+u+"_"+ws, ws, u, role)
		}
		// The crew was deleted before the grant rows were written, the shape
		// an rc.1 bundle lands in: no trigger ever saw the deletion.
		f.exec(`INSERT INTO crews(id,workspace_id,name,slug,deleted_at) VALUES(?,?,'Dead','dead','2026-11-01T00:00:00Z')`, "c_dead_"+ws, ws)
		f.exec(`INSERT INTO crews(id,workspace_id,name,slug) VALUES(?,?,'Live','live')`, "c_live_"+ws, ws)
		f.exec(`INSERT INTO crew_members(id,crew_id,user_id,role) VALUES(?,?,'dead','MEMBER')`, "cm_dead_"+ws, "c_dead_"+ws)
		f.exec(`INSERT INTO crew_members(id,crew_id,user_id,role) VALUES(?,?,'live','MEMBER')`, "cm_live_"+ws, "c_live_"+ws)
		f.exec(`INSERT INTO pages(id,workspace_id,slug,name,owner_crew_id,spec_json) VALUES(?,?,'p-dead','P',?,'{}')`, "p_dead_"+ws, ws, "c_dead_"+ws)
		f.exec(`INSERT INTO pages(id,workspace_id,slug,name,owner_crew_id,spec_json) VALUES(?,?,'p-live','P',?,'{}')`, "p_live_"+ws, ws, "c_live_"+ws)
		f.exec(`INSERT INTO page_grants(page_id,subject_type,subject_id,level,granted_by_user_id) VALUES
			(?,'user','reader','read','dead'),
			(?,'user','live','read','admin'),
			(?,'user','reader','read','live')`, "p_dead_"+ws, "p_dead_"+ws, "p_live_"+ws)
	}
	retired := func(page, issuer string) bool {
		t.Helper()
		return f.count(`SELECT COUNT(*) FROM page_grants WHERE page_id=? AND granted_by_user_id=? AND retired_at IS NOT NULL`, page, issuer) == 1
	}
	for _, page := range []string{"p_dead_ws_a", "p_dead_ws_b"} {
		if retired(page, "dead") {
			t.Fatalf("fixture: %s grant by the dead crew's member is already retired; the test cannot see the replay", page)
		}
	}
	for pass := 0; pass < 2; pass++ {
		f.replay(20261119163553, "ws_a")
		for _, tc := range []struct {
			page, issuer string
			want         bool
		}{
			{"p_dead_ws_a", "dead", true},   // standing only through the deleted crew
			{"p_dead_ws_a", "admin", false}, // standing from the ADMIN role
			{"p_live_ws_a", "live", false},  // live owning crew
			{"p_dead_ws_b", "dead", false},  // workspace not restored
		} {
			if got := retired(tc.page, tc.issuer); got != tc.want {
				t.Errorf("pass %d: %s by %s retired = %v, want %v", pass, tc.page, tc.issuer, got, tc.want)
			}
		}
		if n := f.count(`SELECT COUNT(*) FROM page_grant_retired_issuances WHERE page_id='p_dead_ws_a' AND granted_by_user_id='dead'`); n != 1 {
			t.Errorf("pass %d: %d retired-issuance rows for the retired grant, want 1", pass, n)
		}
	}
}

// restoreReplayFloor is the newest migration of v0.1.0-rc.1, the oldest
// release whose bundles a restore has to carry forward. A file migration at or
// below it predates every released bundle, so its transform is already in
// their rows.
const restoreReplayFloor = 20261114034219

// restoreReplayExemptions lists the file migrations above the floor whose SQL
// rewrites rows but that need no restore replay. Each entry says why. A new
// migration that rewrites rows must either register a replay in
// migrate_restore_replay.go or be listed here; the reason is what a reviewer
// checks.
var restoreReplayExemptions = map[int]string{
	20261225102642: "installation-specific upgrade evidence is consumed before serving and cannot be inferred from restored rows",
	20261114213809: "seeds crews.last_selected_image (image rollback bookkeeping) from cached_image; " +
		"a restored crew with NULL is the before-first-selection state the trigger in the same migration handles",
	20261118191400: "seeds the instance singleton run_failure_notice_state, which no workspace bundle carries (IntentExcludeRuntime)",
	20261118191401: "seeds a global feature_flags row; global flag defaults are not part of a workspace bundle",
	20261204230737: "KNOWN GAP, no replay yet: drops the old Claude release-policy assertion from crews.cached_requirements " +
		"so images requalify; a restored rc.1-rc.3 crew keeps the old assertion. Tracked as a follow-up",
	20261206165000: "crew_network_requests and this backfill shipped in the same release (rc.4, from 20261206162126); " +
		"no released bundle holds that table without this migration",
	20261209210437: "fills NULL agent_credentials.id; the AFTER INSERT trigger it creates fills restored rows the same way",
	20261218140802: "seeds the global craft_agent_tools_<app> feature_flags rows; global flag defaults are not part of a workspace bundle",
	20261218183007: "pages carry chat_document_hidden and the insert trigger hides restored unshared bindings",
	20261218140810: "updates only untouched global Craft flags outside workspace bundles",
	20261218140808: "global Craft tool defaults for an empty installation are outside workspace bundles",
	20261218140805: "rebuilds craft_agent_message_documents to add its keys; the table is excluded from bundles (IntentExcludeRuntime), so a restore brings no rows to rewrite",
	20261222010000: "turns on a global feature_flags default; global flag defaults are not part of a workspace bundle",
	20261223020000: "seeds the global artifact_client_links feature_flags row; global flag defaults are not part of a workspace bundle",
	20261224100000: "turns on a global feature_flags default; global flag defaults are not part of a workspace bundle",
	20261224040000: "seeds the global artifact_public_links feature_flags row; global flag defaults are not part of a workspace bundle",
	20261224070000: "seeds the global craft_agent_tools_deckcraft feature_flags row; global flag defaults are not part of a workspace bundle",
	20261224120000: "turns on a global feature_flags default; global flag defaults are not part of a workspace bundle",
	20261224085000: "rebuilds crew_shared_documents to widen its application check; every row is copied unchanged, so restored rows need no transform",
}

var (
	sqlCommentOrString = regexp.MustCompile(`(?s)--[^\n]*|/\*.*?\*/|'(?:[^']|'')*'`)
	sqlBlockToken      = regexp.MustCompile(`(?i);|\bBEGIN\b|\bEND\b|\bCASE\b`)
	sqlCreateTrigger   = regexp.MustCompile(`(?is)^\s*CREATE\s+(?:TEMP\s+|TEMPORARY\s+)?TRIGGER\b`)
	sqlRowWrite        = regexp.MustCompile(`(?is)^\s*(?:WITH\b.*\)\s*)?(?:UPDATE|DELETE|INSERT|REPLACE)\b`)
)

// topLevelStatements splits a migration into its top-level statements, keeping
// a trigger body (BEGIN … END) inside its CREATE TRIGGER. Comments and string
// literals are blanked first so neither can fake a keyword.
func topLevelStatements(src string) []string {
	src = sqlCommentOrString.ReplaceAllStringFunc(src, func(m string) string {
		if strings.HasPrefix(m, "'") {
			return "''"
		}
		return " "
	})
	var out []string
	start, caseDepth, triggerDepth := 0, 0, 0
	for _, loc := range sqlBlockToken.FindAllStringIndex(src, -1) {
		switch tok := strings.ToUpper(src[loc[0]:loc[1]]); tok {
		case "CASE":
			caseDepth++
		case "END":
			if caseDepth > 0 {
				caseDepth--
			} else if triggerDepth > 0 {
				triggerDepth--
			}
		case "BEGIN":
			if sqlCreateTrigger.MatchString(src[start:loc[0]]) {
				triggerDepth++
			}
		case ";":
			if triggerDepth == 0 {
				if s := strings.TrimSpace(src[start:loc[0]]); s != "" {
					out = append(out, s)
				}
				start = loc[1]
			}
		}
	}
	if s := strings.TrimSpace(src[start:]); s != "" {
		out = append(out, s)
	}
	return out
}

func TestTopLevelStatements_KeepsTriggerBodiesAndIgnoresLiterals(t *testing.T) {
	src := `-- UPDATE in a comment;
CREATE TABLE t (a TEXT DEFAULT 'x; DELETE FROM t');
CREATE TRIGGER tr AFTER INSERT ON t BEGIN
  UPDATE t SET a = CASE WHEN NEW.a = 'y' THEN 'z' ELSE NEW.a END WHERE rowid = NEW.rowid;
  DELETE FROM t WHERE a IS NULL;
END;
UPDATE t SET a = 'b';
WITH s AS (SELECT 1 AS x) INSERT INTO t SELECT x FROM s`
	got := topLevelStatements(src)
	if len(got) != 4 {
		t.Fatalf("got %d statements, want 4: %q", len(got), got)
	}
	var writes []string
	for _, s := range got {
		if sqlRowWrite.MatchString(s) {
			writes = append(writes, strings.Fields(s)[0])
		}
	}
	if strings.Join(writes, ",") != "UPDATE,WITH" {
		t.Fatalf("row-writing statements = %v, want [UPDATE WITH]", writes)
	}
}

// A file migration that rewrites existing rows only reaches the rows present
// when it runs. Rows a restore brings back from an older bundle arrive after
// it, so the migration must either declare a scoped restore replay or say
// here why none is needed. Without this, the next backfill silently repeats
// the rc.4 problem: restored data differs from upgraded data and the restore
// reports success.
func TestFileMigrationsWithDMLDeclareRestoreReplay(t *testing.T) {
	writes := map[int]string{}
	err := fs.WalkDir(migrationFS, migrationDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(p, ".sql") {
			return err
		}
		version, name, err := parseMigrationFilename(path.Base(p))
		if err != nil {
			return err
		}
		if version <= restoreReplayFloor {
			return nil
		}
		body, err := migrationFS.ReadFile(p)
		if err != nil {
			return err
		}
		for _, stmt := range topLevelStatements(string(body)) {
			if sqlRowWrite.MatchString(stmt) {
				writes[version] = name
				break
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(writes) == 0 {
		t.Fatal("found no row-writing file migrations above the floor — the scanner is broken")
	}

	versions := make([]int, 0, len(writes))
	for v := range writes {
		versions = append(versions, v)
	}
	sort.Ints(versions)
	for _, v := range versions {
		_, exempt := restoreReplayExemptions[v]
		hasReplay := RestoreReplayFor(v) != nil
		switch {
		case hasReplay && exempt:
			t.Errorf("v%d (%s) has a restore replay AND an exemption; drop the exemption", v, writes[v])
		case !hasReplay && !exempt:
			t.Errorf("v%d (%s) rewrites existing rows but declares no restore replay. Rows restored from an "+
				"older bundle will not get its transform. Register a scoped replay in migrate_restore_replay.go, "+
				"or add it to restoreReplayExemptions with the reason none is needed", v, writes[v])
		}
	}
	for v := range restoreReplayExemptions {
		if _, ok := writes[v]; !ok {
			t.Errorf("exemption for v%d matches no row-writing file migration; remove it", v)
		}
	}
	// A migration written in Go has no SQL file to scan, so its replay is held
	// only to belong to one above the floor.
	inGo := map[int]bool{}
	for _, m := range migrations {
		if m.fn != nil && m.version > restoreReplayFloor {
			inGo[m.version] = true
		}
	}
	for v := range restoreReplays {
		if _, ok := writes[v]; !ok && !inGo[v] {
			t.Errorf("restore replay for v%d matches no row-writing file migration above the floor and no migration in Go", v)
		}
	}
}

// A bundle from before 20261211090401 carries space-form run timestamps. The
// replay rewrites them to tsformat in the restored workspace only, leaves
// tsformat and unreadable values alone, and a second run changes nothing.
func TestRestoreReplay_PipelineRunTimestampsToTSFormatInRestoredWorkspaceOnly(t *testing.T) {
	f := newReplayFixture(t)
	const space, fixed = "2026-12-10 08:00:00.123", "2026-12-10T09:00:00.000000000Z"
	for _, ws := range []string{"ws_a", "ws_b"} {
		f.exec(`INSERT INTO workspaces (id, name, slug) VALUES (?, ?, ?)`, ws, ws, strings.ReplaceAll(ws, "_", "-"))
		f.exec(`INSERT INTO pipelines (id, workspace_id, slug, name, dsl_version, definition_json, definition_hash)
			VALUES (?, ?, 'rt', 'rt', '1.0', '{}', 'h')`, "pl_"+ws, ws)
		f.exec(`INSERT INTO pipeline_runs (id, workspace_id, pipeline_id, pipeline_slug, status, started_at, ended_at, created_at, updated_at)
			VALUES (?, ?, ?, 'rt', 'interrupted', ?, ?, ?, ?)`, "run_"+ws, ws, "pl_"+ws, fixed, space, fixed, space)
		f.exec(`INSERT INTO pipeline_runs (id, workspace_id, pipeline_id, pipeline_slug, status, started_at, ended_at, created_at, updated_at)
			VALUES (?, ?, ?, 'rt', 'completed', ?, 'not a time', ?, ?)`, "odd_"+ws, ws, "pl_"+ws, fixed, fixed, fixed)
	}
	value := func(id, col string) string {
		var v string
		if err := f.conn.QueryRowContext(context.Background(), `SELECT `+col+` FROM pipeline_runs WHERE id = ?`, id).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	for pass := 0; pass < 2; pass++ {
		f.replay(20261211090401, "ws_a")
		for _, col := range []string{"ended_at", "updated_at"} {
			if got := value("run_ws_a", col); got != "2026-12-10T08:00:00.123000000Z" {
				t.Errorf("pass %d: restored %s = %q, want tsformat", pass, col, got)
			}
			if got := value("run_ws_b", col); got != space {
				t.Errorf("pass %d: the replay reached a workspace that was not restored (%s = %q)", pass, col, got)
			}
		}
		if got := value("odd_ws_a", "ended_at"); got != "not a time" {
			t.Errorf("pass %d: an unreadable value was rewritten to %q", pass, got)
		}
		if got := value("odd_ws_a", "updated_at"); got != fixed {
			t.Errorf("pass %d: a tsformat value was rewritten to %q", pass, got)
		}
	}
}

// A bundle from before 20261211100200 carries links to deleted credentials.
// The replay removes grants, slot claims and crew links, and clears MCP
// bindings, in the restored workspace only; links to live credentials stay.
func TestRestoreReplay_DeletedCredentialLinksInRestoredWorkspaceOnly(t *testing.T) {
	f := newReplayFixture(t)
	for _, ws := range []string{"ws_a", "ws_b"} {
		f.exec(`INSERT INTO workspaces (id, name, slug) VALUES (?, ?, ?)`, ws, ws, strings.ReplaceAll(ws, "_", "-"))
		f.exec(`INSERT INTO users (id, email) VALUES (?, ?)`, "u_"+ws, ws+"@example.com")
		f.exec(`INSERT INTO crews (id, workspace_id, name, slug) VALUES (?, ?, 'Crew', ?)`, "crew_"+ws, ws, "crew-"+ws)
		f.exec(`INSERT INTO agents (id, crew_id, workspace_id, name, slug) VALUES (?, ?, ?, 'A', ?)`, "ag_"+ws, "crew_"+ws, ws, "agent-"+ws)
		for _, c := range []struct{ id, deleted string }{{"live", ""}, {"del", "2026-11-01T00:00:00Z"}} {
			id := "cred_" + c.id + "_" + ws
			f.exec(`INSERT INTO credentials (id, workspace_id, name, encrypted_value, created_by, deleted_at) VALUES (?, ?, ?, 'm', ?, NULLIF(?, ''))`,
				id, ws, strings.ToUpper(c.id), "u_"+ws, c.deleted)
			f.exec(`INSERT INTO agent_credentials (id, agent_id, credential_id, env_var_name) VALUES (?, ?, ?, 'ENV')`, "ac_"+id, "ag_"+ws, id)
			f.exec(`INSERT INTO credential_bindings (id, workspace_id, credential_id, scope, crew_id, slot) VALUES (?, ?, ?, 'CREW', ?, ?)`,
				"cb_"+id, ws, id, "crew_"+ws, "SLOT_"+c.id)
			f.exec(`INSERT INTO credential_crews (credential_id, crew_id) VALUES (?, ?)`, id, "crew_"+ws)
			f.exec(`INSERT INTO workspace_mcp_servers (id, workspace_id, name, display_name, transport, endpoint)
				VALUES (?, ?, ?, 'd', 'streamable-http', 'https://mcp.example.com')`, "srv_"+id, ws, "srv-"+id)
			f.exec(`INSERT INTO agent_mcp_bindings (id, agent_id, mcp_server_id, mcp_server_scope, credential_id, credential_approved_by)
				VALUES (?, ?, ?, 'workspace', ?, ?)`, "mcp_"+id, "ag_"+ws, "srv_"+id, id, "u_"+ws)
		}
	}
	links := func(id string) int {
		return f.count(`SELECT (SELECT COUNT(*) FROM agent_credentials WHERE credential_id = ?1)
			+ (SELECT COUNT(*) FROM credential_bindings WHERE credential_id = ?1)
			+ (SELECT COUNT(*) FROM credential_crews WHERE credential_id = ?1)
			+ (SELECT COUNT(*) FROM agent_mcp_bindings WHERE credential_id = ?1)`, id)
	}
	for pass := 0; pass < 2; pass++ {
		f.replay(20261211100200, "ws_a")
		if n := links("cred_del_ws_a"); n != 0 {
			t.Errorf("pass %d: %d links to the deleted credential survived in the restored workspace", pass, n)
		}
		if n := f.count(`SELECT COUNT(*) FROM agent_mcp_bindings WHERE id = 'mcp_cred_del_ws_a' AND credential_approved_by IS NULL`); n != 1 {
			t.Errorf("pass %d: the MCP binding must stay, without credential and approval", pass)
		}
		for _, id := range []string{"cred_live_ws_a", "cred_live_ws_b", "cred_del_ws_b"} {
			if n := links(id); n != 4 {
				t.Errorf("pass %d: %s has %d of 4 links (live credential or unrestored workspace)", pass, id, n)
			}
		}
	}
}

// Three row repairs of #5845: a mission stuck in RESUMING, a space-form
// escalation time, and a terminal assignment that has no work item. Each is
// repaired in the restored workspace only, and a second run changes nothing.
func TestRestoreReplay_MissionEscalationAssignmentRepairsInRestoredWorkspaceOnly(t *testing.T) {
	f := newReplayFixture(t)
	for _, ws := range []string{"ws_a", "ws_b"} {
		f.exec(`INSERT INTO workspaces (id, name, slug) VALUES (?, ?, ?)`, ws, ws, strings.ReplaceAll(ws, "_", "-"))
		f.exec(`INSERT INTO missions (id, workspace_id, crew_id, lead_agent_id, trace_id, title, status) VALUES (?, ?, 'c', 'a', ?, 'M', 'RESUMING')`, "m_"+ws, ws, "t_"+ws)
		f.exec(`INSERT INTO missions (id, workspace_id, crew_id, lead_agent_id, trace_id, title, status) VALUES (?, ?, 'c', 'a', ?, 'M', 'IN_PROGRESS')`, "run_"+ws, ws, "tr_"+ws)
		f.exec(`INSERT INTO escalations (id, workspace_id, crew_id, chat_id, from_agent_id, reason, created_at) VALUES (?, ?, 'c', 'ch', 'a', 'r', '2026-12-10 08:00:00')`, "e_"+ws, ws)
		f.exec(`INSERT INTO assignments (id, workspace_id, chat_id, assigned_by_id, assigned_to_id, task, status) VALUES (?, ?, 'ch', 'a', 'a', 't', 'COMPLETED')`, "done_"+ws, ws)
		f.exec(`INSERT INTO assignments (id, workspace_id, chat_id, assigned_by_id, assigned_to_id, task, status) VALUES (?, ?, 'ch', 'a', 'a', 't', 'QUEUED')`, "open_"+ws, ws)
	}
	for pass := 0; pass < 2; pass++ {
		for _, v := range []int{20261211090100, 20261211090200, 20261211090301} {
			f.replay(v, "ws_a")
		}
		checks := []struct {
			q    string
			want int
			what string
		}{
			{`SELECT COUNT(*) FROM missions WHERE id = 'm_ws_a' AND status = 'FAILED'`, 1, "stuck mission back to FAILED"},
			{`SELECT COUNT(*) FROM missions WHERE id = 'run_ws_a' AND status = 'IN_PROGRESS'`, 1, "a running mission untouched"},
			{`SELECT COUNT(*) FROM escalations WHERE id = 'e_ws_a' AND created_at = '2026-12-10T08:00:00Z'`, 1, "escalation time in RFC 3339"},
			{`SELECT COUNT(*) FROM assignments WHERE id = 'done_ws_a' AND work_projected_at IS NOT NULL`, 1, "terminal assignment stamped"},
			{`SELECT COUNT(*) FROM assignments WHERE id = 'open_ws_a' AND work_projected_at IS NULL`, 1, "an open assignment untouched"},
			{`SELECT COUNT(*) FROM missions WHERE id = 'm_ws_b' AND status = 'RESUMING'`, 1, "other workspace's mission untouched"},
			{`SELECT COUNT(*) FROM escalations WHERE id = 'e_ws_b' AND created_at = '2026-12-10 08:00:00'`, 1, "other workspace's escalation untouched"},
			{`SELECT COUNT(*) FROM assignments WHERE id = 'done_ws_b' AND work_projected_at IS NULL`, 1, "other workspace's assignment untouched"},
		}
		for _, c := range checks {
			if n := f.count(c.q); n != c.want {
				t.Errorf("pass %d: %s (got %d)", pass, c.what, n)
			}
		}
	}
}

// A partial restore may insert rows in other tables but none in these three.
// The workspace alone must never authorize a repair of live data.
func TestRestoreReplay_NoInsertedRowsLeavesLocalStateAlone(t *testing.T) {
	f := newReplayFixture(t)
	f.exec(`INSERT INTO workspaces(id,name,slug) VALUES('w','local','local')`)
	f.exec(`INSERT INTO escalations(id, workspace_id, crew_id, chat_id, from_agent_id, reason, created_at)
        VALUES('e','w','c','ch','a','local','2026-12-10 08:00:00')`)
	f.exec(`INSERT INTO assignments(id, workspace_id, chat_id, assigned_by_id, assigned_to_id, task, status)
        VALUES('a','w','ch','a','a','local','COMPLETED')`)
	f.exec(`INSERT INTO pipeline_runs(id,workspace_id,pipeline_id,pipeline_slug,status,started_at,ended_at,created_at,updated_at)
        VALUES('run','w','p','rt','interrupted',?1,?1,?1,?1)`, "2026-12-10 08:00:00.123")
	versions := []int{20261211090200, 20261211090301, 20261211090401}
	scope := NewRestoreReplayScope([]string{"w"}, versions)
	tx, err := f.conn.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for _, v := range versions {
		if err := RestoreReplayFor(v)(t.Context(), tx, scope); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if f.count(`SELECT count(*) FROM escalations WHERE id='e' AND created_at='2026-12-10 08:00:00'`) != 1 ||
		f.count(`SELECT count(*) FROM assignments WHERE id='a' AND work_projected_at IS NULL`) != 1 ||
		f.count(`SELECT count(*) FROM pipeline_runs WHERE id='run' AND ended_at=?1 AND updated_at=?1`, "2026-12-10 08:00:00.123") != 1 {
		t.Fatal("a replay without inserted rows changed local data")
	}
}

// A bundle from before 20261224080000 carries a chosen create limit in the
// older column only. It is kept; the earlier default is not a choice.
func TestRestoreReplay_ChatRunCreateCapInRestoredWorkspaceOnly(t *testing.T) {
	f := newReplayFixture(t)
	for ws, limit := range map[string]int{"ws_a": 7, "ws_b": 7, "ws_default": 3, "ws_chose_3": 3, "ws_saved_3": 3} {
		f.exec(`INSERT INTO workspaces (id, name, slug) VALUES (?, ?, ?)`, ws, ws, strings.ReplaceAll(ws, "_", "-"))
		f.exec(`INSERT INTO workspace_artifact_creation_policy (workspace_id, enabled, version, updated_at, chat_run_create_limit) VALUES (?, 1, 1, '2026-12-20T00:00:00Z', ?)`, ws, limit)
	}
	// The old format stores 3 even when the audit is absent or records 3 to 3.
	for ws, previous := range map[string]int{"ws_chose_3": 10, "ws_saved_3": 3} {
		f.exec(`INSERT INTO audit_logs (id, workspace_id, action, entity_type, entity_id, metadata, created_at) VALUES (?, ?, 'workspace.artifact_creation_policy.update', 'workspace', ?, json_object('previous', json_object('limits', json_object('chat_run_create_limit', ?)), 'current', json_object('limits', json_object('chat_run_create_limit', 3))), '2026-12-20T00:00:00Z')`,
			"audit_"+ws, ws, ws, previous)
	}
	for pass := 0; pass < 2; pass++ {
		f.replay(20261224080000, "ws_a", "ws_default", "ws_chose_3", "ws_saved_3")
		for ws, want := range map[string]int{"ws_a": 7, "ws_b": -1, "ws_default": 3, "ws_chose_3": 3, "ws_saved_3": 3} {
			if n := f.count(`SELECT COALESCE(chat_run_create_cap, -1) FROM workspace_artifact_creation_policy WHERE workspace_id = ?`, ws); n != want {
				t.Errorf("pass %d: %s has %d, want %d", pass, ws, n, want)
			}
		}
	}
}
