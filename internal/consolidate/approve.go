package consolidate

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/crewship-ai/crewship/internal/inbox"
	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/memory"
)

// scoreJSONColumnCache memoises the score_json column-presence probe.
// The schema doesn't change during a process's lifetime — once the
// answer is known we never re-probe. sync.Map keys by *sql.DB pointer
// so multiple databases (tests) keep independent answers.
var scoreJSONColumnCache sync.Map

// hasScoreJSONColumn returns true when the score_json column exists
// on memory_proposals. Used to pick the SELECT shape in
// ExplainProposal so a binary deployed against a pre-v92 schema
// returns '{}' literally rather than failing the SELECT.
func hasScoreJSONColumn(ctx context.Context, db *sql.DB) bool {
	if v, ok := scoreJSONColumnCache.Load(db); ok {
		return v.(bool)
	}
	rows, err := db.QueryContext(ctx, `PRAGMA table_info(memory_proposals)`)
	if err != nil {
		// On probe failure assume the modern schema — the caller
		// will surface any real query error.
		scoreJSONColumnCache.Store(db, true)
		return true
	}
	defer rows.Close()
	var present bool
	for rows.Next() {
		// table_info columns: cid, name, type, notnull, dflt_value, pk
		var cid int
		var name, typ string
		var notnull int
		var dflt sql.NullString
		var pk int
		if err := rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk); err != nil {
			continue
		}
		if name == "score_json" {
			present = true
			break
		}
	}
	scoreJSONColumnCache.Store(db, present)
	return present
}

// Sentinel errors so the HTTP layer can map proposal-lookup failures to
// the right status code without parsing strings. The DB row identity is
// the canonical name (memory_proposals.id); the inbox row is a sibling
// projection — losing it doesn't change the proposal lifecycle, the
// audit trail just narrows.
var (
	// ErrProposalNotFound is returned when no memory_proposals row
	// matches the given id. HTTP handlers map to 404.
	ErrProposalNotFound = errors.New("memory proposal not found")
	// ErrProposalNotPending is returned when a row exists but its
	// status is not 'pending' — i.e. someone already approved or
	// rejected. Idempotent retries from a flaky client must NOT
	// re-merge the body; HTTP handlers map to 409.
	ErrProposalNotPending = errors.New("memory proposal not pending")
)

// ApprovalResult reports what an approve call did so the HTTP layer can
// echo it back to the caller without re-querying the DB.
type ApprovalResult struct {
	ProposalID    string
	CanonicalPath string
	RulesMerged   int
	WorkspaceID   string
	CrewID        string
	// VersionSha is populated when ApprovalOptions.BlobRoot was set
	// and a memory_versions row was recorded for the merged canonical
	// file. Empty when versioning is disabled or recording failed
	// (failures are logged best-effort; the approve itself still
	// succeeds because the canonical file is on disk).
	VersionSha string
}

// ApprovalOptions carries side-channel inputs the approve path needs
// beyond the proposal id + user id. Today there is one — BlobRoot —
// and it's a struct rather than a positional arg so that a future
// field (retention override, attestation token, etc.) does not break
// every caller. Zero value disables versioning silently.
type ApprovalOptions struct {
	// BlobRoot is the content-addressed memory-version blob directory.
	// Empty disables the post-merge RecordVersion call — approve still
	// succeeds, just without the v90 audit row.
	BlobRoot string
	// StorageRoot is the trusted storage base the crew memory tree lives
	// under (the consolidator's Config.OutputRoot). When set, the proposal
	// and canonical files are read with every component below it pinned
	// and symlinks refused. When empty, the final component is still read
	// without following a symlink.
	StorageRoot string
}

// proposalRow is the in-memory representation of a memory_proposals row
// for the approve/reject path. evidence_json is left as a raw string so
// the helper does not have to take a dependency on LearnedRule's shape
// (the canonical merge re-reads the rendered markdown body from disk).
type proposalRow struct {
	ID           string
	WorkspaceID  string
	CrewID       string
	ProposalPath string
	Status       string
	EvidenceJSON string
	RulesCount   int
}

