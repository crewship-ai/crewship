package backup_test

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"filippo.io/age"

	"github.com/crewship-ai/crewship/internal/backup"
)

// rewriteBundleManifest rewrites the manifest of the bundle at path in
// place, keeping its sealed payload byte for byte. It is how a test makes a
// bundle carry what an older release recorded in its manifest.
func rewriteBundleManifest(t *testing.T, path string, mutate func(*backup.Manifest)) {
	t.Helper()
	src, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	m, sealed, closeFn, err := backup.ReadBundleStream(src)
	if err != nil {
		_ = src.Close()
		t.Fatalf("read bundle: %v", err)
	}
	payload, err := io.ReadAll(sealed)
	_ = closeFn()
	_ = src.Close()
	if err != nil {
		t.Fatalf("read sealed payload: %v", err)
	}
	mutate(m)
	var out bytes.Buffer
	if err := backup.WriteBundleStream(&out, m, bytes.NewReader(payload), int64(len(payload))); err != nil {
		t.Fatalf("write bundle: %v", err)
	}
	if err := os.WriteFile(path, out.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
}

// oldReleaseMemoryGap sets the memory gap the way releases up to rc.4
// recorded it: every digest without a version-store object, persona history
// included.
func oldReleaseMemoryGap(workspace string, count int) func(*backup.Manifest) {
	return func(m *backup.Manifest) {
		m.Contents.MemoryBlobsMissing = count
		kept := m.Contents.Incomplete[:0]
		for _, it := range m.Contents.Incomplete {
			if it.Kind != backup.IncompleteMemoryBlobMissing {
				kept = append(kept, it)
			}
		}
		m.Contents.Incomplete = append(kept, backup.IncompleteItem{
			Kind:      backup.IncompleteMemoryBlobMissing,
			Count:     count,
			Workspace: workspace,
			Detail:    "memory version(s) had no content file in the version store; their history rows are in the bundle without content",
		})
	}
}

func memoryGapItems(items []backup.IncompleteItem) []backup.IncompleteItem {
	var out []backup.IncompleteItem
	for _, it := range items {
		if it.Kind == backup.IncompleteMemoryBlobMissing {
			out = append(out, it)
		}
	}
	return out
}

func TestRestore_OldBundlePersonaMemoryGapIsNotPartial(t *testing.T) {
	for _, tc := range []struct {
		name     string
		realGap  bool
		recorded int
		want     int
	}{
		{name: "persona only", recorded: 2, want: 0},
		{name: "persona and a real gap", realGap: true, recorded: 3, want: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			source := openMigratedDB(t)
			workspaceID := seedWorkspace(t, source)
			persona := filepath.Join(t.TempDir(), "crews", "c_alpha", "shared", ".memory", "PERSONA.md")
			if err := os.MkdirAll(filepath.Dir(persona), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(persona, []byte("# persona, second save\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			for id, body := range map[string]string{"mv_p0": "# persona, first save\n", "mv_p1": "# persona, second save\n"} {
				if _, err := source.ExecContext(ctx, `INSERT INTO memory_versions (id, workspace_id, path, tier, sha256, bytes, payload_ref)
					VALUES (?, ?, ?, 'persona', ?, ?, ?)`, id, workspaceID, persona, sha256Hex([]byte(body)), len(body), persona); err != nil {
					t.Fatalf("seed persona row: %v", err)
				}
			}
			if tc.realGap {
				lost := sha256Hex([]byte("a learned version whose object is gone"))
				if _, err := source.ExecContext(ctx, `INSERT INTO memory_versions (id, workspace_id, path, tier, sha256, bytes, payload_ref)
					VALUES ('mv_lost', ?, 'topics/lost.md', 'pins', ?, 10, ?)`, workspaceID, lost, "/gone/"+lost); err != nil {
					t.Fatalf("seed lost row: %v", err)
				}
			}

			const passphrase = "old-release-memory-gap-passphrase"
			actor := backup.Actor{UserID: "u_admin", Email: "admin@e2e.test", Role: "ADMIN"}
			created, err := backup.CreateBackup(ctx, source, backup.CreateOptions{
				Scope: backup.ScopeWorkspace, WorkspaceID: workspaceID, OutputDir: t.TempDir(),
				Actor: actor, Passphrase: passphrase, BlobRoot: filepath.Join(t.TempDir(), "versions"),
			})
			if err != nil {
				t.Fatalf("CreateBackup: %v", err)
			}
			restore := func(path string, dryRun bool) (*backup.RestoreResult, []string) {
				t.Helper()
				var logs []string
				res, err := backup.RestoreConfirmed(ctx, openMigratedDB(t), backup.RestoreOptions{
					Path: path, Passphrase: passphrase, Actor: actor, DryRun: dryRun,
					BlobRoot: filepath.Join(t.TempDir(), "target-versions"),
					Logger:   func(s string) { logs = append(logs, s) },
				})
				if err != nil {
					t.Fatalf("RestoreBackup (dry run %v): %v", dryRun, err)
				}
				return res, logs
			}
			baseline, _ := restore(created.Path, false)

			rewriteBundleManifest(t, created.Path, oldReleaseMemoryGap(workspaceID, tc.recorded))
			for _, dryRun := range []bool{true, false} {
				res, logs := restore(created.Path, dryRun)
				gaps := memoryGapItems(res.Incomplete)
				switch {
				case tc.want == 0 && len(gaps) != 0:
					t.Errorf("dry run %v: persona references still reported as missing: %+v", dryRun, gaps)
				case tc.want > 0 && (len(gaps) != 1 || gaps[0].Count != tc.want || !strings.HasPrefix(gaps[0].Detail, "1 memory version(s)")):
					t.Errorf("dry run %v: memory gaps = %+v, want one item of %d", dryRun, gaps, tc.want)
				}
				got, want := backup.ClassifyRestore(res, nil), backup.ClassifyRestore(baseline, nil)
				if tc.want == 0 && got != want {
					t.Errorf("dry run %v: result %s, want %s like the same bundle without the old gap (incomplete %+v)", dryRun, got, want, res.Incomplete)
				}
				if tc.want > 0 && got != backup.RestoreResultPartial {
					t.Errorf("dry run %v: a real memory gap must keep the restore partial, got %s", dryRun, got)
				}
				if !strings.Contains(strings.Join(logs, "\n"), "persona history references") {
					t.Errorf("dry run %v: no note about the persona references in %q", dryRun, logs)
				}
			}
			if tc.want == 0 {
				if got := backup.ClassifyRestore(baseline, nil); got != backup.RestoreResultOK {
					t.Logf("baseline restore of this fixture is %s (incomplete %+v)", got, baseline.Incomplete)
				}
			}
		})
	}
}

// An instance bundle from rc.4 recorded the persona history of a workspace as
// a memory_blob_missing gap. Recover and the drill recount it from the
// recovered database and store, so neither is partial because of it.
func TestRecover_OldBundlePersonaMemoryGapIsNotPartial(t *testing.T) {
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
	rewriteBundleManifest(t, created.Path, oldReleaseMemoryGap("ws_lab", 2))

	rep, err := backup.RecoverInstance(ctx, backup.RecoverOptions{
		BundlePath: created.Path, Identities: []age.Identity{f.identity}, DataDir: filepath.Join(t.TempDir(), "data"), Actor: "u_admin",
	})
	if err != nil {
		t.Fatalf("RecoverInstance: %v", err)
	}
	if gaps := memoryGapItems(rep.Incomplete); len(gaps) != 0 {
		t.Errorf("persona references still reported as missing: %+v", gaps)
	}
	if rep.Result != backup.RestoreResultOK {
		t.Errorf("recover result = %s, want ok (incomplete %+v)", rep.Result, rep.Incomplete)
	}
	if !strings.Contains(strings.Join(rep.Notes, "\n"), "the bundle recorded 2 memory version(s) without content that are persona history references") {
		t.Errorf("no note about the dropped gap in %q", rep.Notes)
	}

	drill, err := backup.DrillInstance(ctx, backup.DrillOptions{BundlePath: created.Path, Identities: []age.Identity{f.identity}, TempRoot: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if drill.Result != backup.RestoreResultOK || strings.Contains(drill.Summary, "gap(s)") {
		t.Errorf("drill = %s (%s), failures %v", drill.Result, drill.Summary, drill.Failures())
	}
}
