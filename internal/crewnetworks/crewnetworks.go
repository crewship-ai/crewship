// Package crewnetworks decides whether every crew gets its own network (#2240).
//
// An operator's own value always wins. Without one, an installation keeps the
// choice recorded when its database was created. A database without a recorded
// choice is an existing installation: a missing row never means "new".
package crewnetworks

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// NewInstallations turns separate networks on for databases created from now
// on. Off until the layout has been measured on Docker, rootful Podman and
// rootless Podman; nothing is recorded while it is off, so an installation
// created before the switch stays as it is.
const NewInstallations = false

// SettingKey is the app_settings row holding the recorded choice.
const SettingKey = "container.crew_networks"

const (
	// Auto: a new installation whose container runtime has not been seen yet,
	// or cannot run separate networks. It becomes Separate on the first start
	// that can.
	Auto = "auto"
	// Separate: every crew has its own network. Never falls back.
	Separate = "separate"
)

// Sources of a choice, for the log and crewship doctor.
const (
	SourceConfig  = "set by CREWSHIP_CREW_NETWORK_ALL or container.crew_network_all"
	SourceStored  = "chosen when this installation was created"
	SourceDefault = "not set"
)

// Choice is what this start asks the container provider for.
type Choice struct {
	All bool
	// Auto lets the provider use one shared network when it knows beforehand
	// that this deployment cannot run separate ones. Never set together with
	// All.
	Auto   bool
	Source string
}

// Resolve combines the operator's value (nil: not set) and the recorded one.
// An unknown recorded value is treated as Separate: it can only come from
// another version, and sharing a network is the unsafe guess.
func Resolve(configured *bool, recorded string) Choice {
	switch {
	case configured != nil:
		return Choice{All: *configured, Source: SourceConfig}
	case recorded == "":
		return Choice{Source: SourceDefault}
	case recorded == Auto:
		return Choice{Auto: true, Source: SourceStored}
	default:
		return Choice{All: true, Source: SourceStored}
	}
}

// creating is the PRAGMA application_id of a database whose installation has
// begun and whose choice is not recorded yet. It lives in the file header, so
// it can be written before the first table exists. user_version is taken: the
// migrations keep their own mark there.
const creating = 0x43574E31

// BeginInstallation reports whether this database is a new installation. Call
// it before migrating: afterwards a new, an upgraded and a restored database
// look the same. The answer is stored in the file before the first schema
// change, so a crash while migrating does not turn a new installation into an
// existing one. While enabled is false nothing is new and nothing is written.
func BeginInstallation(ctx context.Context, db *sql.DB, enabled bool) (bool, error) {
	if !enabled {
		return false, nil
	}
	var mark, tables int
	if err := db.QueryRowContext(ctx, `PRAGMA application_id`).Scan(&mark); err != nil {
		return false, fmt.Errorf("inspect database: %w", err)
	}
	if mark == creating {
		return true, nil
	}
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_schema WHERE type='table' AND name NOT LIKE 'sqlite_%'`).Scan(&tables); err != nil {
		return false, fmt.Errorf("inspect database: %w", err)
	}
	if tables > 0 || mark != 0 {
		return false, nil
	}
	if _, err := db.ExecContext(ctx, fmt.Sprintf(`PRAGMA application_id = %d`, creating)); err != nil {
		return false, fmt.Errorf("mark new installation: %w", err)
	}
	return true, nil
}

// CompleteInstallation records the choice of a new installation once its
// schema is there, and clears the mark in the same transaction. A recorded
// choice is never replaced.
func CompleteInstallation(ctx context.Context, db *sql.DB) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("record crew networks choice: %w", err)
	}
	defer tx.Rollback()
	if err := record(ctx, tx, Auto); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `PRAGMA application_id = 0`); err != nil {
		return fmt.Errorf("record crew networks choice: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("record crew networks choice: %w", err)
	}
	return nil
}

type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func record(ctx context.Context, db execer, value string) error {
	if _, err := db.ExecContext(ctx, `INSERT INTO app_settings (key, value) VALUES (?, ?) ON CONFLICT(key) DO NOTHING`, SettingKey, value); err != nil {
		return fmt.Errorf("record crew networks choice: %w", err)
	}
	return nil
}

// Recorded returns the recorded choice, "" when there is none.
func Recorded(ctx context.Context, db *sql.DB) (string, error) {
	var value string
	err := db.QueryRowContext(ctx, `SELECT value FROM app_settings WHERE key = ?`, SettingKey).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read crew networks choice: %w", err)
	}
	if value == "" {
		return Separate, nil // a row is there, so this is not "no choice"
	}
	return value, nil
}

// Settle makes an automatic choice permanent once the runtime can do it.
func Settle(ctx context.Context, db *sql.DB) error {
	if _, err := db.ExecContext(ctx, `UPDATE app_settings SET value = ? WHERE key = ? AND value = ?`, Separate, SettingKey, Auto); err != nil {
		return fmt.Errorf("record crew networks choice: %w", err)
	}
	return nil
}

// Carry copies the choice into the empty database a reset starts from, so
// clearing the data does not put the crews back on one network.
func Carry(ctx context.Context, from, to *sql.DB) error {
	value, err := Recorded(ctx, from)
	if err != nil || value == "" {
		return err
	}
	return record(ctx, to, value)
}