// ApproveProposal merges a pending proposal's rendered body into the
// canonical learned-YYYY-MM-DD.md file for *today* (UTC), flips the
// memory_proposals row to status='approved' with decided_by_user_id +
// decided_at populated, resolves the matching inbox row with
// action='approved', and emits journal.EntryMemoryConsolidated so
// downstream readers (paymaster, dashboard) treat the rules as live.
//
// Atomicity: the canonical file append happens *before* the DB update.
// If the append fails (lock contention, disk error, missing proposal
// file), the function returns the error and the DB row stays 'pending'
// so a retry is safe. If the DB update fails after a successful
// append, the canonical file keeps the merged content but the
// proposal row stays 'pending' — the operator can re-approve idempotently
// and the second approve will discover its body already merged. (The
// merge is content-additive on the canonical file; the duplication is
// caught by the dedupAgainstPrior pass on the next consolidator tick
// because the pattern hash is already present.)
//
// Errors map: ErrProposalNotFound (no row) → 404, ErrProposalNotPending
// (status != 'pending') → 409, anything else → 500.
//
// The caller is expected to have checked auth (OWNER/ADMIN) before
// invoking — this helper is unauthenticated by design so the same
// function can serve a future CLI subcommand without a fake HTTP context.
func ApproveProposal(
	ctx context.Context,
	db *sql.DB,
	j journal.Emitter,
	logger *slog.Logger,
	proposalID, userID string,
	opts ApprovalOptions,
) (*ApprovalResult, error) {
	if logger == nil {
		logger = slog.Default()
	}

	row, err := loadProposalForDecision(ctx, db, proposalID)
	if err != nil {
		return nil, err
	}

	// Read the proposal body from disk and extract just the rules
	// section (everything below the "---" separator). The header
	// portion is proposal-specific scaffolding; the canonical file
	// has its own header and divider scheme already.
	//
	// The .proposed directory sits in a memory tree the crew can write,
	// so the read must not follow a symlink: approving merges these
	// bytes into a learned file every agent of the crew reads back.
	body, err := readStagedNoFollow(opts.StorageRoot, row.ProposalPath)
	if err != nil {
		return nil, fmt.Errorf("read proposal body: %w", err)
	}
	rulesBlock := extractRulesBody(string(body))

	now := time.Now().UTC()
	canonicalDir := filepath.Dir(row.ProposalPath)
	// proposal file lives in {outputDir}/.proposed/proposal-*.md, so
	// the canonical file lives one directory up.
	if filepath.Base(canonicalDir) == ".proposed" {
		canonicalDir = filepath.Dir(canonicalDir)
	}
	canonicalPath := filepath.Join(canonicalDir, "learned-"+now.Format("2006-01-02")+".md")

	var published []byte
	alreadyMerged := false
	if opts.BlobRoot != "" {
		// The ledger needs the blob store for its durable intent, so a
		// versioned approve is also a §8 contract write.
		var mergedPath string
		published, mergedPath, err = mutateIntoCanonical(ctx, db, row, userID, opts, canonicalPath, now, rulesBlock)
		if err == nil && published == nil {
			alreadyMerged = true
			canonicalPath = mergedPath
		}
	} else {
		published, err = mergeIntoCanonical(opts.StorageRoot, canonicalPath, now, rulesBlock)
	}
	if err != nil {
		return nil, fmt.Errorf("append to canonical: %w", err)
	}

	// Versioning hook: record the post-merge canonical file as a
	// memory_versions row + content-addressed blob. Best-effort —
	// failures log warn but never abort the approve. The audit
	// trail covers the human-decision event with writtenBy=userID
	// (distinct from the consolidator's own writes which use
	// writtenBy='consolidator').
	var versionSha string
	if opts.BlobRoot != "" && !alreadyMerged {
		auditPath := canonicalAuditPath(row.CrewID, filepath.Base(canonicalPath))
		if content := published; content != nil {
			parent, _ := memory.LatestVersionSha(ctx, db, row.WorkspaceID, auditPath)
			res, verr := memory.RecordVersion(ctx, db, memory.VersionRecord{
				WorkspaceID: row.WorkspaceID,
				Path:        auditPath,
				Tier:        memory.TierLearned,
				Content:     content,
				WrittenBy:   userID,
				ParentSha:   parent,
				BlobRoot:    opts.BlobRoot,
			})
			if verr != nil {
				logger.Warn("approve: version record failed",
					"err", verr, "proposal_id", row.ID, "audit_path", auditPath)
			} else {
				versionSha = res.Sha256
			}
		} else {
			logger.Warn("approve: canonical bytes unavailable for version record",
				"path", canonicalPath)
		}
	}

	if err := markProposalDecided(ctx, db, row.ID, "approved", userID, now); err != nil {
		// Canonical merge already landed — see func doc for the
		// idempotent-retry rationale.
		return nil, fmt.Errorf("mark approved: %w", err)
	}

	inbox.ResolveBySource(ctx, db, logger, inbox.KindMemoryConsolidation, row.ID, "approved", userID)

	if _, emitErr := j.Emit(ctx, journal.Entry{
		WorkspaceID: row.WorkspaceID,
		CrewID:      row.CrewID,
		Type:        journal.EntryMemoryConsolidated,
		ActorType:   journal.ActorUser,
		ActorID:     userID,
		Severity:    journal.SeverityNotice,
		Summary:     fmt.Sprintf("approved %d rule(s) into %s", row.RulesCount, canonicalPath),
		Payload: map[string]any{
			"proposal_id": row.ID,
			"rules_count": row.RulesCount,
			"output_path": canonicalPath,
			"approved_by": userID,
			"decided_at":  now.Format(time.RFC3339Nano),
		},
	}); emitErr != nil {
		// Journal emit is best-effort — the proposal IS approved
		// regardless. Log so operators can trace.
		logger.Warn("approve emit failed", "err", emitErr, "proposal_id", row.ID)
	}

	return &ApprovalResult{
		ProposalID:    row.ID,
		CanonicalPath: canonicalPath,
		RulesMerged:   row.RulesCount,
		WorkspaceID:   row.WorkspaceID,
		CrewID:        row.CrewID,
		VersionSha:    versionSha,
	}, nil
}

