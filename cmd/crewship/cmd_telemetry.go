//go:build !clionly

package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/crewship-ai/crewship/internal/crashreport"
	"github.com/crewship-ai/crewship/internal/crewnetworks"
	"github.com/crewship-ai/crewship/internal/database"
	"github.com/spf13/cobra"
)

// Offline settings are for operators with direct access to the database.
var telemetryCmd = &cobra.Command{
	Use: "telemetry", Short: "Inspect or change offline customer Sentry consent",
	Long: "Local database only. Stop the service before writing. For the running instance use crewship diagnostics. Reporting is off by default on every build.",
}

type telemetryStatusResult struct {
	State          string `json:"state" yaml:"state"`
	DSNConfigured  bool   `json:"dsn_configured" yaml:"dsn_configured"`
	Database       string `json:"database" yaml:"database"`
	DatabaseOrigin string `json:"database_origin" yaml:"database_origin"`
}

var telemetryStatusCmd = &cobra.Command{
	Use:   "status",
	Short: "Show local settings without contacting Sentry",
	Args:  cobra.NoArgs,
	RunE:  showOfflineTelemetry,
}

func showOfflineTelemetry(cmd *cobra.Command, _ []string) error {
	target, err := requireLocalDB(cmd, "crewship telemetry status", "crewship diagnostics status")
	if err != nil {
		return err
	}
	result := telemetryStatusResult{Database: target.Path, DatabaseOrigin: target.Origin, State: "off"}
	db, err := openLocalDBReadOnly(cmd.Context())
	if err == nil {
		defer db.Close()
		st, err := crashreport.ReadStatus(cmd.Context(), db)
		if err != nil {
			return err
		}
		result.State = st.Consent
		result.DSNConfigured = st.Configured
	} else if !errors.Is(err, errNoLocalDB) {
		return err
	}
	return resolvedFormatter(cmd).AutoHuman(result, func() {
		fmt.Fprintf(cmd.OutOrStdout(), "Local consent: %s\nCustomer Sentry configured in this environment: %t\nDatabase: %s (%s)\nUse crewship diagnostics status to check live reporting.\n", result.State, result.DSNConfigured, result.Database, result.DatabaseOrigin)
	})
}

func setTelemetry(cmd *cobra.Command, _ []string) error {
	var target localDBTarget
	var err error
	if cmd.Name() == "on" {
		target, err = requireLocalDB(cmd, "crewship telemetry on", "crewship diagnostics on")
	} else {
		target, err = requireLocalDB(cmd, "crewship telemetry off", "crewship diagnostics off")
	}
	if err != nil {
		return err
	}
	var db *database.DB
	if target.Origin == "DATABASE_URL" {
		if err := target.mustExist("DATABASE_URL must name an existing database"); err != nil {
			return err
		}
		db, err = openLocalDBAt(cmd.Context(), target.DSN)
	} else {
		db, err = openLocalDB(cmd.Context())
	}
	if err != nil {
		return err
	}
	defer db.Close()
	if err := crashreport.SetOptIn(cmd.Context(), db.DB, cmd.Name() == "on"); err != nil {
		return err
	}
	cli.PrintSuccess("Local consent saved. Check live status with crewship diagnostics after starting the service.")
	return nil
}

func init() {
	telemetryCmd.PersistentFlags().Bool("local", false, localOnlyFlagHelp)
	telemetryCmd.AddCommand(telemetryStatusCmd,
		&cobra.Command{Use: "on", Short: "Approve future server panic reports to this host's CREWSHIP_SENTRY_DSN", Args: cobra.NoArgs, RunE: setTelemetry},
		&cobra.Command{Use: "off", Short: "Disable server panic reports in the local database", Args: cobra.NoArgs, RunE: setTelemetry})
}

