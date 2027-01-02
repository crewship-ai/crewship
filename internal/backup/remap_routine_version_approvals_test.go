package backup

import (
	"context"
	"database/sql"
	"testing"
)

// The approval of a routine version names the workspace, the routine and the
// crew. A fork has its own copy of each, and the approval must follow them or
// it would count for nothing there.
func TestRemapIDs_RoutineVersionApprovalFollowsTheFork(t *testing.T) {
	db, err := sql.Open("sqlite", "file:"+t.TempDir()+"/remap.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Exec(`
		CREATE TABLE workspaces (id TEXT PRIMARY KEY);
		CREATE TABLE crews (id TEXT PRIMARY KEY, workspace_id TEXT NOT NULL REFERENCES workspaces(id));
		CREATE TABLE pipelines (id TEXT PRIMARY KEY, workspace_id TEXT NOT NULL REFERENCES workspaces(id));
		CREATE TABLE routine_version_approvals (pipeline_id TEXT NOT NULL REFERENCES pipelines(id), workspace_id TEXT NOT NULL,
			version INTEGER NOT NULL, definition_hash TEXT NOT NULL, author_crew_id TEXT NOT NULL DEFAULT '',
			PRIMARY KEY (pipeline_id, version, definition_hash, author_crew_id));`); err != nil {
		t.Fatal(err)
	}
	dump := &DBDump{Tables: map[string][]map[string]any{
		"workspaces": {{"id": "ws_src"}},
		"crews":      {{"id": "crew_src", "workspace_id": "ws_src"}},
		"pipelines":  {{"id": "p_src", "workspace_id": "ws_src"}},
		"routine_version_approvals": {
			{"pipeline_id": "p_src", "workspace_id": "ws_src", "version": 1, "definition_hash": "h", "author_crew_id": "crew_src"},
			{"pipeline_id": "p_src", "workspace_id": "ws_src", "version": 2, "definition_hash": "h2", "author_crew_id": ""},
		},
	}}
	if err := RemapIDs(context.Background(), db, dump); err != nil {
		t.Fatalf("RemapIDs: %v", err)
	}
	id := func(table string) any { return dump.Tables[table][0]["id"] }
	if id("pipelines") == "p_src" || id("crews") == "crew_src" {
		t.Fatal("ids were not regenerated")
	}
	rows := dump.Tables["routine_version_approvals"]
	for i, row := range rows {
		if row["pipeline_id"] != id("pipelines") || row["workspace_id"] != id("workspaces") {
			t.Errorf("row %d = %v", i, row)
		}
	}
	if rows[0]["author_crew_id"] != id("crews") || rows[1]["author_crew_id"] != "" {
		t.Errorf("crews = %v, %v", rows[0]["author_crew_id"], rows[1]["author_crew_id"])
	}
}

// A backup onto another instance carries a person's approval. One from before
// the table marks the live version of each restored routine and leaves the
// target's own routines alone.
func TestRestore_RoutineVersionApprovals(t *testing.T) {
	const version = 20261225021448
	ctx := context.Background()
	source := openMigratedDBCov(t)
	ws, crew := seedCovWorkspace(t, source, "appr")
	execAll(t, source,
		[]any{`INSERT INTO pipelines(id,workspace_id,slug,name,dsl_version,definition_json,definition_hash,head_version,authored_via,author_crew_id)
			VALUES('p_appr',?,'p-appr','p','1','{}','h2',2,'user_api',?)`, ws, crew},
		[]any{`INSERT INTO routine_version_approvals(pipeline_id,workspace_id,version,definition_hash,author_crew_id,decision,approved_by,approved_at)
			VALUES('p_appr',?,1,'h1',?,'version','u_cov_appr','2026-12-25T00:00:00Z')`, ws, crew},
	)
	dump, err := DumpWorkspace(ctx, source, ws)
	if err != nil {
		t.Fatal(err)
	}
	applied := AppliedMigrationVersions(ctx, source)
	older := *dump
	older.Tables = map[string][]map[string]any{}
	for table, rows := range dump.Tables {
		if table != "routine_version_approvals" {
			older.Tables[table] = rows
		}
	}
	for name, c := range map[string]struct {
		path, want string
	}{
		"today's bundle":   {plaintextBundleFromDump(t, dump, applied), "p_appr 1 version u_cov_appr"},
		"bundle before it": {plaintextBundleFromDump(t, &older, withoutVersions(applied, version)), "p_appr 2 before_approvals nobody"},
	} {
		target := openMigratedDBCov(t)
		otherWS, _ := seedCovWorkspace(t, target, "own")
		execAll(t, target, []any{`INSERT INTO pipelines(id,workspace_id,slug,name,dsl_version,definition_json,definition_hash,head_version,authored_via)
			VALUES('p_own',?,'p-own','p','1','{}','h',1,'user_api')`, otherWS})
		if _, err := RestoreConfirmed(ctx, target, RestoreOptions{Path: c.path, Actor: covAdminActor()}); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var got string
		if err := target.QueryRow(`SELECT COALESCE(group_concat(pipeline_id||' '||version||' '||decision||' '||COALESCE(approved_by,'nobody'),', '),'') FROM routine_version_approvals`).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
}