// RejectProposal flips the memory_proposals row to status='rejected'
// and resolves the inbox row with action='rejected'. The `.proposed/`
// file stays on disk for audit until a retention sweep removes it
// (separate concern). No journal entry is emitted on reject — the
// inbox audit trail and the existing EntryMemoryConsolidationProposed
// from the seed run carry the lineage.
//
// `reason` is optional; when non-empty it lands in the inbox
// resolved_action audit payload via a future payload upgrade (current
// inbox writer signature only takes action; reason rides on the
// memory_proposals row via an extension column once schema settles).
func RejectProposal(
	ctx context.Context,
	db *sql.DB,
	j journal.Emitter,
	logger *slog.Logger,
	proposalID, userID, reason string,
) error {
	if logger == nil {
		logger = slog.Default()
	}
	row, err := loadProposalForDecision(ctx, db, proposalID)
	if err != nil {
		return err
	}

	now := time.Now().UTC()
	if err := markProposalDecided(ctx, db, row.ID, "rejected", userID, now); err != nil {
		return fmt.Errorf("mark rejected: %w", err)
	}
	inbox.ResolveBySource(ctx, db, logger, inbox.KindMemoryConsolidation, row.ID, "rejected", userID)

	// Log the rejection reason at notice level so audit reviews
	// don't have to JOIN through memory_proposals for the "why".
	logger.Info("memory proposal rejected",
		"proposal_id", row.ID, "workspace_id", row.WorkspaceID,
		"crew_id", row.CrewID, "user_id", userID, "reason", reason)
	return nil
}

// ExplainProposal returns the raw proposal evidence + metadata for the
// HITL review UI. In PR #2 this is the un-scored body; PR #4 upgrades
// the same endpoint with per-signal scoring once writeProposal starts
// populating score_json.
type ProposalExplanation struct {
	ProposalID     string          `json:"proposal_id"`
	WorkspaceID    string          `json:"workspace_id"`
	CrewID         string          `json:"crew_id"`
	Status         string          `json:"status"`
	ProposalPath   string          `json:"proposal_path"`
	RulesCount     int             `json:"rules_count"`
	EntriesScanned int             `json:"entries_scanned"`
	CreatedAt      string          `json:"created_at"`
	DecidedAt      *string         `json:"decided_at,omitempty"`
	DecidedBy      *string         `json:"decided_by_user_id,omitempty"`
	Evidence       json.RawMessage `json:"evidence"`
	// Scores carries the per-rule ScoreResult breakdown populated
	// by writeProposal (PR #4 step 2). Shape:
	//   {"<rule_pattern>": ScoreResult, ...}
	// Empty object ('{}') for proposals created before PR #4 step
	// 2 — the v91 migration default keeps the column populated so
	// clients can blindly Unmarshal without nil-checks.
	Scores json.RawMessage `json:"scores"`
}

