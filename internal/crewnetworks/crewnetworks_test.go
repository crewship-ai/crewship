package crewnetworks_test

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/crewship-ai/crewship/internal/crewnetworks"
	"github.com/crewship-ai/crewship/internal/database"
	"github.com/crewship-ai/crewship/internal/testutil"
)

func TestNewInstallationsStayOffUntilMeasured(t *testing.T) {
	if crewnetworks.NewInstallations {
		t.Fatal("switching this on needs the live measurement on Docker, rootful and rootless Podman")
	}
}

func TestResolve(t *testing.T) {
	on, off := true, false
	for _, tc := range []struct {
		name       string
		configured *bool
		recorded   string
		want       crewnetworks.Choice
	}{
		{"existing installation", nil, "", crewnetworks.Choice{Source: crewnetworks.SourceDefault}},
		{"operator on", &on, "", crewnetworks.Choice{All: true, Source: crewnetworks.SourceConfig}},
		{"operator on over auto never falls back", &on, crewnetworks.Auto, crewnetworks.Choice{All: true, Source: crewnetworks.SourceConfig}},
		{"operator off over separate", &off, crewnetworks.Separate, crewnetworks.Choice{Source: crewnetworks.SourceConfig}},
		{"new installation", nil, crewnetworks.Auto, crewnetworks.Choice{Auto: true, Source: crewnetworks.SourceStored}},
		{"settled", nil, crewnetworks.Separate, crewnetworks.Choice{All: true, Source: crewnetworks.SourceStored}},
		{"unknown value is not shared", nil, "later", crewnetworks.Choice{All: true, Source: crewnetworks.SourceStored}},
	} {
		if got := crewnetworks.Resolve(tc.configured, tc.recorded); got != tc.want {
			t.Errorf("%s: %+v, want %+v", tc.name, got, tc.want)
		}
	}
}

func open(t *testing.T, path string) *database.DB {
	t.Helper()
	db, err := database.Open("file:" + path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func recorded(t *testing.T, db *database.DB) string {
	t.Helper()
	v, err := crewnetworks.Recorded(t.Context(), db.DB)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// Only the process that creates the database sees a new one. An upgraded or a
// restored database has no row either, and must not be taken for new.
func TestOnlyACreatedDatabaseIsNew(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "crewship.db")
	db := open(t, path)
	if fresh, err := crewnetworks.BeginInstallation(ctx, db.DB, false); err != nil || fresh {
		t.Fatalf("switched off: new=%t, %v", fresh, err)
	}
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	if err := database.MigrateBefore(ctx, db.DB, quiet, "add_app_settings"); err != nil {
		t.Fatal(err)
	}
	if fresh, err := crewnetworks.BeginInstallation(ctx, db.DB, true); err != nil || fresh {
		t.Fatalf("database to upgrade: new=%t, %v", fresh, err)
	}
	// A restore puts back the file of another installation.
	backup := filepath.Join(dir, "backup.db")
	if err := database.SnapshotTo(ctx, db.DB, backup); err != nil {
		t.Fatal(err)
	}
	restored := open(t, backup)
	if fresh, err := crewnetworks.BeginInstallation(ctx, restored.DB, true); err != nil || fresh {
		t.Fatalf("restored database: new=%t, %v", fresh, err)
	}
}

// A server that dies anywhere between creating the file and recording the
// choice still leaves a new installation, not one that keeps sharing.
func TestInstallationSurvivesACrash(t *testing.T) {
	ctx := context.Background()
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	path := filepath.Join(t.TempDir(), "crewship.db")
	for i, step := range []struct {
		name string
		do   func(*database.DB) error
	}{
		{"before the first table", func(*database.DB) error { return nil }},
		{"half-way through the migrations", func(db *database.DB) error {
			return database.MigrateBefore(ctx, db.DB, quiet, "add_app_settings")
		}},
		{"migrated, not recorded", func(db *database.DB) error { return database.Migrate(ctx, db.DB, quiet) }},
		{"recorded", func(db *database.DB) error { return crewnetworks.CompleteInstallation(ctx, db.DB) }},
	} {
		db, err := database.Open("file:" + path)
		if err != nil {
			t.Fatal(err)
		}
		fresh, err := crewnetworks.BeginInstallation(ctx, db.DB, true)
		if err != nil || !fresh {
			t.Fatalf("start %d: new=%t, %v", i, fresh, err)
		}
		if err := step.do(db); err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	}
	db := open(t, path)
	if fresh, err := crewnetworks.BeginInstallation(ctx, db.DB, true); err != nil || fresh {
		t.Fatalf("installed: new=%t, %v", fresh, err)
	}
	if got := recorded(t, db); got != crewnetworks.Auto {
		t.Fatalf("recorded %q", got)
	}
}

func TestRecordedChoice(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "crewship.db")
	db := testutil.MigratedDBAt(t, path)
	if err := crewnetworks.Settle(ctx, db.DB); err != nil || recorded(t, db) != "" {
		t.Fatalf("settling an existing installation recorded %q, %v", recorded(t, db), err)
	}
	if err := crewnetworks.CompleteInstallation(ctx, db.DB); err != nil || recorded(t, db) != crewnetworks.Auto {
		t.Fatalf("new installation: %q, %v", recorded(t, db), err)
	}
	if err := crewnetworks.Settle(ctx, db.DB); err != nil || recorded(t, db) != crewnetworks.Separate {
		t.Fatalf("settled: %q, %v", recorded(t, db), err)
	}
	if err := crewnetworks.CompleteInstallation(ctx, db.DB); err != nil || recorded(t, db) != crewnetworks.Separate {
		t.Fatalf("recorded again: %q, %v", recorded(t, db), err)
	}
	// The choice travels with the whole database, and a reset keeps it.
	backup := filepath.Join(t.TempDir(), "backup.db")
	if err := database.SnapshotTo(ctx, db.DB, backup); err != nil {
		t.Fatal(err)
	}
	if got := recorded(t, open(t, backup)); got != crewnetworks.Separate {
		t.Errorf("restored: %q", got)
	}
	templatePath := filepath.Join(t.TempDir(), "template.db")
	template := testutil.MigratedDBAt(t, templatePath)
	if err := crewnetworks.Carry(ctx, db.DB, template.DB); err != nil {
		t.Fatal(err)
	}
	if err := template.Close(); err != nil {
		t.Fatal(err)
	}
	if err := database.ResetApplicationData(ctx, db.DB, templatePath); err != nil {
		t.Fatal(err)
	}
	if got := recorded(t, db); got != crewnetworks.Separate {
		t.Errorf("after a reset: %q", got)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
}