// openLocalDB opens the database at the same path `crewship start` uses
// when no --db override is provided, and brings the schema up to date.
//
// Calling Migrate here matters for the CI-provisioning flow:
//
//	crewship telemetry on   # set consent before bringing the service up
//	crewship start
//
// Without the Migrate call the first sub-command crashes with
// "no such table: app_settings" because the v88 migration has never run.
// On an already-migrated DB Migrate is a fast no-op (one COUNT per
// migration row), so the extra cost on the warm path is negligible.
func openLocalDB(ctx context.Context) (*database.DB, error) {
	dataDir, err := database.DefaultDataDir()
	if err != nil {
		return nil, fmt.Errorf("resolve data directory: %w", err)
	}
	return openLocalDBAt(ctx, dataDir.DatabaseURL())
}
func openLocalDBAt(ctx context.Context, dsn string) (*database.DB, error) {
	db, err := database.Open(dsn, database.WithExclusiveWriter())
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	// Initialize a fresh database, but REFUSE to upgrade an existing one.
	//
	// The original code called Migrate unconditionally with a discarded
	// logger. On a warm database that is the harmless no-op the comment
	// describes. On a COLD one — an operator who swapped in a new binary and
	// ran `crewship doctor` before `crewship start`, which is the natural
	// order — it silently applied every pending migration while missing both
	// halves of what makes an upgrade safe:
	//
	//   - No SnapshotBeforeMigrate. `crewship start` takes a pre-migrate
	//     backup that `restore-snapshot` depends on; this path took none, so
	//     the upgrade had no rollback point and the operator was never told.
	//   - No secrets.LoadOrGenerate. That bootstrap is called only from
	//     cmd_start.go, so ENCRYPTION_KEY is unset here. v140 then takes its
	//     fail-open branch and leaves webhook secrets in plaintext; worse,
	//     v152 backfills the journal hash-chain via journal.ChainKeyFromEnv(),
	//     which does not error on a missing key — it derives from "". The
	//     whole historical chain gets committed under a null-seed key, and
	//     once the server later starts with the real one, every pre-migration
	//     entry fails verification permanently. The _migrations row blocks a
	//     re-run, so repair needs a new migration.
	//
	// Both hazards came with a discarded logger, so nothing was printed.
	//
	// A diagnostic command has no business performing a schema upgrade. It
	// still initializes an empty database, because that is the bootstrap the
	// original comment was actually about ("no such table: app_settings").
	//
	// "Pending" is the set the boot Migrate would apply: every foreground
	// registry entry missing from the ledger, including back-dated ones below
	// the highest applied version. Counting only versions above MAX let an
	// upgrade that added nothing but back-dated migrations through here, where
	// Migrate then applied them without the snapshot. Post-deployment entries
	// are left out on purpose: Migrate defers them, and they may legitimately
	// be in flight under a running server.
	from, _, _, err := database.PendingMigrations(ctx, db.DB)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("check pending migrations: %w", err)
	}
	pending := 0
	if from > 0 {
		pending, err = database.PendingForegroundMigrations(ctx, db.DB)
		if err != nil {
			db.Close()
			return nil, fmt.Errorf("check pending migrations: %w", err)
		}
	}
	if pending > 0 && from > 0 {
		db.Close()
		return nil, fmt.Errorf(
			"database schema is out of date and this command will not upgrade it: %d migration(s) pending. "+
				"Run `crewship start` once — it snapshots the database before migrating and loads the encryption key "+
				"the data migrations need — then re-run this command",
			pending)
	}
	// Fresh install (from == 0): bring the schema up so the sub-command has
	// tables to read. There is no data to lose and no chain to poison.
	//
	// silentLogger: the sub-command's user surface is the success/failure
	// message we print ourselves; the per-migration INFO lines from
	// Migrate would just be noise on a no-op call.
	silent := slog.New(slog.NewTextHandler(io.Discard, nil))
	newInstallation, err := crewnetworks.BeginInstallation(ctx, db.DB, crewnetworks.NewInstallations)
	if err != nil {
		db.Close()
		return nil, err
	}
	if err := database.Migrate(ctx, db.DB, silent); err != nil {
		db.Close()
		return nil, fmt.Errorf("apply migrations: %w", err)
	}
	// The first start after this no longer sees a new database.
	if newInstallation {
		if err := crewnetworks.CompleteInstallation(ctx, db.DB); err != nil {
			db.Close()
			return nil, err
		}
	}
	return db, nil
}

// errNoLocalDB marks "the data directory has no database yet" so callers can
// tell that apart from a real open failure with errors.Is. The distinction is
// the whole point of the read-only route: a missing database is a normal state
// with a known answer (nothing has been configured yet), while a failed open is
// something the operator has to look at.
var errNoLocalDB = errors.New("database not found")

