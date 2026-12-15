package backup_test

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"filippo.io/age"
	"github.com/crewship-ai/crewship/internal/backup/agetest"

	"github.com/crewship-ai/crewship/internal/backup"
	"github.com/crewship-ai/crewship/internal/database"
	"github.com/crewship-ai/crewship/internal/memory"
	"github.com/crewship-ai/crewship/internal/quiesce"
)

// A recover that fails after the database landed leaves a directory a server
// must not boot: the holds are already set and the marker makes
// `crewship start` refuse it. A finished recover leaves no marker.
func TestInstanceRecoverFailureAfterDBLeavesHoldsAndMarker(t *testing.T) {
	ctx := context.Background()
	f := newInstanceFixture(t)
	created := f.create(t, true)

	target := filepath.Join(t.TempDir(), "data")
	undo := backup.SetAfterRecoveryHeldForTest(func() error { return errors.New("injected failure after the database landed") })
	_, err := backup.RecoverInstance(ctx, backup.RecoverOptions{BundlePath: created.Path, Identities: []age.Identity{f.identity}, DataDir: target})
	undo()
	if err == nil || !strings.Contains(err.Error(), "injected failure") {
		t.Fatalf("recover err = %v, want the injected failure", err)
	}
	if err := backup.CheckRecoveryIncomplete(target); !errors.Is(err, backup.ErrRecoveryIncomplete) || !strings.Contains(err.Error(), "crewship recover") {
		t.Fatalf("CheckRecoveryIncomplete after a failed recover = %v, want ErrRecoveryIncomplete", err)
	}
	db, err := database.Open("file:" + filepath.Join(target, "crewship.db"))
	if err != nil {
		t.Fatal(err)
	}
	holds, err := quiesce.ReadHolds(ctx, db.DB)
	_ = db.Close()
	if err != nil {
		t.Fatal(err)
	}
	held := map[string]bool{}
	for _, h := range holds {
		held[h.Key] = true
	}
	for _, k := range []string{quiesce.HoldQueue, quiesce.HoldRoutines, quiesce.HoldWebhooks} {
		if !held[k] {
			t.Errorf("hold %s is not set in the database a failed recover left (holds %+v)", k, holds)
		}
	}

	done := filepath.Join(t.TempDir(), "data")
	if _, err := backup.RecoverInstance(ctx, backup.RecoverOptions{BundlePath: created.Path, Identities: []age.Identity{f.identity}, DataDir: done}); err != nil {
		t.Fatal(err)
	}
	if err := backup.CheckRecoveryIncomplete(done); err != nil {
		t.Fatalf("a finished recover left its marker: %v", err)
	}
}

// A refused recover (here: a wrong key) writes nothing a rerun would trip on.
func TestInstanceRecoverRefusalLeavesNoMarker(t *testing.T) {
	f := newInstanceFixture(t)
	created := f.create(t, true)
	other, err := agetest.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "data")
	if _, err := backup.RecoverInstance(t.Context(), backup.RecoverOptions{BundlePath: created.Path, Identities: []age.Identity{other}, DataDir: target}); err == nil {
		t.Fatal("recover with a wrong key succeeded")
	}
	if entries, _ := os.ReadDir(target); len(entries) > 0 {
		t.Fatalf("a refused recover left %d entries (first %s)", len(entries), entries[0].Name())
	}
}

