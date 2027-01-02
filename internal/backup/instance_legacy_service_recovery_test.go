package backup

import (
	"database/sql"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"

	"filippo.io/age"
	"github.com/crewship-ai/crewship/internal/backup/agetest"

	"github.com/crewship-ai/crewship/internal/database"
)

// An instance bundle from before the service fence tables recovers without a
// vault key: none of the migrations it lacks reads one, so they all run
// during the recovery (they used to be deferred to the first boot).
func TestLegacyInstanceWithoutServiceFenceTablesRecoversWithoutVaultKey(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "legacy.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := database.MigrateBefore(t.Context(), db, slog.New(slog.NewTextHandler(io.Discard, nil)), "service_backup_fences"); err != nil {
		t.Fatal(err)
	}
	seedCovWorkspace(t, db, "legacy-service-schema")
	identity, err := agetest.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	result, err := CreateInstanceBackup(t.Context(), db, InstanceOptions{OutputDir: t.TempDir(), Actor: covAdminActor(), Recipients: []age.Recipient{identity.Recipient()}})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("ENCRYPTION_KEY", "")
	report, err := RecoverInstance(t.Context(), RecoverOptions{BundlePath: result.Path, Identities: []age.Identity{identity}, DataDir: t.TempDir(), Drill: true})
	if err != nil {
		t.Fatal(err)
	}
	if report.MigrationsApplied == 0 {
		t.Fatal("the legacy schema was not migrated during the recovery")
	}
	for _, w := range report.Warnings {
		if strings.Contains(w, "are pending") {
			t.Fatalf("key-independent migrations were deferred: %s", w)
		}
	}
}
