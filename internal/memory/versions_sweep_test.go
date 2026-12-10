package memory

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/database"
)

// plantBlob puts content into the store with no row referencing it, aged well
// past any plausible grace period.
func plantBlob(t *testing.T, blobRoot, content string) string {
	t.Helper()
	path := blobPathFor(blobRoot, hashOf(content))
	if _, err := writeBlobIfMissing(path, []byte(content)); err != nil {
		t.Fatalf("plant blob: %v", err)
	}
	old := time.Now().Add(-365 * 24 * time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatalf("age blob: %v", err)
	}
	return path
}

func recordReused(t *testing.T, db *sql.DB, blobRoot string) {
	t.Helper()
	_, err := RecordVersion(t.Context(), db, VersionRecord{
		WorkspaceID: "ws_test", Path: "AGENT.md", Tier: TierAgent,
		Content: []byte("reused\n"), BlobRoot: blobRoot,
	})
	if err != nil {
		t.Fatalf("RecordVersion: %v", err)
	}
}

func blobExists(t *testing.T, path string) bool {
	t.Helper()
	_, err := os.Stat(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stat blob: %v", err)
	}
	return err == nil
}

func (f *mutateFixture) cleanSweep(t *testing.T) int64 {
	t.Helper()
	res, err := PruneOldVersions(t.Context(), f.db, f.blobRoot, 90*24*time.Hour, 10)
	if err != nil || len(res.Errors) != 0 {
		t.Fatalf("PruneOldVersions: %v, %+v", err, res)
	}
	return res.BlobsDeleted
}

// crashedReplace leaves one replace unsettled at stage.
func (f *mutateFixture) crashedReplace(t *testing.T, stage, content string) {
	t.Helper()
	rev, _ := f.anchor(t)
	req := f.req("op_crash", OpReplace, content)
	req.ExpectedRevision = rev
	req.testHook = crashAt(stage)
	if _, err := f.mutate(t, req); !errors.Is(err, errSimulatedCrash) {
		t.Fatalf("crash at %s: %v", stage, err)
	}
}

func (f *mutateFixture) mustBootRecover(t *testing.T, want string) {
	t.Helper()
	recovered, conflicted, err := RecoverPendingUnderRoot(t.Context(), f.db, f.blobRoot, f.dir)
	if err != nil || recovered != 1 || conflicted != 0 {
		t.Fatalf("boot recovery = %d, %d, %v, want 1, 0, nil", recovered, conflicted, err)
	}
	if got := f.onDisk(t); got != want {
		t.Fatalf("recovered file = %q, want %q", got, want)
	}
}

func TestPruneOldVersions_KeepsBlobBootRecoveryNeeds(t *testing.T) {
	for _, state := range []string{mutationStateIntent, mutationStateRenamed} {
		t.Run(state, func(t *testing.T) {
			f := newMutateFixture(t)
			f.mustMutate(t, f.req("op_seed", OpReplace, "seed\n"))
			f.crashedReplace(t, "after_intent", "recovered\n")
			if _, err := f.db.Exec(`UPDATE memory_mutations SET state = ? WHERE operation_id = 'op_crash'`, state); err != nil {
				t.Fatal(err)
			}

			// Only the settled seed's blob is garbage.
			if deleted := f.cleanSweep(t); deleted != 1 {
				t.Errorf("BlobsDeleted = %d, want 1", deleted)
			}
			f.mustBootRecover(t, "recovered\n")

			if deleted := f.cleanSweep(t); deleted != 1 {
				t.Errorf("BlobsDeleted after recovery = %d, want 1", deleted)
			}
			if blobExists(t, blobPathFor(f.blobRoot, hashOf("recovered\n"))) {
				t.Error("settled mutation's blob was never reclaimed")
			}
		})
	}
}

// Recovery never reads a conflicted mutation again, so its blob is garbage.
func TestPruneOldVersions_ReclaimsConflictedMutationBlob(t *testing.T) {
	f := newMutateFixture(t)
	f.crashedReplace(t, "after_intent", "target\n")
	if err := os.WriteFile(f.path, []byte("third party\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, conflicted, err := RecoverPendingUnderRoot(t.Context(), f.db, f.blobRoot, f.dir); err != nil || conflicted != 1 {
		t.Fatalf("boot recovery conflicted = %d, %v, want 1, nil", conflicted, err)
	}
	if deleted := f.cleanSweep(t); deleted != 1 {
		t.Errorf("BlobsDeleted = %d, want 1", deleted)
	}
	if recovered, conflicted, err := RecoverPendingUnderRoot(t.Context(), f.db, f.blobRoot, f.dir); err != nil || recovered != 0 || conflicted != 0 {
		t.Fatalf("boot after sweep = %d, %d, %v, want 0, 0, nil", recovered, conflicted, err)
	}
	if got := f.onDisk(t); got != "third party\n" {
		t.Errorf("file = %q, want it untouched", got)
	}
}

func TestPruneOldVersions_IncompleteReferenceListDeletesNothing(t *testing.T) {
	// The view yields one good row first, so the failure arrives while the
	// list is being read, not when the query starts.
	for name, tc := range map[string]struct{ second, wantErr string }{
		"scan error":      {`SELECT NULL`, "scan referenced sha"},
		"iteration error": {`SELECT abs(-9223372036854775807 - 1)`, "iterate referenced shas"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newMutateFixture(t)
			blob := plantBlob(t, f.blobRoot, "unlisted\n")
			if _, err := f.db.Exec(`ALTER TABLE memory_versions RENAME TO memory_versions_real`); err != nil {
				t.Fatal(err)
			}
			if _, err := f.db.Exec(`CREATE VIEW memory_versions(sha256) AS SELECT 'listed' UNION ALL ` + tc.second); err != nil {
				t.Fatal(err)
			}

			deleted, errs := sweepOrphanBlobs(t.Context(), f.db, f.blobRoot)
			if deleted != 0 || !blobExists(t, blob) {
				t.Errorf("sweep deleted %d blob(s) with an incomplete reference list", deleted)
			}
			if len(errs) != 1 || !strings.Contains(errs[0].Error(), tc.wantErr) {
				t.Errorf("errs = %v, want one %q", errs, tc.wantErr)
			}
		})
	}
}

