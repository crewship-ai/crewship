package consolidate

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/memory"
)

// execMigrationFile applies one production migration to the hand-built
// consolidate test schema, so ledger writes meet the real constraints.
func execMigrationFile(t *testing.T, exec func(string) error, name string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "database", "migrations", name))
	if err != nil {
		t.Fatalf("read migration %s: %v", name, err)
	}
	if err := exec(string(raw)); err != nil {
		t.Fatalf("apply migration %s: %v", name, err)
	}
}

// TestApproveProposal_AdvancesMutationLedger pins the study §6.4 1.0 bullet:
// a HITL approve that merges into a learned-*.md file must advance that key's
// revision in the mutation ledger. Before, approve took a bare FileLock and
// rewrote the file outside memory.Mutate, so the anchor kept the pre-approve
// hash and the next contract write to the same file failed with
// memory_conflict ("edited outside the memory contract").
func TestApproveProposal_AdvancesMutationLedger(t *testing.T) {
	db := openDB(t)
	defer db.Close()
	w := journal.NewWriter(db, quietLogger(), journal.WriterOptions{FlushSize: 1})
	defer w.Close()
	applyV89Schema(t, db)
	if _, err := db.Exec(`
CREATE TABLE IF NOT EXISTS memory_versions (
    id           TEXT PRIMARY KEY,
    workspace_id TEXT NOT NULL,
    path         TEXT NOT NULL,
    tier         TEXT NOT NULL,
    sha256       TEXT NOT NULL,
    bytes        INTEGER NOT NULL,
    written_at   TEXT NOT NULL DEFAULT (datetime('now','subsec')),
    written_by   TEXT,
    parent_sha   TEXT,
    payload_ref  TEXT NOT NULL
);`); err != nil {
		t.Fatalf("v90 schema: %v", err)
	}
	execMigrationFile(t, func(s string) error { _, err := db.Exec(s); return err },
		"20260910205604_memory_mutation_ledger.sql")

	proposalID, outputDir := seedPendingProposal(t, db, w)
	blobRoot := filepath.Join(outputDir, "versions")

	var proposalPath string
	if err := db.QueryRow(`SELECT proposal_path FROM memory_proposals WHERE id = ?`, proposalID).Scan(&proposalPath); err != nil {
		t.Fatalf("read proposal path: %v", err)
	}
	// The learned file the approve will land in already exists and is
	// anchored at revision 1 by a contract write — the shape every learned
	// file has once anything (restore, the memory API) touched it.
	canonical := CanonicalPathForProposal(proposalPath, time.Now().UTC())
	auditPath := canonicalAuditPath("crew_test", filepath.Base(canonical))
	ctx := context.Background()
	mreq := func(opID, content string) memory.MutateRequest {
		return memory.MutateRequest{
			Profile:     memory.ProfileLegacy,
			OperationID: opID,
			WorkspaceID: "ws_test",
			ActorType:   "user",
			ActorID:     "u_test",
			Source:      "test",
			Tier:        memory.TierLearned,
			Scope:       "crew:crew_test",
			Path:        canonical,
			AuditPath:   auditPath,
			Op:          memory.OpAppend,
			Content:     content,
			BlobRoot:    blobRoot,
		}
	}
	first, err := memory.Mutate(ctx, db, mreq("op-1", "# Learned rules\n\nseed\n"))
	if err != nil || first.Rejection != nil {
		t.Fatalf("seed mutate: %v %+v", err, first.Rejection)
	}

	appr, err := ApproveProposal(ctx, db, w, quietLogger(), proposalID, "operator_1",
		ApprovalOptions{BlobRoot: blobRoot})
	if err != nil {
		t.Fatalf("ApproveProposal: %v", err)
	}
	if appr.CanonicalPath != canonical {
		t.Fatalf("canonical = %s, want %s", appr.CanonicalPath, canonical)
	}

	var rev int64
	if err := db.QueryRow(`SELECT revision FROM memory_revisions WHERE workspace_id = 'ws_test' AND path = ?`,
		auditPath).Scan(&rev); err != nil {
		t.Fatalf("read anchor: %v", err)
	}
	if rev != first.Revision+1 {
		t.Fatalf("anchor revision = %d after approve, want %d", rev, first.Revision+1)
	}

	// The next contract write to the same file must not see drift.
	next, err := memory.Mutate(ctx, db, mreq("op-2", "after approve\n"))
	if err != nil {
		t.Fatalf("contract write after approve: %v", err)
	}
	if next.Revision != rev+1 {
		t.Errorf("revision after approve = %d, want %d", next.Revision, rev+1)
	}
	body, _ := os.ReadFile(canonical)
	for _, want := range []string{"seed\n", "approve me", "after approve\n"} {
		if !strings.Contains(string(body), want) {
			t.Errorf("canonical missing %q:\n%s", want, body)
		}
	}
	if strings.Count(string(body), "# Learned rules") != 1 {
		t.Errorf("approve onto an existing file must append a divider, not a second header:\n%s", body)
	}
}