// ExplainProposal reads the row + evidence_json without side effects.
// Returns ErrProposalNotFound on miss.
func ExplainProposal(ctx context.Context, db *sql.DB, proposalID string) (*ProposalExplanation, error) {
	out := &ProposalExplanation{}
	var decidedAt, decidedBy sql.NullString
	var evidenceJSON string
	var scoreJSON sql.NullString
	var entriesScanned int
	// score_json was added in v92 (originally v91 on the PR #4 branch,
	// renumbered on rebase). COALESCE handles NULL values but not a
	// missing column — a binary deployed before the migration runs
	// would surface a hard query error. Detect column presence once
	// and pick the SELECT shape accordingly. After the migration runs
	// hasScoreJSONColumn returns true and the COALESCE form runs
	// normally; before, the literal '{}' AS score_json shape returns
	// the same shape so the caller code below doesn't branch.
	scoreCol := "COALESCE(score_json, '{}')"
	if !hasScoreJSONColumn(ctx, db) {
		scoreCol = "'{}'"
	}
	err := db.QueryRowContext(ctx, `
		SELECT id, workspace_id, crew_id, status, proposal_path,
		       rules_count, entries_scanned, created_at,
		       decided_at, decided_by_user_id, evidence_json,
		       `+scoreCol+`
		FROM memory_proposals WHERE id = ?`, proposalID).Scan(
		&out.ProposalID, &out.WorkspaceID, &out.CrewID, &out.Status,
		&out.ProposalPath, &out.RulesCount, &entriesScanned, &out.CreatedAt,
		&decidedAt, &decidedBy, &evidenceJSON, &scoreJSON,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrProposalNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("query proposal: %w", err)
	}
	out.EntriesScanned = entriesScanned
	if decidedAt.Valid {
		s := decidedAt.String
		out.DecidedAt = &s
	}
	if decidedBy.Valid {
		s := decidedBy.String
		out.DecidedBy = &s
	}
	out.Evidence = json.RawMessage(evidenceJSON)
	if scoreJSON.Valid && scoreJSON.String != "" {
		out.Scores = json.RawMessage(scoreJSON.String)
	} else {
		out.Scores = json.RawMessage("{}")
	}
	return out, nil
}

// --- internal helpers -----------------------------------------------------

// loadProposalForDecision fetches the proposal row and enforces the
// status=='pending' precondition. Single helper because approve and
// reject share the same lookup + guard semantics; the only difference
// is what they write afterward.
func loadProposalForDecision(ctx context.Context, db *sql.DB, proposalID string) (*proposalRow, error) {
	row := &proposalRow{}
	err := db.QueryRowContext(ctx, `
		SELECT id, workspace_id, crew_id, proposal_path, status, evidence_json, rules_count
		FROM memory_proposals WHERE id = ?`, proposalID).Scan(
		&row.ID, &row.WorkspaceID, &row.CrewID, &row.ProposalPath,
		&row.Status, &row.EvidenceJSON, &row.RulesCount,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrProposalNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("query proposal: %w", err)
	}
	if row.Status != "pending" {
		return nil, ErrProposalNotPending
	}
	return row, nil
}

