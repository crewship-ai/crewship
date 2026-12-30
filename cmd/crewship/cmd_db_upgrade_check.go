//go:build !clionly

package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"

	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/crewship-ai/crewship/internal/database"
)

var upgradeCheckCmd = &cobra.Command{
	Use:   "upgrade-check",
	Short: "Check a local rc.5 database before upgrading",
	Long: `Inspect a single read-only snapshot without starting the server or migrating.
A live WAL database requires its existing -wal and -shm files. SQLite may
update reader coordination in SHM. No database or WAL writes are requested.
Use --offline-copy only for a consistent, isolated, checkpointed copy that
cannot change during the check. Never use it on a live installation.
Exit 0 includes warnings, 5 means a proven conflict, 1 an incomplete check.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		target, err := requirePrivateLocalDB(cmd, "crewship db upgrade-check")
		if err != nil {
			return err
		}
		offline, _ := cmd.Flags().GetBool("offline-copy")
		report := inspectUpgrade(cmdContext(cmd), target.Path, offline)
		if err := newFormatter().AutoHuman(report, func() {
			fmt.Printf("Upgrade check   complete=%t   blocked=%t\nDatabase bytes  %d   required free bytes  %d   available bytes  %d\n", report.Complete, report.Blocked, report.DatabaseBytes, report.RequiredBytes, report.AvailableBytes)
			for _, f := range report.Findings {
				fmt.Printf("%-12s %-26s %d  %s\n", f.Severity, f.Code, f.Count, f.Action)
			}
		}); err != nil {
			return err
		}
		return upgradeOutcome(report)
	},
}

func init() {
	upgradeCheckCmd.Flags().Bool("offline-copy", false, "Read a detached, checkpointed copy with no sidecars as immutable")
	dbCmd.AddCommand(upgradeCheckCmd)
}

func upgradeOutcome(report database.UpgradeCheck) error {
	if report.Blocked {
		return cli.WithExitCode(errors.New("upgrade conflict"), cli.ExitConflict)
	}
	if !report.Complete {
		return cli.WithExitCode(errors.New("upgrade check incomplete"), cli.ExitGeneric)
	}
	return nil
}

func inspectUpgrade(ctx context.Context, path string, offline bool) database.UpgradeCheck {
	db, err := openUpgradeReader(ctx, path, offline)
	if err != nil {
		return database.UpgradeCheck{Findings: []database.UpgradeFinding{{Code: "source", Severity: "incomplete", Action: err.Error()}}}
	}
	defer db.Close()
	return database.CheckUpgrade(ctx, db, path)
}

var errUpgradeSource = errors.New("Cannot open a read-only snapshot. Check the local database, permissions and SQLite locks.")
var errUpgradeSidecars = errors.New("A live WAL database needs existing WAL and SHM files. Retry with the server running or use --offline-copy on a detached, checkpointed backup.")

// Use fixed errors even for malformed paths and driver failures. Never reuse
// caller-supplied DSN parameters or open the writer-configured database pool.
func openUpgradeReader(ctx context.Context, path string, offline bool) (*sql.DB, error) {
	if path == "" {
		return nil, errUpgradeSource
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, errUpgradeSource
	}
	abs, err = filepath.EvalSymlinks(abs)
	if err != nil {
		return nil, errUpgradeSource
	}
	info, err := os.Stat(abs)
	if err != nil || !info.Mode().IsRegular() {
		return nil, errUpgradeSource
	}
	f, err := os.Open(abs)
	if err != nil {
		return nil, errUpgradeSource
	}
	var header [20]byte
	_, err = f.ReadAt(header[:], 0)
	f.Close()
	if err != nil || string(header[:16]) != "SQLite format 3\x00" {
		return nil, errUpgradeSource
	}
	wal := header[18] == 2 || header[19] == 2
	for _, suffix := range []string{"-journal", "-wal", "-shm"} {
		side, err := os.Lstat(abs + suffix)
		if offline || !wal || suffix == "-journal" {
			if !os.IsNotExist(err) {
				return nil, errUpgradeSidecars
			}
		} else if err != nil || !side.Mode().IsRegular() || (suffix == "-shm" && side.Size() < 32768) {
			return nil, errUpgradeSidecars
		}
	}
	uri := url.URL{Scheme: "file", Path: filepath.ToSlash(abs)}
	opts := url.Values{"mode": {"ro"}, "_pragma": {"query_only(ON)", "busy_timeout(5000)", "temp_store(MEMORY)", "trusted_schema(OFF)"}}
	if offline {
		opts.Set("immutable", "1")
	}
	uri.RawQuery = opts.Encode()
	db, err := sql.Open("sqlite", uri.String())
	if err != nil {
		return nil, errUpgradeSource
	}
	db.SetMaxOpenConns(1)
	var readonly int
	if err := db.QueryRowContext(ctx, "PRAGMA query_only").Scan(&readonly); err != nil || readonly != 1 {
		db.Close()
		return nil, errUpgradeSource
	}
	return db, nil
}
