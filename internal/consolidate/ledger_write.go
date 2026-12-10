package consolidate

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"

	"github.com/crewship-ai/crewship/internal/memory"
	"github.com/crewship-ai/crewship/internal/memory/memdiff"
)

// The consolidator's writers publish through memory.Mutate, so every write to
// a learned file, a peer card or a user model advances that key's revision in
// the mutation ledger together with the bytes. A writer that went around the
// contract left the anchor at the old hash, and the next contract write to the
// same file was refused as "edited outside the memory contract".

// learnedAppendAttempts bounds the re-read loop in appendLearned. A conflict
// there means another writer changed the file between our read and Mutate's
// lock; one more read settles every realistic race.
const learnedAppendAttempts = 3

// learnedAppend is one append of a rules block to a learned-YYYY-MM-DD.md.
type learnedAppend struct {
	WorkspaceID string
	CrewID      string
	ActorType   string
	ActorID     string
	Source      string
	// OperationID names attempt n of this logical write. Each attempt pins a
	// different base, so it must be a different operation.
	OperationID func(attempt int) string
	Path        string
	StorageRoot string
	BlobRoot    string
	// Block renders the block for a file that does (true) or does not yet
	// (false) exist: the first block carries the header, later ones a divider.
	Block func(exists bool) string
}

// appendLearned appends a rules block to a learned file through memory.Mutate
// and returns the published bytes.
//
// The block's shape depends on whether the file exists, which Mutate's append
// cannot decide under its lock. So the prior bytes are read here and pinned
// with ExpectedSHA256: if another writer changes the file in between, Mutate
// refuses with memory_conflict and the loop re-reads.
//
// A file that is not in canonical form (CRLF line ends from an editor or an
// older writer) is imported as part of the same mutation: the base is
// normalised to LF with a new revision, which §8 requires instead of a silent
// rewrite, and the append lands on the canonical bytes.
func appendLearned(ctx context.Context, db *sql.DB, a learnedAppend) ([]byte, error) {
	auditPath := canonicalAuditPathFor(a.CrewID, a.Path)
	scope := ""
	if a.CrewID != "" {
		scope = "crew:" + a.CrewID
	}
	for attempt := 1; ; attempt++ {
		prior, err := readStagedNoFollow(a.StorageRoot, a.Path)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("read canonical: %w", err)
		}
		exists := err == nil
		sum := sha256.Sum256(prior)
		req := memory.MutateRequest{
			Profile:        memory.ProfileLegacy,
			OperationID:    a.OperationID(attempt),
			WorkspaceID:    a.WorkspaceID,
			ActorType:      a.ActorType,
			ActorID:        a.ActorID,
			Source:         a.Source,
			Tier:           memory.TierLearned,
			Scope:          scope,
			Path:           a.Path,
			AuditPath:      auditPath,
			Op:             memory.OpAppend,
			Content:        a.Block(exists),
			ExpectedSHA256: hex.EncodeToString(sum[:]),
			BlobRoot:       a.BlobRoot,
			StorageRoot:    a.StorageRoot,
		}
		if needsImport(prior) {
			// An explicit, empty removal list makes Mutate diff the base,
			// which is where Import normalises it; the diff check then
			// proves the append removed nothing.
			req.Import = true
			req.Removals = []memdiff.Removal{}
		}
		res, err := mutate(ctx, db, req)
		if errors.Is(err, memory.ErrMemoryConflict) && attempt < learnedAppendAttempts {
			continue
		}
		if err != nil {
			return nil, err
		}
		if res.Rejection != nil {
			return nil, fmt.Errorf("canonical write rejected (%s): %s", res.Rejection.Kind, res.Rejection.Message)
		}
		return res.Written, nil
	}
}

// needsImport reports whether prior is valid UTF-8 that is not in canonical
// form. Invalid UTF-8 cannot be imported; an append copies it through
// byte-for-byte as before rather than failing the write.
func needsImport(prior []byte) bool {
	if len(prior) == 0 {
		return false
	}
	canonical, err := memdiff.Normalize(prior)
	return err == nil && !bytes.Equal(canonical, prior)
}

// mutate picks the rooted entry point when a storage root pins the tree.
func mutate(ctx context.Context, db *sql.DB, req memory.MutateRequest) (memory.MutateResult, error) {
	if req.StorageRoot != "" {
		return memory.MutateRooted(ctx, db, req)
	}
	return memory.Mutate(ctx, db, req)
}

// cardLedger is where a peer card or user model write records its revision.
// With no BlobRoot the write still goes through Mutate (one lock, durable
// publish, symlink refusal) but has no ledger to record in.
type cardLedger struct {
	DB          *sql.DB
	BlobRoot    string
	StorageRoot string
}

// cardWrite is one whole-file write of a peer card or user model.
type cardWrite struct {
	WorkspaceID string
	OperationID string
	Source      string
	Scope       string
	Path        string
	AuditPath   string
	Content     string
}

// replaceCard publishes a regenerated peer card or user model through
// memory.Mutate so its revision advances with the bytes.
//
// These files are rebuilt whole by the sweep, and the privacy endpoints and
// the erasure paths still write and delete them outside the contract, so the
// anchor can legitimately trail the disk. The write therefore overrides drift
// (recorded on the mutation row as override_drift) instead of failing every
// later sweep: what it replaces is a derived summary the sweep has just
// recomputed, never a third party's text the ledger is there to protect.
func replaceCard(ctx context.Context, l cardLedger, w cardWrite) (memory.MutateResult, error) {
	db := l.DB
	if l.BlobRoot == "" {
		db = nil
	}
	res, err := mutate(ctx, db, memory.MutateRequest{
		Profile:       memory.ProfileLegacy,
		OperationID:   w.OperationID,
		WorkspaceID:   w.WorkspaceID,
		ActorType:     "consolidator",
		ActorID:       "consolidator",
		Source:        w.Source,
		Scope:         w.Scope,
		Path:          w.Path,
		AuditPath:     w.AuditPath,
		Op:            memory.OpReplace,
		Content:       w.Content,
		OverrideDrift: true,
		BlobRoot:      l.BlobRoot,
		StorageRoot:   l.StorageRoot,
	})
	if err != nil {
		return res, err
	}
	if res.Rejection != nil {
		return res, fmt.Errorf("write rejected (%s): %s", res.Rejection.Kind, res.Rejection.Message)
	}
	return res, nil
}

// canonicalAuditPathFor is canonicalAuditPath for a file named by its path.
func canonicalAuditPathFor(crewID, path string) string {
	return canonicalAuditPath(crewID, filepath.Base(path))
}
