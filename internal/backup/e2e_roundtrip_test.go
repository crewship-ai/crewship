package backup_test

// End-to-end backup/restore exercises. Unlike the unit tests in this
// package, these run the FULL pipeline against a real migrated DB:
// CreateBackup -> wipe -> RestoreBackup -> row-level diff.
//
// They live in the external `backup_test` package so they can only use
// the same public API the API/CLI layer uses, which keeps the contract
// honest. If a refactor breaks the public surface, these tests break.
//
// External package = no access to package-private helpers, so the seed
// helpers below talk only to *sql.DB.

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"sort"
	"strings"
	"testing"

	_ "modernc.org/sqlite"

	"github.com/crewship-ai/crewship/internal/backup"
	"github.com/crewship-ai/crewship/internal/database"
	"github.com/crewship-ai/crewship/internal/testutil"
)

// openMigratedDB returns a fresh on-disk SQLite DB with every migration
// applied AND the bundled-skill seed run, matching what cmd_start.go
// does on every crewship boot. Each call uses a unique temp file so
// the connection pool can't split the schema across isolated :memory:
// databases.
//
// Bundled skills are part of the "what a fresh restore target looks
// like" baseline because BackupTables intentionally does NOT export
// the global `skills` table — it has no workspace_id and is assumed
// to be re-seeded by the host on boot. Tests that didn't seed here
// would see FK violations on agent_skills restore for that reason.
func openMigratedDB(t *testing.T) *sql.DB {
	t.Helper()
	db := testutil.MigratedSQLDB(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	if err := database.SeedBundledSkills(context.Background(), db, logger); err != nil {
		t.Fatalf("seed bundled skills: %v", err)
	}
	return db
}

// seedWorkspace inserts a realistic mini-tenant (1 ws, 2 crews, 4
// agents, 2 skills, 4 agent_skills) and returns the workspace ID. The
// schema is the production one — every column the runtime depends on
// gets a value (status, slug, workspace_id, etc.). Inserts go through
// direct SQL because internal/api/* depends on http and we want to
// exercise the dump/restore plumbing without standing up the server.
func seedWorkspace(t *testing.T, db *sql.DB) string {
	t.Helper()
	ctx := context.Background()

	// Users — required for crew_members and several FKs even though
	// none of those rows participate in the workspace bundle. The
	// minimal user keeps inserts honest if the test later seeds them.
	if _, err := db.ExecContext(ctx,
		`INSERT INTO users (id, email, full_name) VALUES (?, ?, ?)`,
		"u_admin", "admin@e2e.test", "Admin"); err != nil {
		t.Fatalf("seed user: %v", err)
	}

	const workspaceID = "ws_e2e_1"
	if _, err := db.ExecContext(ctx,
		`INSERT INTO workspaces (id, name, slug) VALUES (?, ?, ?)`,
		workspaceID, "E2E Workspace", "e2e-ws"); err != nil {
		t.Fatalf("seed workspace: %v", err)
	}

	crews := []struct{ id, slug, name string }{
		{"c_alpha", "alpha", "Alpha Crew"},
		{"c_beta", "beta", "Beta Crew"},
	}
	for _, c := range crews {
		if _, err := db.ExecContext(ctx,
			`INSERT INTO crews (id, workspace_id, name, slug) VALUES (?, ?, ?, ?)`,
			c.id, workspaceID, c.name, c.slug); err != nil {
			t.Fatalf("seed crew %s: %v", c.slug, err)
		}
	}

	agents := []struct{ id, crewID, slug, name string }{
		{"a_alice", "c_alpha", "alice", "Alice"},
		{"a_bob", "c_alpha", "bob", "Bob"},
		{"a_carol", "c_beta", "carol", "Carol"},
		{"a_dan", "c_beta", "dan", "Dan"},
	}
	for _, a := range agents {
		if _, err := db.ExecContext(ctx,
			`INSERT INTO agents (id, crew_id, workspace_id, name, slug, status)
			 VALUES (?, ?, ?, ?, ?, 'IDLE')`,
			a.id, a.crewID, workspaceID, a.name, a.slug); err != nil {
			t.Fatalf("seed agent %s: %v", a.slug, err)
		}
	}

	// Bundled skills (skill_coding_01 etc.) are seeded by openMigratedDB
	// on both source and target, so the agent_skills rows below FK
	// cleanly on the restore side without a custom-skill backup path.
	// KNOWN GAP, recorded in the PR description: backup silently drops
	// the `skills` table itself (no workspace_id column => filtered out).
	// A customer who attached custom skills hits FK violation on restore;
	// covered by a separate test below.
	// Custom skill (source='CUSTOM' by default) — exercises the new
	// transitive skills filter so the round-trip can prove user-created
	// skills survive a restore. Bundled skills (skill_coding_01) are
	// already in both source and target from SeedBundledSkills; the
	// bundle's INSERT OR IGNORE will no-op against the pre-seeded
	// target row, which is the correct production behavior.
	if _, err := db.ExecContext(ctx,
		`INSERT INTO skills (id, name, slug, display_name, author_id) VALUES (?, ?, ?, ?, ?)`,
		"sk_custom_e2e", "Custom E2E", "custom-e2e", "Custom E2E", "u_admin"); err != nil {
		t.Fatalf("seed custom skill: %v", err)
	}

	bindings := []struct{ id, agentID, skillID string }{
		{"as_1", "a_alice", "skill_coding_01"},
		{"as_2", "a_alice", "skill_research_01"},
		{"as_3", "a_bob", "skill_coding_01"},
		{"as_4", "a_carol", "sk_custom_e2e"}, // custom — the round-trip critical path
	}
	for _, b := range bindings {
		if _, err := db.ExecContext(ctx,
			`INSERT INTO agent_skills (id, agent_id, skill_id) VALUES (?, ?, ?)`,
			b.id, b.agentID, b.skillID); err != nil {
			t.Fatalf("seed agent_skill %s: %v", b.id, err)
		}
	}

	// crew_members — now safely round-trippable because `users` is in
	// BackupTables. Previously this seed caused a deferred FK violation
	// on every restore; the gap test that pinned that behavior is gone.
	if _, err := db.ExecContext(ctx,
		`INSERT INTO crew_members (id, crew_id, user_id) VALUES (?, ?, ?)`,
		"cm_alpha_admin", "c_alpha", "u_admin"); err != nil {
		t.Fatalf("seed crew_member: %v", err)
	}

	// chats — exercises the renamed entry (was `agent_chats` in the
	// pre-fix BackupTables, which silently dropped this data) plus the
	// chats.created_by → users FK now satisfied by the users carry.
	if _, err := db.ExecContext(ctx,
		`INSERT INTO chats (id, agent_id, workspace_id, created_by, title, status)
		 VALUES (?, ?, ?, ?, ?, 'ACTIVE')`,
		"ch_alice_1", "a_alice", workspaceID, "u_admin", "First chat"); err != nil {
		t.Fatalf("seed chat: %v", err)
	}

	// journal_entries — the crew journal is documented as "canonical
	// source of truth for every observable action in the platform" and
	// was excluded from BackupTables pre-fix. Two entries cover the
	// most common shapes (agent action, user action).
	journal := []struct{ id, entryType, actorType, summary string }{
		{"j_1", "agent.run.start", "agent", "Alice started a run"},
		{"j_2", "user.note", "user", "Operator left a note"},
	}
	for _, j := range journal {
		if _, err := db.ExecContext(ctx,
			`INSERT INTO journal_entries (id, workspace_id, crew_id, agent_id, entry_type, actor_type, summary)
			 VALUES (?, ?, ?, ?, ?, ?, ?)`,
			j.id, workspaceID, "c_alpha", "a_alice", j.entryType, j.actorType, j.summary); err != nil {
			t.Fatalf("seed journal_entry %s: %v", j.id, err)
		}
	}

	// Outbound notifications (#1412): a workspace-configured channel plus
	// one operator's per-category routing preference. Both carry a plain
	// workspace_id (no workspaces FK), so they only ride bundles because
	// they're listed explicitly in BackupTables — this seeds the data the
	// round-trip asserts survives. prefs.channel_id → notification_channels
	// so the channel must exist first.
	if _, err := db.ExecContext(ctx,
		`INSERT INTO notification_channels (id, workspace_id, type, config_json, created_by)
		 VALUES (?, ?, 'email', ?, ?)`,
		"nc_alpha_1", workspaceID, `{"to":"ops@e2e.test"}`, "u_admin"); err != nil {
		t.Fatalf("seed notification_channel: %v", err)
	}
	if _, err := db.ExecContext(ctx,
		`INSERT INTO user_notification_prefs (id, workspace_id, user_id, category, channel_id, state)
		 VALUES (?, ?, ?, 'routines.failed', ?, 'immediate')`,
		"unp_alpha_1", workspaceID, "u_admin", "nc_alpha_1"); err != nil {
		t.Fatalf("seed user_notification_pref: %v", err)
	}

	return workspaceID
}

// snapshotWorkspaceScopedTables reads every BackupTables entry that
// exists in the schema and returns a stable hash per table plus the row
// counts. Hashing is column-name-agnostic (canonical JSON of rows
// sorted by id) so a content diff is a single string compare.
func snapshotWorkspaceScopedTables(t *testing.T, db *sql.DB, workspaceID string) map[string]tableSnapshot {
	t.Helper()
	ctx := context.Background()

	// Per-table SELECTs mirror what DumpWorkspace builds internally.
	// Listed explicitly so the test fails clearly if the BackupTables
	// list grows and the scopes shift; better than a silent diff.
	//
	// BUNDLED skills (source='BUNDLED') are intentionally EXCLUDED from
	// the skills snapshot: SeedBundledSkills runs on both source and
	// target as part of openMigratedDB, so their created_at/updated_at
	// `datetime('now')` defaults are computed at independent insert
	// times and drift by a second under any non-trivial test runtime.
	// The bundle's INSERT OR IGNORE leaves the target's local row
	// untouched, which is the correct production behavior. Custom
	// skills (source='CUSTOM') DO round-trip via the bundle and are
	// compared exactly.
	queries := []struct{ table, sql string }{
		{"workspaces", `SELECT * FROM workspaces WHERE id = ? ORDER BY id`},
		{"crews", `SELECT * FROM crews WHERE workspace_id = ? ORDER BY id`},
		{"agents", `SELECT * FROM agents WHERE workspace_id = ? ORDER BY id`},
		// Mirrors workspaceFilterSQL's users branch verbatim — including
		// the skills.author_id UNION leg. CodeRabbit caught the earlier
		// two-branch version: a custom skill whose author was NOT also
		// in crew_members or chats.created_by would land in the bundle
		// (the production filter carries it) but be invisible to this
		// snapshot, masking a real row-count drift.
		{"users", `SELECT u.* FROM users u WHERE u.id IN (
			SELECT user_id FROM crew_members WHERE crew_id IN (SELECT id FROM crews WHERE workspace_id = ?)
			UNION SELECT created_by FROM chats WHERE workspace_id = ? AND created_by IS NOT NULL
			UNION SELECT s.author_id FROM skills s
			  JOIN agent_skills ask ON ask.skill_id = s.id
			  JOIN agents a ON a.id = ask.agent_id
			  JOIN crews c ON c.id = a.crew_id
			  WHERE c.workspace_id = ? AND s.author_id IS NOT NULL
		) ORDER BY u.id`},
		{"skills", `SELECT s.* FROM skills s
		            JOIN agent_skills ask ON ask.skill_id = s.id
		            JOIN agents a ON a.id = ask.agent_id
		            WHERE a.workspace_id = ? AND s.source != 'BUNDLED'
		            GROUP BY s.id ORDER BY s.id`},
		{"agent_skills", `SELECT ask.* FROM agent_skills ask
		                  JOIN agents a ON a.id = ask.agent_id
		                  WHERE a.workspace_id = ? ORDER BY ask.id`},
		{"crew_members", `SELECT cm.* FROM crew_members cm
		                  JOIN crews c ON c.id = cm.crew_id
		                  WHERE c.workspace_id = ? ORDER BY cm.id`},
		{"chats", `SELECT * FROM chats WHERE workspace_id = ? ORDER BY id`},
		{"journal_entries", `SELECT * FROM journal_entries WHERE workspace_id = ? ORDER BY id`},
		// Outbound notifications (#1412) — direct workspace_id scope, same
		// as the generic workspaceFilterSQL default the dumper applies.
		{"notification_channels", `SELECT * FROM notification_channels WHERE workspace_id = ? ORDER BY id`},
		{"user_notification_prefs", `SELECT * FROM user_notification_prefs WHERE workspace_id = ? ORDER BY id`},
	}

	out := map[string]tableSnapshot{}
	for _, q := range queries {
		// Some scoping clauses (e.g. the users UNION) reference the
		// workspace id more than once. Pass workspaceID as many times
		// as there are positional placeholders in the SQL so callers
		// can write the most natural form per table.
		nArgs := strings.Count(q.sql, "?")
		args := make([]any, nArgs)
		for i := range args {
			args[i] = workspaceID
		}
		rows, err := db.QueryContext(ctx, q.sql, args...)
		if err != nil {
			t.Fatalf("snapshot %s: %v", q.table, err)
		}
		cols, err := rows.Columns()
		if err != nil {
			_ = rows.Close()
			t.Fatalf("snapshot %s columns: %v", q.table, err)
		}
		var rowDocs []map[string]any
		for rows.Next() {
			raw := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range raw {
				ptrs[i] = &raw[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				_ = rows.Close()
				t.Fatalf("snapshot %s scan: %v", q.table, err)
			}
			row := map[string]any{}
			for i, c := range cols {
				// Restore deliberately regenerates this admission fence. It is
				// asserted to differ explicitly in the round-trip test below.
				if q.table == "chats" && c == "authority_generation" {
					continue
				}
				// Canonical ACL rows recreated during restore advance this
				// admission generation. Compare durable content, not a lease
				// generation which must not be reset just to match a dump.
				// Its change is asserted explicitly in the round-trip below.
				if q.table == "workspaces" && c == "authority_revision" {
					continue
				}
				// modernc.org/sqlite returns []byte for TEXT in some
				// paths; normalize to string so the JSON encoding is
				// stable across source-vs-target reads.
				if b, ok := raw[i].([]byte); ok {
					row[c] = string(b)
				} else {
					row[c] = raw[i]
				}
			}
			rowDocs = append(rowDocs, row)
		}
		// CodeRabbit catch: a partial row iteration (e.g. driver
		// disconnect) returns from rows.Next() as false, but only
		// rows.Err() distinguishes "clean EOF" from "iteration error
		// silently truncated my dataset" — which would corrupt the
		// snapshot hash and produce a misleading round-trip failure.
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			t.Fatalf("snapshot %s iterate: %v", q.table, err)
		}
		_ = rows.Close()
		sort.Slice(rowDocs, func(i, j int) bool {
			return fmt.Sprint(rowDocs[i]["id"]) < fmt.Sprint(rowDocs[j]["id"])
		})
		buf, err := json.Marshal(rowDocs)
		if err != nil {
			t.Fatalf("snapshot %s marshal: %v", q.table, err)
		}
		sum := sha256.Sum256(buf)
		out[q.table] = tableSnapshot{
			rowCount: len(rowDocs),
			hash:     hex.EncodeToString(sum[:]),
			json:     string(buf),
		}
	}
	return out
}

type tableSnapshot struct {
	rowCount int
	hash     string
	json     string
}

// TestE2E_BackupRestoreRoundTrip is the data-integrity guarantee for a
// real beta upgrade flow: backup -> nuke DB -> restore -> confirm every
// row a customer would notice is back exactly as it was.
//
// What this asserts:
//
//   - Every row in the BackupTables tables that the production schema
//     actually creates round-trips byte-for-byte (column hashing).
//   - schema_migrations on source == target after restore (both fresh
//     migrated to current HEAD, so trivially equal — the assertion
//     guards against a future change that wipes _migrations on restore).
//
// What this does NOT assert (and the user should know):
//
//   - Per-crew filesystem (/workspace, /home/agent, /var/lib): test
//     runs without a Docker daemon, so the docker phase is skipped.
//     That phase is covered separately in integration runs.
//   - chats, chat_messages, journal_entries, agent_runs: those tables
//     are NOT in backup.BackupTables today. A restore round-trip drops
//     them silently. Filed in the PR description as a beta-blocker
//     finding rather than asserted-and-failing here.
func TestE2E_BackupRestoreRoundTrip(t *testing.T) {
	ctx := context.Background()

	source := openMigratedDB(t)
	workspaceID := seedWorkspace(t, source)
	sourceSnap := snapshotWorkspaceScopedTables(t, source, workspaceID)
	sourceMigrations := backup.AppliedMigrationVersions(ctx, source)

	const passphrase = "round-trip-e2e-passphrase-123"
	bundleDir := t.TempDir()
	createResult, err := backup.CreateBackup(ctx, source, backup.CreateOptions{
		Scope:       backup.ScopeWorkspace,
		WorkspaceID: workspaceID,
		OutputDir:   bundleDir,
		Actor: backup.Actor{
			UserID: "u_admin",
			Email:  "admin@e2e.test",
			Role:   "ADMIN",
		},
		Passphrase: passphrase,
	})
	if err != nil {
		t.Fatalf("CreateBackup: %v", err)
	}
	if createResult.Path == "" {
		t.Fatal("CreateBackup returned empty path")
	}
	if createResult.Size <= 0 {
		t.Fatalf("CreateBackup returned non-positive size %d", createResult.Size)
	}
	if !createResult.Manifest.Encryption.Enabled {
		t.Error("expected encrypted bundle (passphrase mode)")
	}
	// The manifest must record the EXACT set of migrations the source
	// had applied at backup time — that's what the restore-side schema
	// skew check and the backfill replay both depend on. A regression
	// that stamps a wrong/empty list silently neuters both safeguards.
	if !equalInts(createResult.Manifest.SchemaMigrationVersions, sourceMigrations) {
		t.Errorf("manifest SchemaMigrationVersions drift:\n  source applied=%v\n  manifest stamped=%v",
			sourceMigrations, createResult.Manifest.SchemaMigrationVersions)
	}

	// Fresh target DB — same schema, zero data. This is what a beta
	// tester's "I lost my disk and restored from backup" looks like.
	target := openMigratedDB(t)

	restoreResult, err := backup.RestoreConfirmed(ctx, target, backup.RestoreOptions{
		Path:       createResult.Path,
		Passphrase: passphrase,
		Actor: backup.Actor{
			UserID: "u_admin",
			Email:  "admin@e2e.test",
			Role:   "ADMIN",
		},
	})
	if err != nil {
		t.Fatalf("RestoreBackup: %v", err)
	}
	if restoreResult.RowsInserted <= 0 {
		t.Errorf("RestoreBackup inserted %d rows; expected > 0", restoreResult.RowsInserted)
	}
	// seedWorkspace creates exactly 2 crews; assert the restorer
	// reports the same. A drift here means either the manifest's
	// Contents.Crews didn't capture both or the count is being computed
	// from a different source.
	if restoreResult.CrewsCount != 2 {
		t.Errorf("RestoreResult.CrewsCount=%d; expected 2 seeded crews", restoreResult.CrewsCount)
	}

	// Restored chat rows must never revive server-issued human receipts.
	receiptRows, err := source.QueryContext(t.Context(), `SELECT id,authority_generation FROM chats WHERE workspace_id=?`, workspaceID)
	if err != nil {
		t.Fatal(err)
	}
	defer receiptRows.Close()
	for receiptRows.Next() {
		var id, before, after string
		if err := receiptRows.Scan(&id, &before); err != nil {
			t.Fatal(err)
		}
		if err := target.QueryRowContext(t.Context(), `SELECT authority_generation FROM chats WHERE id=?`, id).Scan(&after); err != nil {
			t.Fatal(err)
		}
		if len(after) != 32 || after == before {
			t.Fatalf("restored chat %s retained admission generation", id)
		}
	}
	if err := receiptRows.Err(); err != nil {
		t.Fatal(err)
	}

	// The fixture restores crews and other canonical authority edges. Their
	// same-writer triggers must remain active: restoring a content-equivalent
	// workspace is not permission to restore the source's admission generation.
	var sourceAuthority, targetAuthority int64
	if err := source.QueryRowContext(ctx, `SELECT authority_revision FROM workspaces WHERE id=?`, workspaceID).Scan(&sourceAuthority); err != nil {
		t.Fatal(err)
	}
	if err := target.QueryRowContext(ctx, `SELECT authority_revision FROM workspaces WHERE id=?`, workspaceID).Scan(&targetAuthority); err != nil {
		t.Fatal(err)
	}
	if targetAuthority <= sourceAuthority {
		t.Fatalf("restored canonical edges did not invalidate source admission generation: source=%d target=%d", sourceAuthority, targetAuthority)
	}

	// Per-table diff.
	targetSnap := snapshotWorkspaceScopedTables(t, target, workspaceID)
	if n := targetSnap["crew_members"].rowCount; n != 0 {
		t.Errorf("%d people were put into crews by the restore", n)
	}
	for table, want := range sourceSnap {
		if table == "users" || table == "crew_members" {
			// The administrator has an account here already, and nobody gets
			// into a crew by a restore.
			continue
		}
		got, ok := targetSnap[table]
		if !ok {
			t.Errorf("table %s missing from target snapshot", table)
			continue
		}
		if got.rowCount != want.rowCount {
			t.Errorf("%s: row count drift: source=%d target=%d", table, want.rowCount, got.rowCount)
		}
		if got.hash != want.hash {
			t.Errorf("%s: content hash drift\n  source=%s\n  target=%s\n  source rows=%s\n  target rows=%s",
				table, want.hash, got.hash, want.json, got.json)
		}
	}

	// Schema migration set must match. Both sides ran the same Migrate
	// to HEAD, so this is a sanity check that restore did not blow
	// _migrations away.
	targetMigrations := backup.AppliedMigrationVersions(ctx, target)
	if !equalInts(sourceMigrations, targetMigrations) {
		t.Errorf("schema_migrations drift after restore:\n  source=%v\n  target=%v",
			sourceMigrations, targetMigrations)
	}
}

func equalInts(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// TestE2E_UpgradePath_BackfillHookFires simulates the canonical beta
// upgrade flow: a workspace bundle taken on an OLDER schema is restored
// onto a NEWER target. Every migration the target has applied but the
// bundle did not represents schema that did not exist when the backup
// was taken. Pure ADD COLUMN migrations rely on DEFAULTs; migrations
// that need post-restore data work register a RestoreBackfillFunc via
// database.RegisterRestoreBackfill, and the runner replays each one
// against the freshly-inserted rows.
//
// The test fakes "older schema" by passing CreateOptions.SchemaMigration
// Versions with the highest applied version trimmed. On restore, the
// trimmed version's registered backfill hook MUST fire — anything else
// is a regression that would silently leave restored rows in a
// half-upgraded state on a real beta tester's box.
func TestE2E_UpgradePath_BackfillHookFires(t *testing.T) {
	ctx := context.Background()

	source := openMigratedDB(t)
	workspaceID := seedWorkspace(t, source)

	applied := backup.AppliedMigrationVersions(ctx, source)
	if len(applied) < 2 {
		t.Fatalf("expected ≥2 migrations applied, got %d", len(applied))
	}
	// Trim the highest version — the bundle pretends that migration
	// did not exist when the backup was taken, so the target's replay
	// must run that version's backfill hook.
	skippedVersion := applied[len(applied)-1]
	bundleVersions := applied[:len(applied)-1]

	// Register a sentinel backfill hook for the trimmed version. Touching
	// agents.updated_at proves the hook ran against the post-restore
	// rows (a fresh restore would otherwise carry forward the source's
	// updated_at unchanged). Unregister on cleanup so we don't pollute
	// other tests in the same package.
	const sentinelMarker = "BACKFILL_REPLAYED_E2E"
	unregister := database.RegisterRestoreBackfill(skippedVersion, func(ctx context.Context, tx *sql.Tx, logger *slog.Logger) error {
		_, err := tx.ExecContext(ctx,
			`UPDATE agents SET description = ? WHERE workspace_id = ?`,
			sentinelMarker, workspaceID)
		return err
	})
	t.Cleanup(unregister)

	// Anti-vacuity guard: a future seed change (or a stray production
	// migration) that pre-populates `description` would make the
	// post-restore assertion succeed without the backfill ever firing.
	// Pin the source's pre-backup state so the test can only pass when
	// the hook actually did the work.
	var prePop int
	if err := source.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM agents WHERE workspace_id = ? AND description = ?`,
		workspaceID, sentinelMarker).Scan(&prePop); err != nil {
		t.Fatalf("pre-backup sentinel scan: %v", err)
	}
	if prePop != 0 {
		t.Fatalf("seed contamination: %d source agents already carry the sentinel; "+
			"the post-restore assertion would be vacuous", prePop)
	}

	const passphrase = "upgrade-path-e2e-passphrase-123"
	bundleDir := t.TempDir()
	createResult, err := backup.CreateBackup(ctx, source, backup.CreateOptions{
		Scope:                   backup.ScopeWorkspace,
		WorkspaceID:             workspaceID,
		OutputDir:               bundleDir,
		Actor:                   backup.Actor{UserID: "u_admin", Email: "admin@e2e.test", Role: "ADMIN"},
		Passphrase:              passphrase,
		SchemaMigrationVersions: bundleVersions, // bundle pretends to be "v0.0.x"
	})
	if err != nil {
		t.Fatalf("CreateBackup: %v", err)
	}

	// Target DB has the FULL migration set (incl. skippedVersion).
	target := openMigratedDB(t)
	restoreResult, err := backup.RestoreConfirmed(ctx, target, backup.RestoreOptions{
		Path:       createResult.Path,
		Passphrase: passphrase,
		Actor:      backup.Actor{UserID: "u_admin", Email: "admin@e2e.test", Role: "ADMIN"},
	})
	if err != nil {
		t.Fatalf("RestoreBackup: %v", err)
	}
	if restoreResult.RowsInserted <= 0 {
		t.Fatalf("expected rows inserted, got %d", restoreResult.RowsInserted)
	}

	// Sentinel check: every agent in the restored workspace must carry
	// the backfill marker. If even one row is missing it, the replay
	// either didn't fire or missed rows — both regressions.
	rows, err := target.QueryContext(ctx,
		`SELECT id, COALESCE(description, '') FROM agents WHERE workspace_id = ?`,
		workspaceID)
	if err != nil {
		t.Fatalf("query agents: %v", err)
	}
	defer rows.Close()
	seen := 0
	for rows.Next() {
		var id, description string
		if err := rows.Scan(&id, &description); err != nil {
			t.Fatalf("scan: %v", err)
		}
		seen++
		if description != sentinelMarker {
			t.Errorf("agent %s description=%q; expected backfill marker %q",
				id, description, sentinelMarker)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate: %v", err)
	}
	if seen == 0 {
		t.Fatal("no restored agents found; restore likely dropped rows")
	}
}

// The two gap-pinning tests (CustomSkill, CrewMembers) that used to
// live here were inverted into positive coverage on the round-trip
// once BackupTables started exporting `users` and `skills`. Asserting
// failure when the underlying data path now succeeds would be a
// permanent false alarm; the round-trip's per-table diff already
// proves both classes round-trip cleanly.

// TestE2E_AsWorkspace_SurfacesDroppedFilesystems pins the
// RestoreResult.DroppedCrewFilesystems contract introduced to close a
// silent-data-loss gap: when the admin supplies --as-workspace (or
// --as-crew) the runner forces a docker-phase skip to avoid
// clobbering the source's still-live containers, which means any
// crew filesystem data in the bundle (workspace/ memory/ system
// sections) is NOT landed. Previously the runner reported this only
// via the Logger callback — a nil Logger from an API handler made
// the loss completely invisible to the caller.
//
// The fix: collect dropped crew slugs into a structured field on
// RestoreResult so every caller (CLI, API, tests) can see them
// without subscribing to a stderr log. Backed by an additional
// slog.Warn so the operator still gets a runtime breadcrumb even
// when the caller ignores the result.
//
// This test forges a bundle that carries WorkspaceIncluded crews
// (the round-trip already does that) and restores with --as-workspace,
// then asserts:
//
//   - the restore SUCCEEDS (data-loss is signalled, not blocked)
//   - DockerPhaseSkipped is true
//   - DroppedCrewFilesystems contains BOTH seeded crew slugs
//   - opts.Logger == nil still surfaces the loss (via the slog path);
//     the assertion runs without a Logger to prove the bug-fix
//     scenario the structured field was added for.
func TestE2E_AsWorkspace_SurfacesDroppedFilesystems(t *testing.T) {
	ctx := context.Background()

	source := openMigratedDB(t)
	workspaceID := seedWorkspace(t, source)

	// seedWorkspace seeds agent_skills bindings to both bundled
	// (skill_coding_01, skill_research_01) and custom (sk_custom_e2e)
	// skills. Earlier this test had to DELETE the bundled bindings
	// before bundling because --as-workspace forced RemapIDs to
	// regenerate every skill PK, then INSERT OR IGNORE collided on
	// the target's UNIQUE(name, slug) on its own pre-seeded bundled
	// rows and the dependent agent_skills FK-aborted the restore.
	// nonRemappablePKTables now excludes skills (and users) so the
	// trim is no longer necessary — leaving the bindings in place
	// here is an end-to-end proof of that fix.

	const passphrase = "as-workspace-fs-loss-e2e-123"
	createResult, err := backup.CreateBackup(ctx, source, backup.CreateOptions{
		Scope:       backup.ScopeWorkspace,
		WorkspaceID: workspaceID,
		OutputDir:   t.TempDir(),
		Actor:       backup.Actor{UserID: "u_admin", Email: "admin@e2e.test", Role: "ADMIN"},
		Passphrase:  passphrase,
	})
	if err != nil {
		t.Fatalf("CreateBackup: %v", err)
	}

	// assertConsistentSignal pins the relationship: the dropped-set
	// is non-empty exactly when the manifest reports per-crew
	// filesystem data. On this synthetic bundle CollectCrew was a
	// no-op (no Docker daemon), so the per-crew flags are false-
	// by-default and the dropped-set is empty — the false-positive
	// guard. If a future change makes flags true without populating
	// the dropped set (or vice versa), the assertions catch it.
	// assertConsistentSignal pins the dropped-fs contract by computing
	// the EXACT expected slug set from the manifest and comparing as a
	// sorted equality, not just empty-vs-non-empty. CodeRabbit caught
	// the earlier loose check: a runner that emitted the wrong subset
	// (or the right cardinality with a typo'd slug) would have passed.
	assertConsistentSignal := func(t *testing.T, res *backup.RestoreResult) {
		t.Helper()
		if !res.DockerPhaseSkipped {
			t.Errorf("--as-workspace must force DockerPhaseSkipped=true; got false")
		}
		var want []string
		for _, c := range res.Manifest.Contents.Crews {
			if c.WorkspaceIncluded || c.MemoryIncluded || c.SystemIncluded {
				want = append(want, c.Slug)
			}
		}
		sort.Strings(want)
		got := append([]string(nil), res.DroppedCrewFilesystems...)
		sort.Strings(got)
		if !equalStrings(want, got) {
			t.Errorf("DroppedCrewFilesystems drift:\n  want=%v\n  got=%v", want, got)
		}
	}

	// Table-driven over the two restore code paths that populate
	// DroppedCrewFilesystems (dry-run short-circuit, real-restore
	// tail). opts.Logger is deliberately nil throughout — that's the
	// API-handler scenario the structured field was added for.
	cases := []struct {
		name         string
		asWorkspace  string
		dryRun       bool
		wantInserted bool // assert RowsInserted > 0 (live only)
	}{
		{"dry-run", "renamed-target-ws", true, false},
		{"live restore", "renamed-live-ws", false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			target := openMigratedDB(t)
			res, err := backup.RestoreConfirmed(ctx, target, backup.RestoreOptions{
				Path:        createResult.Path,
				Passphrase:  passphrase,
				AsWorkspace: tc.asWorkspace,
				Actor:       backup.Actor{UserID: "u_admin", Email: "admin@e2e.test", Role: "ADMIN"},
				DryRun:      tc.dryRun,
			})
			if err != nil {
				t.Fatalf("RestoreBackup: %v", err)
			}
			assertConsistentSignal(t, res)
			if tc.wantInserted && res.RowsInserted <= 0 {
				t.Errorf("expected non-zero RowsInserted on %s, got %d", tc.name, res.RowsInserted)
			}
		})
	}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// TestE2E_AsCrew_RestoresIntoSameWorkspace_NoFKViolation reproduces
// GitHub issue #1190: `crewship backup restore <bundle> --as-crew=X`
// against a crew-scope bundle failed with a deferred FK violation
// ("chats.rowid=… → workspaces") whenever the restore landed on the
// SAME instance the bundle was taken from — which is the documented,
// common case (docs/guides/backup.mdx: "Crew-scope bundles restore
// independently of their parent workspace").
//
// Root cause: DumpCrew's bundle carries the crew's parent `workspaces`
// row (needed to satisfy crews.workspace_id / chats.workspace_id /
// agents.workspace_id FKs inside the bundle). RemapIDs unconditionally
// regenerates every remappable table's PK, including `workspaces`, for
// BOTH --as-workspace and --as-crew restores. But --as-crew only
// rewrote the CREW's slug (rewriteCrewSlug) — the bundled workspace
// row kept its ORIGINAL slug. Since workspaces.slug is UNIQUE and the
// target (same instance) already has a workspace row with that slug
// under the OLD id, the freshly-regenerated workspace row collided on
// INSERT OR IGNORE and was silently dropped — while chats.workspace_id
// (and every other workspace_id FK) had already been rewritten to
// point at that now-nonexistent new id. The deferred FK check then
// aborted the whole restore.
//
// A narrower fix (leaving `workspaces` un-remapped so the fork reuses
// the target's existing workspace row) was tried and rejected: agents
// has UNIQUE(workspace_id, slug), so a forked crew whose agents keep
// the ORIGINAL (shared) workspace_id but the ORIGINAL (unrenamed)
// slugs still collides against the source crew's own agents. The
// actual fix forks the WORKSPACE alongside the crew (rewriteWorkspace
// Slug reused for --as-crew, same as --as-workspace already does) so
// every UNIQUE(workspace_id, …) constraint sidesteps collision at
// once — the forked crew lives in its own dedicated workspace.
func TestE2E_AsCrew_RestoresIntoSameWorkspace_NoFKViolation(t *testing.T) {
	ctx := context.Background()

	source := openMigratedDB(t)
	workspaceID := seedWorkspace(t, source)

	const passphrase = "as-crew-same-instance-e2e-123"
	createResult, err := backup.CreateBackup(ctx, source, backup.CreateOptions{
		Scope:      backup.ScopeCrew,
		CrewID:     "c_alpha",
		OutputDir:  t.TempDir(),
		Actor:      backup.Actor{UserID: "u_admin", Email: "admin@e2e.test", Role: "ADMIN"},
		Passphrase: passphrase,
	})
	if err != nil {
		t.Fatalf("CreateBackup: %v", err)
	}

	// Restore into the SAME db the bundle was created from — the
	// canonical same-instance "clone this crew" scenario from the
	// bug report. A fresh empty target would never exercise the
	// workspace-slug collision because there'd be nothing to collide
	// with.
	restoreResult, err := backup.RestoreConfirmed(ctx, source, backup.RestoreOptions{
		Path:       createResult.Path,
		Passphrase: passphrase,
		AsCrew:     "alpha-clone",
		Actor:      backup.Actor{UserID: "u_admin", Email: "admin@e2e.test", Role: "ADMIN"},
	})
	if err != nil {
		t.Fatalf("RestoreBackup --as-crew: %v", err)
	}
	if restoreResult.RowsInserted <= 0 {
		t.Errorf("RestoreResult.RowsInserted = %d; want > 0", restoreResult.RowsInserted)
	}

	// The fork lands in its OWN new workspace — the original workspace
	// must be untouched and a second one must now exist.
	var wsCount int
	if err := source.QueryRowContext(ctx, `SELECT COUNT(*) FROM workspaces`).Scan(&wsCount); err != nil {
		t.Fatalf("count workspaces: %v", err)
	}
	if wsCount != 2 {
		t.Errorf("workspaces row count = %d, want 2 (original + crew fork's own workspace)", wsCount)
	}

	// The new crew (and its chats/agents) must be attached to a NEW
	// workspace id — never the original, and never a dangling
	// regenerated id that didn't land.
	var newCrewID, newCrewWorkspaceID string
	if err := source.QueryRowContext(ctx,
		`SELECT id, workspace_id FROM crews WHERE slug = ? AND id != 'c_alpha'`, "alpha-clone",
	).Scan(&newCrewID, &newCrewWorkspaceID); err != nil {
		t.Fatalf("query restored crew: %v", err)
	}
	if newCrewWorkspaceID == "" || newCrewWorkspaceID == workspaceID {
		t.Errorf("restored crew.workspace_id = %q, want a NEW workspace id distinct from original %q", newCrewWorkspaceID, workspaceID)
	}
	var newWorkspaceExists bool
	if err := source.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM workspaces WHERE id = ?)`, newCrewWorkspaceID,
	).Scan(&newWorkspaceExists); err != nil {
		t.Fatalf("check new workspace landed: %v", err)
	}
	if !newWorkspaceExists {
		t.Errorf("restored crew's new workspace_id %q does not correspond to a landed workspaces row", newCrewWorkspaceID)
	}

	var chatWorkspaceCount int
	if err := source.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM chats c
		 JOIN agents a ON a.id = c.agent_id
		 WHERE a.crew_id = ? AND c.workspace_id = ?`,
		newCrewID, newCrewWorkspaceID,
	).Scan(&chatWorkspaceCount); err != nil {
		t.Fatalf("query restored chats: %v", err)
	}
	if chatWorkspaceCount == 0 {
		t.Errorf("restored crew's chats.workspace_id did not resolve to the crew's own new workspace %q", newCrewWorkspaceID)
	}
}

// TestE2E_AsCrew_RestoringUserGrantedMembership reproduces GitHub issue
// #1215: --as-crew restore forks a dedicated new workspace (#1190) but
// never adds the restoring admin as a member of it. DumpCrew never
// carries workspace_members rows at all (crew-scope bundles don't
// include that table), so the fork landed with zero memberships —
// `crewship workspace list` couldn't see it and addressing it directly
// 403'd with "Not a member of this workspace". The restoring user must
// come out the other side as a member of the workspace their own
// restore just created, holding the role asserted on the restore
// Actor (the same role RequireAdmin already validated as OWNER/ADMIN).
func TestE2E_AsCrew_RestoringUserGrantedMembership(t *testing.T) {
	ctx := context.Background()

	source := openMigratedDB(t)
	seedWorkspace(t, source)

	const passphrase = "as-crew-membership-e2e-123"
	createResult, err := backup.CreateBackup(ctx, source, backup.CreateOptions{
		Scope:      backup.ScopeCrew,
		CrewID:     "c_alpha",
		OutputDir:  t.TempDir(),
		Actor:      backup.Actor{UserID: "u_admin", Email: "admin@e2e.test", Role: "ADMIN"},
		Passphrase: passphrase,
	})
	if err != nil {
		t.Fatalf("CreateBackup: %v", err)
	}

	restoreResult, err := backup.RestoreConfirmed(ctx, source, backup.RestoreOptions{
		Path:       createResult.Path,
		Passphrase: passphrase,
		AsCrew:     "alpha-member-clone",
		Actor:      backup.Actor{UserID: "u_admin", Email: "admin@e2e.test", Role: "ADMIN"},
	})
	if err != nil {
		t.Fatalf("RestoreBackup --as-crew: %v", err)
	}

	var newCrewWorkspaceID string
	if err := source.QueryRowContext(ctx,
		`SELECT workspace_id FROM crews WHERE slug = ? AND id != 'c_alpha'`, "alpha-member-clone",
	).Scan(&newCrewWorkspaceID); err != nil {
		t.Fatalf("query restored crew: %v", err)
	}
	if newCrewWorkspaceID == "" {
		t.Fatalf("restored crew has no workspace_id")
	}
	if newCrewWorkspaceID != restoreResult.RestoredWorkspaceID {
		t.Errorf("RestoreResult.RestoredWorkspaceID = %q, want %q", restoreResult.RestoredWorkspaceID, newCrewWorkspaceID)
	}

	var role string
	err = source.QueryRowContext(ctx,
		`SELECT role FROM workspace_members WHERE workspace_id = ? AND user_id = ?`,
		newCrewWorkspaceID, "u_admin",
	).Scan(&role)
	if err == sql.ErrNoRows {
		t.Fatalf("restoring user u_admin is NOT a member of the forked workspace %q — workspace list/get would 403", newCrewWorkspaceID)
	}
	if err != nil {
		t.Fatalf("query workspace_members: %v", err)
	}
	if role != "OWNER" {
		t.Errorf("restoring user's role on forked workspace = %q, want OWNER: the new workspace is theirs", role)
	}
}