// Setup, reset and verification links the source mailed out must not work
// on the recovered instance; queued assignments and running missions are
// counted in the queue hold.
func TestRecoverInstance_DropsPendingVerificationTokens(t *testing.T) {
	ctx := context.Background()
	f := newInstanceFixture(t)
	for _, q := range []string{
		`INSERT INTO verification_tokens (identifier, token, expires, purpose) VALUES ('new@e2e.test', 'tok-setup', '2099-01-01T00:00:00Z', 'account_setup')`,
		`INSERT INTO verification_tokens (identifier, token, expires, purpose) VALUES ('admin@e2e.test', 'tok-reset', '2099-01-01T00:00:00Z', 'password_reset')`,
		`INSERT INTO chats (id, agent_id, workspace_id, created_by, title) VALUES ('hold-chat', 'a_alice', 'ws_e2e_1', 'u_admin', 'held')`,
		`INSERT INTO assignments (id, workspace_id, chat_id, assigned_by_id, assigned_to_id, task, status) VALUES ('as_q', 'ws_e2e_1', 'hold-chat', 'a_alice', 'a_alice', 'queued work', 'QUEUED')`,
		`INSERT INTO missions (id, workspace_id, crew_id, lead_agent_id, trace_id, title, status) VALUES ('m_run', 'ws_e2e_1', 'c_alpha', 'a_alice', 'trace-held', 'running', 'IN_PROGRESS')`,
	} {
		if _, err := f.db.ExecContext(ctx, q); err != nil {
			t.Fatalf("%v\n%s", err, q)
		}
	}
	created := f.create(t, true)
	dataDir := filepath.Join(t.TempDir(), "data")
	rep, err := backup.RecoverInstance(ctx, backup.RecoverOptions{BundlePath: created.Path, Identities: []age.Identity{f.identity}, DataDir: dataDir})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(rep.RuntimeReset, "|"), "verification links (2)") {
		t.Errorf("runtime reset does not report the dropped links: %v", rep.RuntimeReset)
	}
	db, err := database.Open("file:" + rep.DatabasePath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM verification_tokens`).Scan(&n); err != nil || n != 0 {
		t.Errorf("verification tokens after recover = %d (%v), want 0", n, err)
	}
	for _, h := range rep.Holds {
		if h.Key == quiesce.HoldQueue && (h.Count < 2 || !strings.Contains(h.Detail, "1 queued assignment(s) and 1 mission(s)")) {
			t.Errorf("queue hold does not count the assignment and the mission: %+v", h)
		}
	}
}

// An unfinished memory write recorded under the source's storage root must
// not stop the recovered instance from booting under a different data dir.
func TestRecoverInstance_PendingMemoryIntentUnderDifferentRootBoots(t *testing.T) {
	ctx := context.Background()
	f := newInstanceFixture(t)
	notes := filepath.Join(f.paths.Output, "crews", "c_lab", "notes.md")
	sum := sha256Hex([]byte("working notes"))
	insert := `INSERT INTO memory_mutations (id, workspace_id, path, canonical_path, operation_id, request_sha256, op, new_revision, target_sha256, state, recorded_at)
		VALUES (?, 'ws_lab', ?, ?, ?, 'req', 'replace', 1, ?, 'intent', '2026-12-01T00:00:00Z')`
	if _, err := f.db.ExecContext(ctx, insert, "mm_rebase", "crews/c_lab/notes.md", notes, "op-1", sum); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(ctx, insert, "mm_gone", "elsewhere.md", "/nowhere/at/all/elsewhere.md", "op-2", sum); err != nil {
		t.Fatal(err)
	}
	created := f.create(t, true)
	dataDir := filepath.Join(t.TempDir(), "data")
	rep, err := backup.RecoverInstance(ctx, backup.RecoverOptions{BundlePath: created.Path, Identities: []age.Identity{f.identity}, DataDir: dataDir})
	if err != nil {
		t.Fatal(err)
	}
	db, err := database.Open("file:" + rep.DatabasePath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var canonical, state string
	if err := db.QueryRow(`SELECT canonical_path, state FROM memory_mutations WHERE id = 'mm_rebase'`).Scan(&canonical, &state); err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(dataDir, "output", "crews", "c_lab", "notes.md"); canonical != want || state != "intent" {
		t.Errorf("rebased intent = %s (%s), want %s (intent)", canonical, state, want)
	}
	if err := db.QueryRow(`SELECT state FROM memory_mutations WHERE id = 'mm_gone'`).Scan(&state); err != nil || state != "conflicted" {
		t.Errorf("unmappable intent state = %q (%v), want conflicted", state, err)
	}
	if _, _, err := memory.RecoverPendingUnderRoot(ctx, db.DB, filepath.Join(dataDir, "memory", "versions"), filepath.Join(dataDir, "output")); err != nil {
		t.Fatalf("boot memory recovery under the recovered root: %v", err)
	}
}

// Observed on a real upgrade: persona history rows never had a version-store object.
// The backup must not call them missing, the drill must not fail on them,
// and recover keeps them as references instead of pointing them at files
// that never existed.
func TestInstancePersonaHistoryIsReferenceNotMissing(t *testing.T) {
	ctx := context.Background()
	f := newInstanceFixture(t)
	persona := "/srv/source/output/crews/c_lab/shared/.memory/PERSONA.md"
	for i, body := range []string{"persona one", "persona two"} {
		if _, err := f.db.ExecContext(ctx, `INSERT INTO memory_versions (id, workspace_id, path, tier, sha256, bytes, payload_ref)
			VALUES (?, 'ws_lab', ?, 'persona', ?, ?, ?)`, "mv_persona_"+string(rune('a'+i)), persona, sha256Hex([]byte(body)), len(body), persona); err != nil {
			t.Fatal(err)
		}
	}
	created := f.create(t, true)
	if n := created.Manifest.Contents.MemoryBlobsMissing; n != 0 {
		t.Fatalf("backup counts %d persona reference(s) as missing memory content", n)
	}
	for _, it := range created.Manifest.Contents.Incomplete {
		if it.Kind == backup.IncompleteMemoryBlobMissing {
			t.Fatalf("backup reports persona references as missing: %+v", it)
		}
	}

	dataDir := filepath.Join(t.TempDir(), "data")
	rep, err := backup.RecoverInstance(ctx, backup.RecoverOptions{BundlePath: created.Path, Identities: []age.Identity{f.identity}, DataDir: dataDir})
	if err != nil {
		t.Fatal(err)
	}
	if rep.PersonaReferences != 2 {
		t.Errorf("persona references kept = %d, want 2 (notes %v)", rep.PersonaReferences, rep.Notes)
	}
	db, err := database.Open("file:" + rep.DatabasePath)
	if err != nil {
		t.Fatal(err)
	}
	var personaRef, learnedRef string
	if err := db.QueryRow(`SELECT payload_ref FROM memory_versions WHERE id = 'mv_persona_a'`).Scan(&personaRef); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT payload_ref FROM memory_versions WHERE id = 'mv1'`).Scan(&learnedRef); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	if personaRef != persona {
		t.Errorf("persona reference rewritten to %s", personaRef)
	}
	if want := filepath.Join(dataDir, "memory", "versions", f.memSHA[:2], f.memSHA); learnedRef != want {
		t.Errorf("learned version payload_ref = %s, want %s", learnedRef, want)
	}

	drill, err := backup.DrillInstance(ctx, backup.DrillOptions{BundlePath: created.Path, Identities: []age.Identity{f.identity}, TempRoot: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range drill.Checks {
		if c.Name == backup.DrillCheckMemory && (c.Status != backup.DrillStatusOK || !strings.Contains(c.Detail, "2 earlier persona version(s)")) {
			t.Errorf("memory_loads = %s: %s", c.Status, c.Detail)
		}
	}
}

// A database migrated by a release that added a migration between two this
// binary knows is refused before anything is written, like a higher one.
func TestRecoverInstance_RefusesUnknownVersionBelowMax(t *testing.T) {
	ctx := context.Background()
	f := newInstanceFixture(t)
	gap := 0
	for v := database.MaxKnownMigrationVersion() - 1; v > 0; v-- {
		if len(database.UnknownVersions([]int{v})) == 1 {
			gap = v
			break
		}
	}
	if _, err := f.db.ExecContext(ctx, `INSERT INTO _migrations (version, name) VALUES (?, 'from_a_sibling_release')`, gap); err != nil {
		t.Fatal(err)
	}
	created := f.create(t, true)
	target := filepath.Join(t.TempDir(), "data")
	_, err := backup.RecoverInstance(ctx, backup.RecoverOptions{BundlePath: created.Path, Identities: []age.Identity{f.identity}, DataDir: target})
	if !errors.Is(err, backup.ErrSchemaTooNew) || !errors.Is(err, backup.ErrSchemaTooOld) || !strings.Contains(err.Error(), "does not know") {
		t.Fatalf("recover of a gap version: err = %v, want ErrSchemaTooNew naming it", err)
	}
	if entries, err := os.ReadDir(target); !errors.Is(err, os.ErrNotExist) || len(entries) != 0 {
		t.Fatalf("target should still be absent: entries=%d err=%v", len(entries), err)
	}
	drill, err := backup.DrillInstance(ctx, backup.DrillOptions{BundlePath: created.Path, Identities: []age.Identity{f.identity}, TempRoot: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if drill.Result != backup.RestoreResultFailed {
		t.Fatalf("drill of a gap version = %s, want failed", drill.Result)
	}
}

// A keyless drill of an older bundle still runs the key-independent
// migrations, so it tests the upgrade this binary would perform.
func TestDrillKeylessOldSchemaRunsForwardMigrations(t *testing.T) {
	t.Setenv("ENCRYPTION_KEY", "")
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "old.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := database.MigrateBefore(t.Context(), db, slog.New(slog.NewTextHandler(io.Discard, nil)), "convert_waitpoint_identities"); err != nil {
		t.Fatal(err)
	}
	identity, err := agetest.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	bundle, err := backup.CreateInstanceBackup(t.Context(), db, backup.InstanceOptions{OutputDir: t.TempDir(), Recipients: []age.Recipient{identity.Recipient()}, Actor: backup.Actor{UserID: "u_admin", Role: "instance_admin"}})
	if err != nil {
		t.Fatal(err)
	}
	drill, err := backup.DrillInstance(t.Context(), backup.DrillOptions{BundlePath: bundle.Path, Identities: []age.Identity{identity}, TempRoot: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if drill.Restore == nil || drill.Restore.MigrationsApplied < 1 {
		t.Fatalf("keyless drill did not migrate the older schema: %+v (error %q)", drill.Restore, drill.Error)
	}
	for _, w := range drill.Restore.Warnings {
		if strings.Contains(w, "are pending") {
			t.Errorf("keyless drill deferred migrations: %s", w)
		}
	}
}

// Symbolic links and executable bits the bundle cannot carry are listed.
func TestInstanceCreate_ReportsSkippedLinks(t *testing.T) {
	f := newInstanceFixture(t)
	script := filepath.Join(f.paths.Output, "crews", "c_lab", "build.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("notes.md", filepath.Join(f.paths.Output, "crews", "c_lab", "notes-link")); err != nil {
		t.Fatal(err)
	}
	created := f.create(t, true)
	var links, modes *backup.IncompleteItem
	for i, it := range created.Manifest.Contents.Incomplete {
		switch it.Kind {
		case backup.IncompleteLinkSkipped:
			links = &created.Manifest.Contents.Incomplete[i]
		case backup.IncompleteModeLost:
			modes = &created.Manifest.Contents.Incomplete[i]
		}
	}
	if links == nil || links.Count != 1 || !strings.Contains(links.Detail, "crews/c_lab/notes-link") {
		t.Errorf("skipped link item = %+v", links)
	}
	if modes == nil || modes.Count != 1 || !strings.Contains(modes.Detail, "crews/c_lab/build.sh") {
		t.Errorf("lost mode item = %+v", modes)
	}
}