// openLocalDBReadOnly is the diagnostic counterpart to openLocalDB: it reads an
// existing database and REFUSES to bring one into existence.
//
// WHICH database, and why there is no gate here. It resolves through
// resolveLocalDBTarget, so DATABASE_URL wins exactly as it does for the gated
// commands and for crewshipd itself. That was not always true: this helper
// went straight to ResolveDefaultDataDir, so `crewship doctor` and
// `crewship telemetry status` reported on ~/.crewship/crewship.db on every host
// whose server runs with its own DATABASE_URL — every dev clone
// (`file:./crewship.db`), every container, every multi-instance box. #2086's
// defect, surviving in the command an operator runs to diagnose #2086.
//
// What it deliberately does NOT do is call requireLocalDB. The gate refuses
// when the operator has named a server, because "the file I found" and "the
// server you named" are different targets and only a write knows which one it
// meant. A diagnostic is not a write: `crewship doctor` reports on THIS host —
// its disk, its schema, its consent row — and refusing to do that because the
// shell exports CREWSHIP_SERVER would disarm the command precisely when
// something is wrong. The obligation the gate discharges by refusing, this
// route discharges by naming: checkDBMigrationVersion and `telemetry status`
// print the resolved path and its origin, so a file nobody meant is visible in
// the output rather than three months later.
//
// openLocalDB creates and, on a fresh install, migrates — deliberately, because
// `crewship telemetry on` has to have somewhere to write consent before the
// first `crewship start`. Handing that same helper to `crewship doctor` was
// bug B-02: doctor against an empty data dir printed
//
//	[WARN] db migration version   database file does not exist (crewshipd has never run)
//
// from checkDBMigrationVersion (which only stats) and then created a fully
// migrated 3 MB crewship.db from the telemetry probes three rows further down.
// Two costs, in ascending order of seriousness:
//
//   - The output contradicted itself, and `doctor` — the command operators run
//     precisely because they are unsure what state the box is in — mutated that
//     state as a side effect of reporting on it.
//   - The database `crewship start` then found was one it had not provisioned:
//     schema applied outside SnapshotBeforeMigrate and without
//     secrets.LoadOrGenerate, which is the same hazard the refusal above exists
//     to prevent, just reached from the empty side.
//
// Two things make this route safe where openLocalDB is not:
//
//   - We stat before opening. sql.Open is lazy and the driver always passes
//     SQLITE_OPEN_CREATE, so "open and see what happens" would create the file
//     before any query proved it was missing.
//   - mode=ro on the URI, which downgrades the connection past the driver's
//     hardcoded CREATE|READWRITE flags. It is only honoured because
//     DatabaseURL() yields a "file:" URI — SQLite parses query parameters only
//     in URI form, and modernc.org/sqlite strips the query off a bare path
//     before handing it to sqlite3_open_v2. A read-only connection also can't
//     be talked into a schema upgrade later by accident.
//
// busy_timeout matches what a reader wants against a live crewshipd: WAL lets
// us read alongside the writer, and the few seconds cover a checkpoint rather
// than surfacing SQLITE_BUSY as "doctor can't read your database".
//
// What mode=ro does NOT buy is freedom from the filesystem. Our database is in
// WAL mode, and no connection — read-only included — can read a WAL database
// without the "-shm" WAL index. So a read-only open needs ONE of:
//
//   - an existing crewship.db-shm (crewshipd is up, or some other reader is),
//     in which case we just join it and the directory's mode is irrelevant; or
//   - write permission on the DIRECTORY holding the database (not on the
//     database file), so SQLite can create the -shm itself.
//
// With neither, the open fails at Ping with SQLITE_CANTOPEN ("unable to open
// database file (14)") when a stale -wal is present, or SQLITE_READONLY_DIRECTORY
// ("attempt to write a readonly database (1544)") when it is not — and doctor
// renders that as `[WARN] db migration version  could not open DB: …`. Neither
// SQLite message mentions the directory, which is the one thing the operator
// needs to hear, so the error is annotated below. This is exactly the state a
// post-crash box is in: crewshipd died leaving a -wal but no -shm, and doctor
// is the first thing anyone runs.
//
// The consequence of the second bullet is that a read-only probe can leave a
// crewship.db-shm behind where there was none. That is not a B-02 relapse: the
// -shm is a rebuildable index over an existing database, holds no schema and no
// data, and the next crewshipd start would create it regardless. The invariant
// that matters — never bring a DATABASE into existence — is upheld by the stat
// above, which is why this helper refuses before it ever reaches sqlite.
func openLocalDBReadOnly(ctx context.Context) (*sql.DB, error) {
	// resolveLocalDBTarget: DATABASE_URL first, then ResolveDefaultDataDir —
	// which, unlike DefaultDataDir, creates the root and
	// output/chats/logs/skills on the way to telling us where they are, so this
	// helper's refusal to create a database was undermined one call up and
	// doctor still materialised the tree on a box that had never run crewshipd.
	target, err := resolveLocalDBTarget()
	if err != nil {
		return nil, fmt.Errorf("resolve local database: %w", err)
	}
	dbPath := target.Path
	if _, err := os.Stat(dbPath); err != nil {
		// Only ENOENT means "not initialised" — mirroring openGatedLocalDB, a
		// permission error or symlink loop must surface verbatim so the
		// operator fixes access rights instead of chasing `crewship start`.
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("%w at %s", errNoLocalDB, dbPath)
		}
		return nil, fmt.Errorf("stat database path %s: %w", dbPath, err)
	}
	db, err := sql.Open("sqlite", readOnlySQLiteURI(dbPath))
	if err != nil {
		return nil, fmt.Errorf("open database read-only: %w", err)
	}
	// sql.Open does not connect. Ping here so a corrupt file or a lock we
	// cannot get is reported by the probe that owns the database row, rather
	// than leaking out later as a confusing "read consent" error.
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		if walIndexUnbuildable(dbPath) {
			return nil, fmt.Errorf("open database read-only: %w (WAL index %s-shm is missing and %s is not writable — reading a WAL database needs one or the other; make the directory writable, or run this while crewshipd is up)",
				err, filepath.Base(dbPath), filepath.Dir(dbPath))
		}
		return nil, fmt.Errorf("open database read-only: %w", err)
	}
	return db, nil
}

