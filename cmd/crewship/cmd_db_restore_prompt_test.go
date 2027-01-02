//go:build !clionly

package main

import (
	"database/sql"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/cli"
)

// killServer leaves the database as a killed server does: the change is only in
// the -wal file.
func killServer(t *testing.T, dbPath, change string) {
	t.Helper()
	live, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	live.SetMaxOpenConns(1)
	if _, err := live.Exec(`PRAGMA journal_mode=WAL; PRAGMA wal_autocheckpoint=0; ` + change); err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{}
	for _, suffix := range []string{"", "-wal", "-shm"} {
		if files[suffix], err = os.ReadFile(dbPath + suffix); err != nil {
			t.Fatal(err)
		}
	}
	if err := live.Close(); err != nil {
		t.Fatal(err)
	}
	for suffix, data := range files {
		if err := os.WriteFile(dbPath+suffix, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// A killed server leaves a -wal file, so the comparison before the question
// reads a private copy. While the question waits the server can come back, take
// access away and stop cleanly, which removes the -wal file. The comparison
// before the swap has to see that, and not the copy.
func TestRestoreSnapshotReadsTheDatabaseAgainAfterTheQuestion(t *testing.T) {
	guardCLIState(t)
	for _, tc := range []struct{ name, change, want string }{
		{"member removed", `DELETE FROM workspace_members`, `workspace member "u1@example.test in team" comes back`},
		{"password changed", `UPDATE users SET hashed_password = 'hash-new'`, `account "u1@example.test" changes back: password`},
		{"nothing changed", `UPDATE labels SET v = 'live'`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CREWSHIP_SERVER", "")
			t.Setenv("CREWSHIP_PROFILE", "")
			flagServer, flagProfile = "", ""
			cliCfg = &cli.CLIConfig{}
			dbPath := stageRestoreFixture(t)
			killServer(t, dbPath, `UPDATE labels SET v = 'live'`)
			pinDeadPort(t)

			asked := false
			origConfirm := dbConfirm
			t.Cleanup(func() { dbConfirm = origConfirm })
			dbConfirm = func(string) bool {
				asked = true
				changeAccess(t, dbPath, tc.change)
				if _, err := os.Lstat(dbPath + "-wal"); !errors.Is(err, fs.ErrNotExist) {
					t.Fatalf("the server did not stop cleanly: %v", err)
				}
				return true
			}
			restoreSnapshotList, restoreSnapshotYes, restoreSnapshotForce = false, false, false

			var err error
			out := covCaptureAll(t, func() { err = restoreSnapshotCmd.RunE(restoreSnapshotCmd, nil) })
			if !asked {
				t.Fatalf("stopped before the question: %v\n%s", err, out)
			}
			marker := "live"
			if tc.want == "" {
				marker = "snapshot"
				if err != nil {
					t.Fatalf("the restore stopped: %v", err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("access removed during the question came back: %v\n%s", err, out)
			}
			if got := readMarker(t, dbPath); got != marker {
				t.Errorf("marker = %q, want %q", got, marker)
			}
			if left, _ := filepath.Glob(dbPath + ".reading-*"); len(left) != 0 {
				t.Errorf("copies were left: %v", left)
			}
		})
	}
}
