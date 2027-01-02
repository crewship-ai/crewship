//go:build unix

package api

import (
	"database/sql/driver"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"

	"modernc.org/sqlite"

	"github.com/crewship-ai/crewship/internal/database"
	"github.com/crewship-ai/crewship/internal/testutil"
)

// The process is killed after the id is reserved and before the run is written.
func TestAgentRunCrashBeforeTheRunIsWritten(t *testing.T) {
	const env = "CREWSHIP_TEST_AGENT_RUN_CRASH_DIR"
	if dir := os.Getenv(env); dir != "" {
		sqlite.MustRegisterScalarFunction("kill_before_run", 0, func(*sqlite.FunctionContext, []driver.Value) (driver.Value, error) {
			_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
			select {}
		})
		db, err := database.Open(filepath.Join(dir, "runs.sqlite"))
		if err != nil {
			t.Fatal(err)
		}
		db.SetMaxOpenConns(1)
		if _, err := db.Exec(`CREATE TEMP TRIGGER crash BEFORE INSERT ON main.pipeline_runs BEGIN SELECT kill_before_run(); END`); err != nil {
			t.Fatal(err)
		}
		r := &agentRunRig{t: t, db: db.DB, ws: "crash-ws"}
		r.serve(true)
		t.Fatalf("survived: %+v", r.call(nil))
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "runs.sqlite")
	seed := testutil.MigratedDBAt(t, path)
	execOrFatal(t, seed.DB, `INSERT INTO workspaces(id,name,slug) VALUES('crash-ws','Crash','crash')`)
	seedAgentRunRows(t, seed.DB, "crash-ws", agentRunSendDef)
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestAgentRunCrashBeforeTheRunIsWritten$")
	cmd.Env = append(os.Environ(), env+"="+dir)
	output, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
		t.Fatalf("the process was not killed: %v\n%s", err, output)
	}
	db, err := database.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	drainBackgroundWork(t)
	var reserved string
	var runs int
	if err := db.QueryRow(`SELECT run_id,(SELECT COUNT(*) FROM pipeline_runs) FROM pipeline_run_idempotency`).Scan(&reserved, &runs); err != nil || runs != 0 {
		t.Fatalf("after the crash: reservation %q, %d runs, %v", reserved, runs, err)
	}
	r := &agentRunRig{t: t, db: db.DB, ws: "crash-ws"}
	r.serve(true)
	for range 2 {
		if got := r.call(nil); got.RunID != reserved || got.Status != "COMPLETED" {
			t.Fatalf("after the restart: %+v, want run %s", got, reserved)
		}
	}
	r.mustSend(1)
}