// readOnlySQLiteURI renders a plain filesystem path as the read-only "file:"
// URI the comment above depends on.
//
// Built from the PATH rather than from the DSN resolveLocalDBTarget returned,
// because that DSN may already carry a query string — `DATABASE_URL=
// file:./crewship.db?_pragma=busy_timeout(30000)` is an ordinary way to set
// it — and appending a second "?" yields a DSN whose mode=ro is part of the
// first parameter's value. modernc.org/sqlite would then open it read-WRITE
// with SQLITE_OPEN_CREATE, which is the B-02 hazard the mode=ro is here to
// close. dsnFilePath has already stripped the query, so this rebuilds exactly
// the two parameters this route wants and nothing else.
func readOnlySQLiteURI(path string) string {
	return "file:" + path + "?mode=ro&_pragma=busy_timeout(5000)"
}

// walIndexUnbuildable reports whether a failed read-only open is the WAL-index
// case described on openLocalDBReadOnly: no -shm to join and no way to make
// one. Only ever called after an open has already failed, so it decides the
// wording of an error, never whether we try.
//
// It is asked in that order deliberately. An existing -shm means the WAL index
// was not the problem — the failure is corruption, or a lock we waited out and
// lost — and claiming otherwise would send the operator to chmod a directory
// that is fine. The writability test is the same touch-and-remove
// checkDataDirWritable uses rather than an inspection of the mode bits,
// because the bits lie in both directions (a 0755 directory owned by someone
// else is not writable by us; an ACL or a read-only mount overrides them
// either way) and here the answer goes straight into what we tell the
// operator to fix.
func walIndexUnbuildable(dbPath string) bool {
	if _, err := os.Stat(dbPath + "-shm"); err == nil {
		return false
	}
	f, err := os.CreateTemp(filepath.Dir(dbPath), ".crewship-ro-probe-*.tmp")
	if err != nil {
		return true
	}
	name := f.Name()
	_ = f.Close()
	_ = os.Remove(name)
	return false
}
