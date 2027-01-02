package backup

import (
	"context"
	"database/sql"
	"strings"
	"testing"

	_ "modernc.org/sqlite"
)

// newReconcileTestDB builds the minimum schema the reconciler walks:
// users (with UNIQUE email), and one table that FKs into users.id.
func newReconcileTestDB(t *testing.T) *sql.DB {
	t.Helper()
	dbPath := t.TempDir() + "/test.db"
	db, err := sql.Open("sqlite", "file:"+dbPath+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Exec(`
		CREATE TABLE users (id TEXT PRIMARY KEY, email TEXT UNIQUE);
		CREATE TABLE workspaces (id TEXT PRIMARY KEY, slug TEXT);
		CREATE TABLE crews (id TEXT PRIMARY KEY, workspace_id TEXT REFERENCES workspaces(id));
		CREATE TABLE crew_members (
			id TEXT PRIMARY KEY,
			crew_id TEXT REFERENCES crews(id),
			user_id TEXT REFERENCES users(id)
		);
		CREATE TABLE chats (
			id TEXT PRIMARY KEY,
			workspace_id TEXT REFERENCES workspaces(id),
			created_by TEXT REFERENCES users(id)
		);
	`); err != nil {
		t.Fatalf("schema: %v", err)
	}
	return db
}

func TestReconcileUsersByEmail_RewritesBundleUserIDToTargetMatch(t *testing.T) {
	ctx := context.Background()
	db := newReconcileTestDB(t)
	// Target already has admin under email X with id `u_target`.
	if _, err := db.Exec(`INSERT INTO users (id, email) VALUES ('u_target', 'admin@x.test')`); err != nil {
		t.Fatalf("seed target: %v", err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatalf("begin tx: %v", err)
	}
	defer tx.Rollback()

	dump := &DBDump{
		Tables: map[string][]map[string]any{
			"users": {
				{"id": "u_bundle", "email": "admin@x.test"},
			},
			"crew_members": {
				{"id": "cm_1", "crew_id": "c_1", "user_id": "u_bundle"},
			},
			"chats": {
				{"id": "ch_1", "workspace_id": "ws_1", "created_by": "u_bundle"},
			},
		},
	}
	remap, err := ReconcileUsersByEmail(ctx, tx, dump)
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if got, want := remap["u_bundle"], "u_target"; got != want {
		t.Errorf("remap u_bundle → got %q, want %q", got, want)
	}
	// dump's user row was rewritten in-place so INSERT OR IGNORE no-ops.
	if got := dump.Tables["users"][0]["id"]; got != "u_target" {
		t.Errorf("bundle user id not rewritten: got %v", got)
	}
	// crew_members.user_id FK rewritten.
	if got := dump.Tables["crew_members"][0]["user_id"]; got != "u_target" {
		t.Errorf("crew_members.user_id not rewritten: got %v", got)
	}
	// chats.created_by FK rewritten.
	if got := dump.Tables["chats"][0]["created_by"]; got != "u_target" {
		t.Errorf("chats.created_by not rewritten: got %v", got)
	}
}

func TestReconcileUsersByEmail_NoTargetMatchIsNoOp(t *testing.T) {
	ctx := context.Background()
	db := newReconcileTestDB(t)
	tx, err := db.Begin()
	if err != nil {
		t.Fatalf("begin tx: %v", err)
	}
	defer tx.Rollback()

	dump := &DBDump{
		Tables: map[string][]map[string]any{
			"users": {
				{"id": "u_bundle", "email": "fresh@x.test"},
			},
			"crew_members": {
				{"id": "cm_1", "user_id": "u_bundle"},
			},
		},
	}
	remap, err := ReconcileUsersByEmail(ctx, tx, dump)
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if len(remap) != 0 {
		t.Errorf("expected empty remap, got %v", remap)
	}
	// Bundle row untouched — INSERT will land with original id.
	if got := dump.Tables["users"][0]["id"]; got != "u_bundle" {
		t.Errorf("bundle user id should not be rewritten when no match; got %v", got)
	}
	if got := dump.Tables["crew_members"][0]["user_id"]; got != "u_bundle" {
		t.Errorf("FK should not be rewritten when no match; got %v", got)
	}
}

func TestReconcileUsersByEmail_SameIDSameEmailIsNoOp(t *testing.T) {
	ctx := context.Background()
	db := newReconcileTestDB(t)
	// Target has SAME id and SAME email as bundle — restoring into
	// source instance, no work to do.
	if _, err := db.Exec(`INSERT INTO users (id, email) VALUES ('u_same', 'admin@x.test')`); err != nil {
		t.Fatalf("seed: %v", err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatalf("begin tx: %v", err)
	}
	defer tx.Rollback()

	dump := &DBDump{
		Tables: map[string][]map[string]any{
			"users": {{"id": "u_same", "email": "admin@x.test"}},
		},
	}
	remap, err := ReconcileUsersByEmail(ctx, tx, dump)
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if len(remap) != 0 {
		t.Errorf("aligned bundle/target should produce empty remap, got %v", remap)
	}
}

func TestReconcileUsersByEmail_HandlesEmptyDump(t *testing.T) {
	ctx := context.Background()
	db := newReconcileTestDB(t)
	tx, err := db.Begin()
	if err != nil {
		t.Fatalf("begin tx: %v", err)
	}
	defer tx.Rollback()

	remap, err := ReconcileUsersByEmail(ctx, tx, &DBDump{Tables: map[string][]map[string]any{}})
	if err != nil {
		t.Fatalf("empty dump should be no-op, got %v", err)
	}
	if remap != nil && len(remap) != 0 {
		t.Errorf("empty dump should return nil/empty remap, got %v", remap)
	}
	// nil dump also OK.
	if _, err := ReconcileUsersByEmail(ctx, tx, nil); err != nil {
		t.Errorf("nil dump should be no-op, got %v", err)
	}
}

func TestReconcileUsersByEmail_CountDistinctExistingAccounts(t *testing.T) {
	db := newReconcileTestDB(t)
	if _, err := db.Exec("INSERT INTO users VALUES ('same','same@example.test'), ('target','other@example.test')"); err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	dump := &DBDump{Tables: map[string][]map[string]any{
		"users": {
			{"id": "same", "email": "same@example.test"},
			{"id": "same", "email": "same@example.test"},
			{"id": "old", "email": "other@example.test"},
			{"id": "new", "email": "new@example.test"},
		},
	}}
	remap, matched, err := reconcileUsersByEmail(t.Context(), tx, dump)
	if err != nil {
		t.Fatal(err)
	}
	if matched != 2 || len(remap) != 1 || remap["old"] != "target" {
		t.Fatalf("matched=%d remapped=%d", matched, len(remap))
	}
}

// Restoring "Alice@x" onto a target that holds "alice@x" is the same
// account: the bundle row is remapped onto the target's id rather than
// inserted as a second spelling the case-insensitive index refuses. Two
// target accounts sharing the address in other letters are not guessed at.
func TestReconcileUsersByEmail_MatchesTheTargetWithoutRegardToCase(t *testing.T) {
	ctx := context.Background()
	db := newReconcileTestDB(t)
	if _, err := db.Exec(`CREATE UNIQUE INDEX idx_users_email_nocase ON users(lower(email))`); err != nil {
		t.Fatalf("index: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO users (id, email) VALUES ('u_target', 'alice@x.test')`); err != nil {
		t.Fatalf("seed target: %v", err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatalf("begin tx: %v", err)
	}
	defer tx.Rollback()
	dump := &DBDump{Tables: map[string][]map[string]any{
		"users":        {{"id": "u_bundle", "email": "Alice@X.test"}},
		"crew_members": {{"id": "cm_1", "crew_id": "c_1", "user_id": "u_bundle"}},
	}}
	remap, err := ReconcileUsersByEmail(ctx, tx, dump)
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if remap["u_bundle"] != "u_target" || dump.Tables["users"][0]["id"] != "u_target" || dump.Tables["crew_members"][0]["user_id"] != "u_target" {
		t.Fatalf("case variant not remapped: remap=%v dump=%v", remap, dump.Tables)
	}
	if _, err := tx.Exec(`INSERT OR IGNORE INTO users (id, email) VALUES (?, ?)`, dump.Tables["users"][0]["id"], dump.Tables["users"][0]["email"]); err != nil {
		t.Fatalf("restored user row: %v", err)
	}
	var n int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM users`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("accounts after restore = %d (err %v), want 1", n, err)
	}
}

func TestReconcileUsersByEmail_AmbiguousTargetIsNotGuessed(t *testing.T) {
	ctx := context.Background()
	db := newReconcileTestDB(t)
	if _, err := db.Exec(`INSERT INTO users (id, email) VALUES ('t_a', 'bob@x.test'), ('t_b', 'Bob@X.test')`); err != nil {
		t.Fatalf("seed target: %v", err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatalf("begin tx: %v", err)
	}
	defer tx.Rollback()
	dump := &DBDump{Tables: map[string][]map[string]any{
		"users": {{"id": "u_bundle", "email": "BOB@X.TEST"}, {"id": "u_exact", "email": "Bob@X.test"}},
	}}
	remap, err := ReconcileUsersByEmail(ctx, tx, dump)
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if _, ok := remap["u_bundle"]; ok {
		t.Errorf("an ambiguous address was remapped: %v", remap)
	}
	if remap["u_exact"] != "t_b" {
		t.Errorf("exact spelling = %q, want t_b", remap["u_exact"])
	}
}

// Two bundle accounts that differ only in case must not both land on the
// one target account that matches them: the restore stops and names both.
func TestReconcileUsersByEmail_RefusesToMergeTwoBundleAccounts(t *testing.T) {
	ctx := context.Background()
	db := newReconcileTestDB(t)
	if _, err := db.Exec(`INSERT INTO users (id, email) VALUES ('u_target', 'alice@x.test')`); err != nil {
		t.Fatalf("seed target: %v", err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatalf("begin tx: %v", err)
	}
	defer tx.Rollback()
	dump := &DBDump{Tables: map[string][]map[string]any{
		"users": {{"id": "u_one", "email": "Alice@X.test"}, {"id": "u_two", "email": "alice@x.test"}},
	}}
	_, err = ReconcileUsersByEmail(ctx, tx, dump)
	if err == nil {
		t.Fatal("two bundle accounts were merged into one target account")
	}
	for _, addr := range []string{"Alice@X.test", "alice@x.test"} {
		if !strings.Contains(err.Error(), addr) {
			t.Errorf("error %q does not name %s", err, addr)
		}
	}
}
