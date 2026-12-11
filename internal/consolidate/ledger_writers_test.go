package consolidate

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/memory"
)

// applyLedgerSchema adds memory_versions and the real mutation-ledger
// migration to the hand-built consolidate test schema.
func applyLedgerSchema(t *testing.T, db *sql.DB) {
	t.Helper()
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
}

func anchorRevision(t *testing.T, db *sql.DB, workspaceID, auditPath string) int64 {
	t.Helper()
	var rev int64
	if err := db.QueryRow(`SELECT revision FROM memory_revisions WHERE workspace_id = ? AND path = ?`,
		workspaceID, auditPath).Scan(&rev); err != nil {
		t.Fatalf("read anchor %s: %v", auditPath, err)
	}
	return rev
}

func learnedMutate(canonical, blobRoot, opID, content string) memory.MutateRequest {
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
		AuditPath:   canonicalAuditPath("crew_test", filepath.Base(canonical)),
		Op:          memory.OpAppend,
		Content:     content,
		BlobRoot:    blobRoot,
	}
}

// The consolidator's own auto-mode append is a contract write: it advances
// the learned file's revision, so a later contract write and a later approve
// of the same file see no drift (approve no longer overrides it).
func TestConsolidatorRun_AppendAdvancesLedgerRevision(t *testing.T) {
	db := openDB(t)
	defer db.Close()
	w := journal.NewWriter(db, quietLogger(), journal.WriterOptions{FlushSize: 1})
	defer w.Close()
	applyV89Schema(t, db)
	applyLedgerSchema(t, db)

	out := t.TempDir()
	blobRoot := filepath.Join(out, "versions")
	now := time.Now().UTC()
	canonical := filepath.Join(out, "learned-"+now.Format("2006-01-02")+".md")
	auditPath := canonicalAuditPath("crew_test", filepath.Base(canonical))
	ctx := context.Background()

	seed, err := memory.Mutate(ctx, db, learnedMutate(canonical, blobRoot, "seed", "# Learned rules\n\nseed\n"))
	if err != nil || seed.Rejection != nil {
		t.Fatalf("seed: %v %+v", err, seed.Rejection)
	}

	ids := seedEntries(t, db, w, "ws_test", "crew_test", 12, journal.EntryPeerEscalation)
	reply := `[{"pattern":"auto rule","action":"act","evidence":["` + ids[0] + `","` + ids[1] + `"],"confidence":0.8}]`
	c := &Consolidator{DB: db, Journal: w, Summarizer: &stubSummarizer{Reply: reply}, Logger: quietLogger()}
	res, err := c.Run(ctx, Config{
		WorkspaceID: "ws_test", CrewID: "crew_test", Since: time.Hour, MinEntries: 10,
		OutputDir: out, BlobRoot: blobRoot,
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.RulesAppended != 1 {
		t.Fatalf("RulesAppended = %d, want 1", res.RulesAppended)
	}
	if rev := anchorRevision(t, db, "ws_test", auditPath); rev != seed.Revision+1 {
		t.Fatalf("revision after the run = %d, want %d", rev, seed.Revision+1)
	}

	next, err := memory.Mutate(ctx, db, learnedMutate(canonical, blobRoot, "after-run", "after run\n"))
	if err != nil {
		t.Fatalf("contract write after the run saw drift: %v", err)
	}
	if next.Revision != seed.Revision+2 {
		t.Errorf("revision = %d, want %d", next.Revision, seed.Revision+2)
	}
	body, _ := os.ReadFile(canonical)
	for _, want := range []string{"seed\n", "auto rule", "after run\n"} {
		if !strings.Contains(string(body), want) {
			t.Errorf("learned file missing %q:\n%s", want, body)
		}
	}
	if strings.Count(string(body), "# Learned rules") != 1 {
		t.Errorf("the run must append a divider onto an existing file, not a second header:\n%s", body)
	}
}

// A retry of an approve whose merge already landed but whose decision write
// failed (the proposal is still pending) must finish the approve, not fail on
// the operation id it already used, and must not merge the rules twice.
func TestApproveProposal_RetryAfterMergeIsIdempotent(t *testing.T) {
	db := openDB(t)
	defer db.Close()
	w := journal.NewWriter(db, quietLogger(), journal.WriterOptions{FlushSize: 1})
	defer w.Close()
	applyV89Schema(t, db)
	applyLedgerSchema(t, db)

	proposalID, outputDir := seedPendingProposal(t, db, w)
	opts := ApprovalOptions{BlobRoot: filepath.Join(outputDir, "versions")}
	ctx := context.Background()
	first, err := ApproveProposal(ctx, db, w, quietLogger(), proposalID, "operator_1", opts)
	if err != nil {
		t.Fatalf("first approve: %v", err)
	}
	// The decision write failed after the merge: the proposal is pending.
	if _, err := db.Exec(`UPDATE memory_proposals SET status = 'pending', decided_at = NULL, decided_by_user_id = NULL WHERE id = ?`, proposalID); err != nil {
		t.Fatal(err)
	}
	// Someone else appended in between, so a fresh attempt would pin a
	// different base and carry a later timestamp: a different request.
	auditPath := canonicalAuditPath("crew_test", filepath.Base(first.CanonicalPath))
	before := anchorRevision(t, db, "ws_test", auditPath)
	if _, err := memory.Mutate(ctx, db, learnedMutate(first.CanonicalPath, opts.BlobRoot, "between", "between\n")); err != nil {
		t.Fatalf("write between the approves: %v", err)
	}
	time.Sleep(2 * time.Millisecond)

	second, err := ApproveProposal(ctx, db, w, quietLogger(), proposalID, "operator_1", opts)
	if err != nil {
		t.Fatalf("retried approve: %v", err)
	}
	if second.CanonicalPath != first.CanonicalPath {
		t.Errorf("retry reports %s, want the file holding the block %s", second.CanonicalPath, first.CanonicalPath)
	}
	var status string
	if err := db.QueryRow(`SELECT status FROM memory_proposals WHERE id = ?`, proposalID).Scan(&status); err != nil || status != "approved" {
		t.Fatalf("status after retry = %q, %v", status, err)
	}
	body, _ := os.ReadFile(first.CanonicalPath)
	if n := strings.Count(string(body), "approve me"); n != 1 {
		t.Fatalf("rules merged %d times, want once:\n%s", n, body)
	}
	if rev := anchorRevision(t, db, "ws_test", auditPath); rev != before+1 {
		t.Errorf("revision = %d after the retry, want %d (the retry writes nothing)", rev, before+1)
	}
	// A later approve of the decided proposal is the 409, not a 500.
	if _, err := ApproveProposal(ctx, db, w, quietLogger(), proposalID, "operator_1", opts); !errors.Is(err, ErrProposalNotPending) {
		t.Fatalf("approve of a decided proposal: %v, want ErrProposalNotPending", err)
	}
}

// A learned file with CRLF line ends (an editor, an older writer) is imported
// by the approve's mutation, not refused with memory_not_canonical, and the
// result is canonical.
func TestApproveProposal_ImportsACRLFLearnedFile(t *testing.T) {
	db := openDB(t)
	defer db.Close()
	w := journal.NewWriter(db, quietLogger(), journal.WriterOptions{FlushSize: 1})
	defer w.Close()
	applyV89Schema(t, db)
	applyLedgerSchema(t, db)

	proposalID, outputDir := seedPendingProposal(t, db, w)
	var proposalPath string
	if err := db.QueryRow(`SELECT proposal_path FROM memory_proposals WHERE id = ?`, proposalID).Scan(&proposalPath); err != nil {
		t.Fatal(err)
	}
	canonical := CanonicalPathForProposal(proposalPath, time.Now().UTC())
	if err := os.WriteFile(canonical, []byte("# Learned rules\r\n\r\nhand edited\r\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	blobRoot := filepath.Join(outputDir, "versions")
	if _, err := ApproveProposal(context.Background(), db, w, quietLogger(), proposalID, "operator_1",
		ApprovalOptions{BlobRoot: blobRoot}); err != nil {
		t.Fatalf("approve onto a CRLF learned file: %v", err)
	}
	body, _ := os.ReadFile(canonical)
	if strings.Contains(string(body), "\r") {
		t.Errorf("learned file still has CRLF after the import:\n%q", body)
	}
	for _, want := range []string{"hand edited\n", "approve me"} {
		if !strings.Contains(string(body), want) {
			t.Errorf("learned file missing %q:\n%s", want, body)
		}
	}
	var normalized int
	if err := db.QueryRow(`SELECT normalized_base FROM memory_mutations WHERE workspace_id = 'ws_test' AND state = 'confirmed'`).Scan(&normalized); err != nil {
		t.Fatal(err)
	}
	if normalized != 1 {
		t.Errorf("normalized_base = %d, want the import recorded", normalized)
	}
	if rev := anchorRevision(t, db, "ws_test", canonicalAuditPath("crew_test", filepath.Base(canonical))); rev != 1 {
		t.Errorf("revision = %d, want 1", rev)
	}
}

// With every learned-file writer on the contract, approve no longer
// overrides drift: bytes written outside the contract are a conflict the
// approve reports, and the hand edit is kept.
func TestApproveProposal_DriftIsAConflict(t *testing.T) {
	db := openDB(t)
	defer db.Close()
	w := journal.NewWriter(db, quietLogger(), journal.WriterOptions{FlushSize: 1})
	defer w.Close()
	applyV89Schema(t, db)
	applyLedgerSchema(t, db)

	proposalID, outputDir := seedPendingProposal(t, db, w)
	var proposalPath string
	if err := db.QueryRow(`SELECT proposal_path FROM memory_proposals WHERE id = ?`, proposalID).Scan(&proposalPath); err != nil {
		t.Fatal(err)
	}
	blobRoot := filepath.Join(outputDir, "versions")
	canonical := CanonicalPathForProposal(proposalPath, time.Now().UTC())
	ctx := context.Background()
	if _, err := memory.Mutate(ctx, db, learnedMutate(canonical, blobRoot, "seed", "seed\n")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(canonical, []byte("seed\nhand edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := ApproveProposal(ctx, db, w, quietLogger(), proposalID, "operator_1", ApprovalOptions{BlobRoot: blobRoot})
	if !errors.Is(err, memory.ErrMemoryConflict) {
		t.Fatalf("approve over drift: %v, want memory_conflict", err)
	}
	body, _ := os.ReadFile(canonical)
	if string(body) != "seed\nhand edit\n" {
		t.Errorf("the hand edit must be kept:\n%s", body)
	}
}

// A peer card sweep write goes through memory.Mutate: each write advances the
// card's revision, and a card changed outside the contract (the privacy
// endpoint) does not block the next sweep.
func TestSyncPeerCard_AdvancesLedgerRevision(t *testing.T) {
	db, wsID, userID, agentID := peerCardTestDB(t)
	base := t.TempDir()
	paths := memory.PeerPaths{AgentDir: filepath.Join(base, "crews", "c1", "agents", "dev", ".memory")}
	ledger := cardLedger{DB: db, BlobRoot: filepath.Join(base, "versions"), StorageRoot: base}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	cand := PeerCandidate{WorkspaceID: wsID, AgentID: agentID, AgentSlug: "dev", UserID: userID, MessageCount: 12}
	slug := memory.UserSlug(userID, wsID)
	auditPath := "agent:dev/peers/" + slug + ".md"
	ctx := context.Background()

	now := time.Now()
	if out := syncPeerCard(ctx, db, logger, DefaultPeerCardThreshold, cand, "first card", paths, ledger, now, false); out.Err != nil {
		t.Fatalf("first write: %v", out.Err)
	}
	if rev := anchorRevision(t, db, wsID, auditPath); rev != 1 {
		t.Fatalf("revision after the first write = %d, want 1", rev)
	}
	if err := os.WriteFile(paths.CardPath(slug), []byte("edited by the person\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out := syncPeerCard(ctx, db, logger, DefaultPeerCardThreshold, cand, "second card", paths, ledger, now.Add(time.Second), false); out.Err != nil {
		t.Fatalf("second write after an out-of-contract edit: %v", out.Err)
	}
	if rev := anchorRevision(t, db, wsID, auditPath); rev != 2 {
		t.Fatalf("revision after the second write = %d, want 2", rev)
	}
	got, _ := memory.LoadPeerCard(paths, userID, wsID)
	if got != "second card\n" && got != "second card" {
		t.Errorf("card = %q", got)
	}
	if out := syncPeerCard(ctx, db, logger, DefaultPeerCardThreshold, cand, strings.Repeat("x", memory.PeerCapBytes+1), paths, ledger, now.Add(2*time.Second), false); out.Err == nil {
		t.Error("a card over the cap must still be refused")
	}
}

// The user model sweep write goes through memory.Mutate the same way.
func TestSyncUserModel_AdvancesLedgerRevision(t *testing.T) {
	db, wsID, userID := userModelTestDB(t)
	if _, err := db.Exec(`INSERT INTO crews (id, workspace_id, name, slug) VALUES ('c1', ?, 'C', 'c1')`, wsID); err != nil {
		t.Fatalf("seed crew: %v", err)
	}
	base := t.TempDir()
	paths := memory.UserModelPaths{SharedDir: filepath.Join(base, "crews", "c1", "shared", ".memory")}
	ledger := cardLedger{DB: db, BlobRoot: filepath.Join(base, "versions"), StorageRoot: base}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	cand := UserModelCandidate{WorkspaceID: wsID, CrewID: "c1", UserID: userID, MessageCount: 12}
	slug := memory.UserSlug(userID, wsID)
	auditPath := "crew:c1/users/" + slug + ".md"
	ctx := context.Background()

	now := time.Now()
	for i, body := range []string{"Prefers concise answers.", "Prefers concise answers.\nWorks in Prague."} {
		if i == 1 {
			if err := os.WriteFile(paths.ModelPath(slug), []byte("hand edit\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		out := syncUserModel(ctx, db, logger, DefaultUserModelThreshold, cand, body, nil, paths, base, ledger, now.Add(time.Duration(i)*time.Second), false)
		if out.Err != nil {
			t.Fatalf("write %d: %v", i+1, out.Err)
		}
		if rev := anchorRevision(t, db, wsID, auditPath); rev != int64(i+1) {
			t.Fatalf("revision after write %d = %d, want %d", i+1, rev, i+1)
		}
	}
	got, _ := memory.LoadUserModel(paths, userID, wsID)
	if !strings.Contains(got, "Prague") {
		t.Errorf("model = %q", got)
	}
}
