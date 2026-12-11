//go:build !clionly

package main

import (
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/crewship-ai/crewship/internal/testutil"
)

// Boot recovery republishes an agent run's crashed intent only while the run
// still holds its authority. A run that is gone (no ledger attempt, no live
// run record) had its intent settled as conflicted; boot still succeeds and
// the file keeps its base bytes.
func TestRecoverMemoryBeforeServe_FencesAnIntentWhoseRunIsGone(t *testing.T) {
	db := testutil.MigratedSQLDB(t)
	root := t.TempDir()
	target := filepath.Join(root, "AGENT.md")
	target2 := []byte("never published\n")
	_, err := db.ExecContext(t.Context(), `INSERT INTO memory_mutations
		(id,workspace_id,path,canonical_path,scope,tier,operation_id,request_sha256,op,
		 base_revision,base_sha256,new_revision,target_sha256,target_bytes,target_blob_ref,state,recorded_at,
		 actor_type,actor_id,run_id,generation)
		VALUES ('m-gone','ws1','agent:a/AGENT.md',?,'agent:a','AGENT','op-gone','request','replace',
		0,?,1,?,?,'blob','intent','2026-12-11T00:00:00Z','agent','agent-a','run-gone',3)`,
		target, hashBootContent(nil), hashBootContent(target2), len(target2))
	if err != nil {
		t.Fatal(err)
	}
	if err := recoverMemoryBeforeServe(t.Context(), db, root, root, slog.Default()); err != nil {
		t.Fatalf("boot with a fenced intent: %v", err)
	}
	var state string
	if err := db.QueryRowContext(t.Context(), `SELECT state FROM memory_mutations WHERE id='m-gone'`).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != "conflicted" {
		t.Fatalf("intent of a gone run left %q, want conflicted", state)
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("recovery published for a gone run: %v", err)
	}
}

func TestMemoryVersionsBlobRoot(t *testing.T) {
	if got := memoryVersionsBlobRoot(""); got != "" {
		t.Fatalf("no memory root = %q, want no ledger", got)
	}
	root := filepath.Join(t.TempDir(), "memory")
	if got := memoryVersionsBlobRoot(root); got != filepath.Join(root, "versions") {
		t.Fatalf("blob root = %q", got)
	}
}
