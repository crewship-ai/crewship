package backup_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"filippo.io/age"

	"github.com/crewship-ai/crewship/internal/backup"
	"github.com/crewship-ai/crewship/internal/database"
)

// A bundle written by a newer Crewship carries migrations this binary does not
// know. Recovering it must stop before the target is written, and a drill must
// fail instead of reporting a restore the server could never boot.
func TestInstanceRecoverRefusesNewerSchema(t *testing.T) {
	ctx := context.Background()
	f := newInstanceFixture(t)
	future := database.MaxKnownMigrationVersion() + 1
	if _, err := f.db.ExecContext(ctx, `INSERT INTO _migrations (version, name) VALUES (?, 'from_a_newer_release')`, future); err != nil {
		t.Fatal(err)
	}
	created := f.create(t, true)

	target := filepath.Join(t.TempDir(), "data")
	_, err := backup.RecoverInstance(ctx, backup.RecoverOptions{
		BundlePath: created.Path, Identities: []age.Identity{f.identity}, DataDir: target,
	})
	if !errors.Is(err, backup.ErrSchemaTooNew) || !errors.Is(err, backup.ErrSchemaTooOld) {
		t.Fatalf("recover of a newer schema: err = %v, want ErrSchemaTooNew with ErrSchemaTooOld compatibility", err)
	}
	if entries, err := os.ReadDir(target); !errors.Is(err, os.ErrNotExist) || len(entries) != 0 {
		t.Fatalf("target should still be absent: entries=%d err=%v", len(entries), err)
	}

	drill, err := backup.DrillInstance(ctx, backup.DrillOptions{BundlePath: created.Path, Identities: []age.Identity{f.identity}, TempRoot: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if drill.Result != backup.RestoreResultFailed || drill.Error == "" {
		t.Fatalf("drill of a newer schema = %s (%q), want failed", drill.Result, drill.Error)
	}
}