// A writer records its reference to an old blob after the sweep listed the
// references and before it removes the file.
func TestPruneOldVersions_KeepsOldBlobReusedAfterListing(t *testing.T) {
	t.Run("mutation intent", func(t *testing.T) {
		f := newMutateFixture(t)
		plantBlob(t, f.blobRoot, "reused\n")
		beforeOrphanRemove = func(string) {
			beforeOrphanRemove = nil
			f.crashedReplace(t, "after_intent", "reused\n")
		}
		defer func() { beforeOrphanRemove = nil }()
		if deleted := f.cleanSweep(t); deleted != 0 {
			t.Errorf("BlobsDeleted = %d, want 0", deleted)
		}
		f.mustBootRecover(t, "reused\n")
	})

	t.Run("version", func(t *testing.T) {
		db, blobRoot := openVersionsDB(t), t.TempDir()
		blob := plantBlob(t, blobRoot, "reused\n")
		beforeOrphanRemove = func(string) {
			beforeOrphanRemove = nil
			recordReused(t, db, blobRoot)
		}
		defer func() { beforeOrphanRemove = nil }()
		if deleted, errs := sweepOrphanBlobs(t.Context(), db, blobRoot); deleted != 0 || len(errs) != 0 {
			t.Errorf("sweep = %d, %v, want 0 and no errors", deleted, errs)
		}
		if !blobExists(t, blob) {
			t.Error("a recorded version lost its blob")
		}
	})
}

// The sweep runs to completion after a writer found the old blob and before
// the writer records its reference.
func TestBlobWriters_SurviveSweepBeforeReferenceIsRecorded(t *testing.T) {
	t.Run("mutation intent", func(t *testing.T) {
		f := newMutateFixture(t)
		plantBlob(t, f.blobRoot, "reused\n")
		var deleted int64
		afterBlobParked = func() {
			afterBlobParked = nil
			deleted = f.cleanSweep(t)
		}
		defer func() { afterBlobParked = nil }()
		f.crashedReplace(t, "after_intent", "reused\n")
		if deleted != 1 {
			t.Fatalf("interleaved sweep deleted %d, want 1", deleted)
		}
		f.mustBootRecover(t, "reused\n")
	})

	t.Run("version", func(t *testing.T) {
		db, blobRoot := openVersionsDB(t), t.TempDir()
		blob := plantBlob(t, blobRoot, "reused\n")
		var deleted int64
		afterBlobParked = func() {
			afterBlobParked = nil
			deleted, _ = sweepOrphanBlobs(t.Context(), db, blobRoot)
		}
		defer func() { afterBlobParked = nil }()
		recordReused(t, db, blobRoot)
		if deleted != 1 {
			t.Fatalf("interleaved sweep deleted %d, want 1", deleted)
		}
		if !blobExists(t, blob) {
			t.Error("a recorded version lost its blob")
		}
	})
}

// A second process that checks its blob and inserts the reference in one open
// write transaction excludes the removal until it finishes.
func TestPruneOldVersions_DoesNotRemoveDuringOpenWriteTransaction(t *testing.T) {
	f := newMutateFixture(t)
	blob := plantBlob(t, f.blobRoot, "orphan\n")
	plantBlob(t, f.blobRoot, "second orphan\n")

	var seq int
	var name, dbPath string
	if err := f.db.QueryRow(`PRAGMA database_list`).Scan(&seq, &name, &dbPath); err != nil {
		t.Fatal(err)
	}
	other, err := database.Open("file:"+filepath.ToSlash(dbPath), database.WithBusyTimeout(time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()

	tx, err := f.db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	deleted, errs := sweepOrphanBlobs(t.Context(), other.DB, f.blobRoot)
	if deleted != 0 || !blobExists(t, blob) {
		t.Errorf("sweep removed %d blob(s) while a writer held the database", deleted)
	}
	// One busy wait, not one per orphan.
	if len(errs) != 1 {
		t.Errorf("errs = %v, want exactly one", errs)
	}

	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if deleted, errs := sweepOrphanBlobs(t.Context(), other.DB, f.blobRoot); deleted != 2 || len(errs) != 0 {
		t.Errorf("next sweep = %d, %v, want 2 and no errors", deleted, errs)
	}
}