// markProposalDecided is the single UPDATE path for both approve and
// reject. We also re-assert status='pending' in the WHERE so a racing
// second caller (e.g. two operators clicking Approve at the same
// instant) gets RowsAffected=0 and the caller maps to 409 by re-reading
// the row. Defensive — the loadProposalForDecision check already
// guards the common case.
func markProposalDecided(ctx context.Context, db *sql.DB, proposalID, status, userID string, decidedAt time.Time) error {
	res, err := db.ExecContext(ctx, `
		UPDATE memory_proposals
		SET status = ?, decided_at = ?, decided_by_user_id = ?
		WHERE id = ? AND status = 'pending'`,
		status, decidedAt.Format(time.RFC3339Nano), userID, proposalID,
	)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		// Race lost — re-read returns NotPending and the caller's
		// errors.Is check fires the 409.
		return ErrProposalNotPending
	}
	return nil
}

// mutateIntoCanonical merges the rules block through memory.Mutate (see
// appendLearned), so the learned file's revision in the mutation ledger
// advances with the bytes. The FileLock-only merge left the anchor at the
// pre-approve hash, and the next contract write to the same file was refused
// as memory_conflict.
//
// Every writer of learned files now goes through the contract, so the drift
// check is not overridden: a learned file edited outside the contract is a
// real conflict and the approve reports it rather than writing over it.
//
// A retry must be idempotent. Each attempt's request pins the bytes it read
// and the block carries the approve time, so a retry under an operation id an
// earlier approve already used is a different request (ErrOperationConflict).
// The ledger is therefore asked first whether an approve of this proposal has
// already published its block; if so, nothing is merged again and the
// returned path is the file that holds it. mergedAt is nil on that path: the
// first approve recorded the version snapshot.
func mutateIntoCanonical(ctx context.Context, db *sql.DB, row *proposalRow, userID string, opts ApprovalOptions, canonicalPath string, now time.Time, body string) (published []byte, mergedPath string, err error) {
	if path, merged, err := approveAlreadyMerged(ctx, db, row); err != nil {
		return nil, "", err
	} else if merged {
		return nil, path, nil
	}
	prefix := approveOperationPrefix(row.ID)
	published, err = appendLearned(ctx, db, learnedAppend{
		WorkspaceID: row.WorkspaceID,
		CrewID:      row.CrewID,
		ActorType:   "user",
		ActorID:     userID,
		Source:      "consolidator.approve",
		OperationID: func(attempt int) string { return fmt.Sprintf("%s%d", prefix, attempt) },
		Path:        canonicalPath,
		StorageRoot: opts.StorageRoot,
		BlobRoot:    opts.BlobRoot,
		Block:       func(exists bool) string { return BuildCanonicalAppendBlock(exists, now, body) },
	})
	if errors.Is(err, memory.ErrOperationConflict) {
		// A concurrent approve of this proposal published first under the
		// same operation id. Its decision write settles the proposal; this
		// one ends as not-pending in markProposalDecided.
		if path, merged, lerr := approveAlreadyMerged(ctx, db, row); lerr == nil && merged {
			return nil, path, nil
		}
	}
	if err != nil {
		return nil, "", err
	}
	return published, canonicalPath, nil
}

// approveAlreadyMerged reports whether an earlier approve of row already
// published its rules block, and in which file. It looks across every path of
// the workspace, not only today's file: a retry the next day must find the
// block that landed in yesterday's learned file.
func approveAlreadyMerged(ctx context.Context, db *sql.DB, row *proposalRow) (string, bool, error) {
	prefix := approveOperationPrefix(row.ID)
	var path string
	err := db.QueryRowContext(ctx, `
		SELECT canonical_path FROM memory_mutations
		 WHERE workspace_id = ? AND state = 'confirmed'
		   AND substr(operation_id, 1, ?) = ?
		 ORDER BY recorded_at DESC LIMIT 1`,
		row.WorkspaceID, len(prefix), prefix,
	).Scan(&path)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("look up earlier approve: %w", err)
	}
	return path, true, nil
}

func approveOperationPrefix(proposalID string) string {
	return "consolidate-approve:" + proposalID + ":"
}

