// Package migratedtemplate builds the same complete, private SQLite fixture in
// either the test process or its normal-instrumentation helper. It is not a
// production migration entrypoint and refuses an existing database.
package migratedtemplate

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/crewship-ai/crewship/internal/database"
)

// Variant is the history of the database to build. The zero value is the
// current schema. Before stops ahead of the named migration, as an older
// release left the database. Without leaves out only the named one.
type Variant struct {
	Before, Without string
	// Memory migrates in memory on one connection and writes the finished
	// image, so the file is not in WAL mode and can be copied back to memory.
	Memory bool
}

// Args are the helper's flags for the variant, none for the current schema.
func (v Variant) Args() []string {
	var args []string
	if v.Before != "" {
		args = append(args, "--before", v.Before)
	}
	if v.Without != "" {
		args = append(args, "--without", v.Without)
	}
	if v.Memory {
		args = append(args, "--memory")
	}
	return args
}

// Migrate runs the variant's migrations on an open database.
func (v Variant) Migrate(ctx context.Context, db *sql.DB, logger *slog.Logger) error {
	switch {
	case v.Before != "" && v.Without != "":
		return fmt.Errorf("a fixture either stops before a migration or leaves one out")
	case v.Before != "":
		return database.MigrateBefore(ctx, db, logger, v.Before)
	case v.Without != "":
		return database.MigrateSkipping(ctx, db, logger, v.Without)
	}
	return database.Migrate(ctx, db, logger)
}

// Build creates the fixture of the current schema.
func Build(ctx context.Context, path string) error {
	return BuildVariant(ctx, path, Variant{})
}

// BuildVariant opens a fresh database with the fixture's existing NORMAL setting,
// runs the variant's migrations, checks the WAL checkpoint and closes it before
// publication. Consumers still choose their own connection-pool options.
func BuildVariant(ctx context.Context, path string, v Variant) (err error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || strings.ContainsAny(path, "?\x00#") {
		return fmt.Errorf("fixture output must be a clean absolute file path")
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		if _, e := os.Lstat(path + suffix); e == nil {
			return fmt.Errorf("fixture sidecar already exists: %s", path+suffix)
		} else if !os.IsNotExist(e) {
			return e
		}
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return fmt.Errorf("create fresh fixture: %w", err)
	}
	if err = file.Close(); err != nil {
		_ = os.Remove(path)
		return err
	}
	complete := false
	defer func() {
		if !complete {
			for _, s := range []string{"", "-wal", "-shm"} {
				_ = os.Remove(path + s)
			}
		}
	}()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	if v.Memory {
		if err = v.buildInMemory(ctx, path, logger); err != nil {
			return err
		}
		complete = true
		return nil
	}
	db, err := database.Open("file:"+path, database.WithSynchronous(database.SynchronousNormal))
	if err != nil {
		return err
	}
	defer func() {
		if db != nil {
			_ = db.Close()
		}
	}()
	if err = v.Migrate(ctx, db.DB, logger); err != nil {
		return err
	}
	var busy, walPages, checkpointed int
	if err = db.QueryRowContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &walPages, &checkpointed); err != nil {
		return fmt.Errorf("checkpoint template WAL: %w", err)
	}
	if busy != 0 {
		return fmt.Errorf("checkpoint template WAL: busy (log=%d pages, checkpointed=%d)", walPages, checkpointed)
	}
	if err = db.Close(); err != nil {
		return err
	}
	db = nil
	for _, suffix := range []string{"-wal", "-shm"} {
		if err = os.Remove(path + suffix); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("remove template %s: %w", suffix, err)
		}
	}
	complete = true
	return nil
}

func (v Variant) buildInMemory(ctx context.Context, path string, logger *slog.Logger) error {
	db, err := sql.Open("sqlite", ":memory:?_pragma=foreign_keys(1)")
	if err != nil {
		return err
	}
	defer db.Close()
	// Every connection to an in-memory database is a database of its own.
	db.SetMaxOpenConns(1)
	if err := v.Migrate(ctx, db, logger); err != nil {
		return err
	}
	// The snapshot creates its own file, so the empty one that reserved the name goes.
	if err := os.Remove(path); err != nil {
		return err
	}
	if err := database.SnapshotTo(ctx, db, path); err != nil {
		return err
	}
	return os.Chmod(path, 0600)
}