// mergeIntoCanonical is appendToCanonical pinned to the storage root when one
// is configured, so the lock, the read and the write share one directory
// handle, and returns the published bytes so the version snapshot records
// exactly them. The crew can write this tree; only trusted callers run unrooted.
func mergeIntoCanonical(storageRoot, canonicalPath string, now time.Time, body string) ([]byte, error) {
	if storageRoot == "" {
		if err := appendToCanonical(canonicalPath, now, body); err != nil {
			return nil, err
		}
		// The merge landed; the snapshot that follows is best-effort.
		content, _ := readStagedNoFollow("", canonicalPath)
		return content, nil
	}
	return memory.UpdateFileRooted(storageRoot, canonicalPath, func(prior []byte, exists bool) ([]byte, error) {
		block := BuildCanonicalAppendBlock(exists, now, body)
		content := make([]byte, 0, len(prior)+len(block))
		content = append(content, prior...)
		return append(content, block...), nil
	})
}

// appendToCanonical merges the proposal's rules block into the
// canonical learned-YYYY-MM-DD.md under a memory.FileLock. Reuses the
// same block layout as the consolidator's appendRules — header on first
// write, divider between runs, trailing newline. The lock path mirrors
// the canonical path with a .lock suffix, which is the exact lock
// appendRules takes on the same file: that is what keeps the
// read-modify-write below safe against a consolidation tick landing
// mid-approval, not just against a second approver.
//
// Durability: the write goes through memory.WriteFileDurable — sibling
// tempfile, fsync, atomic rename over the canonical path, fsync of the
// parent dir. Append-only semantics are unchanged: the prior bytes go
// back out verbatim and the block only ever adds to them.
//
// This used to be O_CREATE|O_APPEND|O_WRONLY plus an explicit f.Sync(),
// which bought durability but not atomicity: the create and the write
// are two syscalls, and between them the file exists on disk with zero
// bytes (#1807, #1999). The FileLock above guards <path>.lock, so it
// serialises two approvers against each other and does nothing for a
// reader that takes no lock — and learned-*.md has exactly those
// readers: the audit watcher, the HITL proposal-diff endpoint, and
// agents reading their own learned rules. One landing in the window got
// an empty file rather than the previous good contents. A rename is
// atomic, so a reader now sees either the whole old file or the whole
// new one.
//
// The read-modify-write cost this shape used to be justified by is the
// same one consolidator.go's appendRules already pays for the identical
// file (up to proposalDiffMaxBytes = 8MiB), on a path that runs once per
// human approval rather than on a tick.
//
// Note the rename resets the file mode to 0o644, as every rename-based
// replace in the repo does. A symlinked target is refused outright
// (appendRules does the same for this same file): the rename would not
// write through it, but the pre-read would read through it, and those
// bytes become the prefix of what we write back.
func appendToCanonical(canonicalPath string, now time.Time, body string) error {
	if err := os.MkdirAll(filepath.Dir(canonicalPath), 0o755); err != nil {
		return fmt.Errorf("mkdir canonical: %w", err)
	}
	lk := memory.NewFileLock(canonicalPath + ".lock")
	if err := lk.Lock(); err != nil {
		return fmt.Errorf("lock canonical: %w", err)
	}
	defer func() { _ = lk.Unlock() }()

	// Refuse a planted final-component symlink before reading anything,
	// exactly as appendRules does for this same file. The prior bytes
	// become the prefix of the file we write back — so without this check a link dropped at the canonical
	// path copies its target verbatim into the crew's learned rules,
	// which the diff endpoint, the audit watcher, every agent projecting
	// shared memory and the memory_versions blob all read. (The old
	// O_APPEND wrote THROUGH the link instead — #1039's confused-deputy
	// write. The rename below already refuses to write through it; this
	// makes the read refuse too, and turns a planted link into a loud
	// error rather than either silent outcome.)
	if fi, lerr := os.Lstat(canonicalPath); lerr == nil && fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("canonical %s: refusing symlinked target", canonicalPath)
	}

	// Read the prior content once, inside the lock. The same bytes
	// serve both the header-vs-divider decision and — since the write
	// below is a whole-file replace rather than an O_APPEND — the
	// prefix the new block is appended to.
	//
	// The Lstat above gives the clear error message; the no-follow read
	// is what actually holds if the entry is swapped between the two.
	prior, readErr := memory.ReadFileNoFollow(canonicalPath)
	if readErr != nil && !errors.Is(readErr, fs.ErrNotExist) {
		// Only "not there yet" may be read as "this is the first
		// approval of the day". Any other read failure means we do not
		// know what we would be replacing, and the whole-file write
		// would silently drop it — where the old O_APPEND could shrug
		// and append blind. Refuse instead.
		return fmt.Errorf("read canonical: %w", readErr)
	}
	canonicalExists := readErr == nil
	block := BuildCanonicalAppendBlock(canonicalExists, now, body)

	content := make([]byte, 0, len(prior)+len(block))
	content = append(content, prior...)
	content = append(content, block...)
	if err := memory.WriteFileDurable(canonicalPath, content, 0o644); err != nil {
		return fmt.Errorf("write canonical: %w", err)
	}
	return nil
}

// BuildCanonicalAppendBlock returns the exact byte slice that
// appendToCanonical would append to a learned-*.md file given the
// supplied rules body. Pure function — no IO, no clocks beyond the
// caller's `now`. The HITL diff endpoint uses this to preview a
// merge without touching disk; appendToCanonical uses it to keep
// the preview and the write byte-identical.
//
// `canonicalExists` decides whether the block leads with the
// file's first-time header (false) or with the multi-block "---"
// divider (true). Either branch always ends with the rules body
// terminated by a newline so the next call has a clean append
// boundary.
func BuildCanonicalAppendBlock(canonicalExists bool, now time.Time, body string) string {
	var block strings.Builder
	if !canonicalExists {
		block.WriteString("# Learned rules — ")
		block.WriteString(now.Format("2006-01-02"))
		block.WriteString("\n\n")
		block.WriteString("Auto-generated by the consolidation worker; entries below were\n")
		block.WriteString("approved via the HITL review flow. Each rule lists the source\n")
		block.WriteString("journal entries under \"evidence\" so you can audit the reasoning.\n\n")
	} else {
		block.WriteString("\n---\n\n")
	}
	block.WriteString("## Approved at ")
	block.WriteString(now.Format("15:04:05 MST"))
	block.WriteString("\n\n")
	block.WriteString(body)
	if !strings.HasSuffix(body, "\n") {
		block.WriteByte('\n')
	}
	return block.String()
}

// CanonicalPathForProposal mirrors the proposal→canonical resolution
// approve.go does inline. Given a proposal_path that lives in
// {crewMemory}/.proposed/proposal-*.md, returns the learned-*.md
// path the merge would land in for `now`. Returned even when the
// canonical file does not exist yet — callers stat the path
// themselves when they need to distinguish.
//
// Exported so the HITL diff endpoint can resolve the same path
// the eventual approve would resolve, without forking the rule.
func CanonicalPathForProposal(proposalPath string, now time.Time) string {
	canonicalDir := filepath.Dir(proposalPath)
	if filepath.Base(canonicalDir) == ".proposed" {
		canonicalDir = filepath.Dir(canonicalDir)
	}
	return filepath.Join(canonicalDir, "learned-"+now.Format("2006-01-02")+".md")
}

// ExtractProposalRulesBody is the exported alias of the internal
// extractRulesBody helper. The diff endpoint needs the same
// header-stripping that ApproveProposal applies before invoking
// appendToCanonical; exposing the helper avoids duplicating the
// "split on first ---" rule.
func ExtractProposalRulesBody(body string) string {
	return extractRulesBody(body)
}

// extractRulesBody peels off the proposal markdown's header scaffolding
// and returns just the rule list. The proposal layout (see
// renderProposalMarkdown in proposed.go) puts the rules after a "---"
// divider; we keep everything after the first "---" line. If the
// proposal lacks a divider for any reason we return the full body so
// the worst case is "approver sees the header too" rather than "rules
// silently dropped".
func extractRulesBody(body string) string {
	idx := strings.Index(body, "\n---\n")
	if idx < 0 {
		return strings.TrimSpace(body)
	}
	return strings.TrimSpace(body[idx+len("\n---\n"):])
}

// readStagedNoFollow reads a file from a crew's memory tree without
// following symlinks. With a storage root, every component below the root
// is pinned and must not be a symlink; without one, only the final
// component is guarded. Non-regular files are refused either way.
func readStagedNoFollow(storageRoot, path string) ([]byte, error) {
	if storageRoot != "" {
		return memory.ReadFileNoFollowRoot(storageRoot, path)
	}
	return memory.ReadFileNoFollow(path)
}
