package pipeline

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/crewship-ai/crewship/internal/tsformat"
)

// PipelineVersion is one immutable snapshot in a pipeline's edit
// history. v78 stored only the latest definition_json; v79 adds
// pipeline_versions so every save creates a new row keyed
// (pipeline_id, version) and pipelines.head_version points at the
// "current" one.
//
// Version is monotonic per pipeline_id (1, 2, 3, ...). Content-hash
// dedup within the legacy authority means re-saving its archived DSL creates
// no new row. Bounded publications retain their separate identity, and
// head_version REPOINTS at the existing row (#996). The author fields
// capture provenance so the diff UI can render
// "v3 by agent xyz on 2026-05-07" rows.
type PipelineVersion struct {
	ChatOriginID   string `json:"-"` // Server-owned inherited chat authority; never authored metadata.
	ID             string
	PipelineID     string
	Version        int
	DefinitionJSON string
	DefinitionHash string
	AuthorType     string // agent | user | system | imported
	AuthorID       string
	ParentVersion  *int
	ChangeSummary  string
	CreatedAt      time.Time
}

// SaveVersion persists a new immutable version for the given
// pipeline and bumps head_version. NOTE: this is the STANDALONE,
// non-transactional variant with no production callers today —
// Store.Save goes through saveVersionTx so the head pointer and the
// new row land atomically with the definition_json write. SaveVersion
// moves head_version WITHOUT touching pipelines.definition_json; a
// future caller must keep the two in step itself.
//
// Returns the persisted version. If a version with the same
// definition_hash already exists for this pipeline, returns the
// existing row (idempotent) and REPOINTS head_version at it (#996) —
// no new row, but the head pointer follows the saved content so an
// A→B→A cycle never leaves head_version on B while A is live.
func (s *Store) SaveVersion(ctx context.Context, in SaveVersionInput) (*PipelineVersion, error) {
	if in.PipelineID == "" {
		return nil, errors.New("SaveVersion: pipeline_id required")
	}
	if in.DefinitionJSON == "" {
		return nil, errors.New("SaveVersion: definition_json required")
	}
	if in.AuthorType == "" {
		in.AuthorType = "agent"
	}

	hash := definitionHash(in.DefinitionJSON)

	// Check for existing version with same hash — idempotent save.
	var existingVersionID string
	var existingVersionNum int
	err := s.db.QueryRowContext(ctx, `
SELECT id, version FROM pipeline_versions
WHERE pipeline_id = ? AND definition_hash = ? AND authority_fingerprint = 'legacy-trusted:v1'
LIMIT 1`, in.PipelineID, hash).Scan(&existingVersionID, &existingVersionNum)
	if err == nil {
		// Already exists — repoint head at the existing row (#996)
		// and return it. No new version number is minted.
		if _, err := s.db.ExecContext(ctx,
			`UPDATE pipelines SET head_version = ?, updated_at = ? WHERE id = ?`,
			existingVersionNum, time.Now().UTC().Format(time.RFC3339Nano), in.PipelineID,
		); err != nil {
			return nil, fmt.Errorf("SaveVersion: repoint head (dedup): %w", err)
		}
		return s.getVersionByID(ctx, existingVersionID)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("SaveVersion: hash lookup: %w", err)
	}

	// New version: query current head, increment, insert.
	var currentHead int
	err = s.db.QueryRowContext(ctx,
		`SELECT COALESCE(MAX(version), 0) FROM pipeline_versions WHERE pipeline_id = ?`,
		in.PipelineID,
	).Scan(&currentHead)
	if err != nil {
		return nil, fmt.Errorf("SaveVersion: max version: %w", err)
	}

	newVersion := currentHead + 1
	id := generateVersionID()
	now := time.Now().UTC()

	parentVal := sql.NullInt64{}
	if in.ParentVersion != nil {
		parentVal = sql.NullInt64{Int64: int64(*in.ParentVersion), Valid: true}
	} else if currentHead > 0 {
		// Default: parent is the current head
		parentVal = sql.NullInt64{Int64: int64(currentHead), Valid: true}
	}

	_, err = s.db.ExecContext(ctx, `
INSERT INTO pipeline_versions (
    id, pipeline_id, version, definition_json, definition_hash,
    author_type, author_id, parent_version, change_summary, created_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		id, in.PipelineID, newVersion, in.DefinitionJSON, hash,
		in.AuthorType, in.AuthorID, parentVal, nullStr(in.ChangeSummary),
		now.Format(time.RFC3339Nano),
	)
	if err != nil {
		// UNIQUE (pipeline_id, version) violation should be impossible
		// thanks to the MAX query, but a concurrent save could race.
		// Treat as conflict — caller can retry.
		if isUniqueViolation(err) {
			return nil, fmt.Errorf("SaveVersion: race on version %d (retry): %w", newVersion, err)
		}
		return nil, fmt.Errorf("SaveVersion: insert: %w", err)
	}

	// Update head pointer on pipelines table.
	if _, err := s.db.ExecContext(ctx,
		`UPDATE pipelines SET head_version = ?, updated_at = ? WHERE id = ?`,
		newVersion, now.Format(time.RFC3339Nano), in.PipelineID,
	); err != nil {
		return nil, fmt.Errorf("SaveVersion: update head: %w", err)
	}

	return &PipelineVersion{
		ID:             id,
		PipelineID:     in.PipelineID,
		Version:        newVersion,
		DefinitionJSON: in.DefinitionJSON,
		DefinitionHash: hash,
		AuthorType:     in.AuthorType,
		AuthorID:       in.AuthorID,
		ParentVersion:  derefIntPtr(parentVal),
		ChangeSummary:  in.ChangeSummary,
		CreatedAt:      now,
	}, nil
}

// SaveVersionInput is the payload for Store.SaveVersion. Mirrors
// SaveInput's Author block but without the test-run gate (versions
// piggyback on Save's gate).
type SaveVersionInput struct {
	PipelineID     string
	DefinitionJSON string
	AuthorType     string // agent | user | system | imported
	AuthorID       string
	ParentVersion  *int
	ChangeSummary  string
}

// ListVersions returns the pipeline's full version history,
// newest first. Pagination via Limit (default 100, max 500).
func (s *Store) ListVersions(ctx context.Context, pipelineID string, limit int) ([]*PipelineVersion, error) {
	if pipelineID == "" {
		return nil, errors.New("ListVersions: pipeline_id required")
	}
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT id, pipeline_id, version, definition_json, definition_hash,
       author_type, author_id, parent_version, COALESCE(change_summary, ''),
       created_at, COALESCE(chat_origin_id,'')
FROM pipeline_versions
WHERE pipeline_id = ?
ORDER BY version DESC
LIMIT ?`, pipelineID, limit)
	if err != nil {
		return nil, fmt.Errorf("ListVersions: %w", err)
	}
	defer rows.Close()
	var out []*PipelineVersion
	for rows.Next() {
		v, err := scanVersion(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// GetVersion returns one specific version by (pipeline_id, version
// number). Used by /pipelines/{slug}/versions/{n} endpoints and by
// the executor when a run pins to a specific version.
func (s *Store) GetVersion(ctx context.Context, pipelineID string, version int) (*PipelineVersion, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT id, pipeline_id, version, definition_json, definition_hash,
       author_type, author_id, parent_version, COALESCE(change_summary, ''),
       created_at, COALESCE(chat_origin_id,'')
FROM pipeline_versions
WHERE pipeline_id = ? AND version = ?`, pipelineID, version)
	if err != nil {
		return nil, fmt.Errorf("GetVersion: %w", err)
	}
	defer rows.Close()
	if !rows.Next() {
		return nil, ErrNotFound
	}
	return scanVersion(rows)
}

// Rollback updates pipelines.head_version to a previous version
// AND copies that version's definition_json back into
// pipelines.definition_json so the regular Get/List paths see the
// rolled-back DSL.
//
// Rollback does NOT delete intervening versions — they stay in the
// history. The next save of NEW content creates a new version whose
// parent is MAX(version) (the numbering high-water mark, not the
// rolled-back head); a save whose content matches an existing row
// repoints head at that row instead of minting one (#996). Timeline:
//
//	v1 → v2 → v3 → v4 → ROLLBACK to v2 (head=2) → save fix → v5
//
// This preserves auditability: "we tried v3 + v4, neither worked,
// rolled to v2, fixed forward as v5".
func (s *Store) Rollback(ctx context.Context, pipelineID string, targetVersion int) (*Pipeline, error) {
	return s.RollbackAudited(ctx, pipelineID, targetVersion, "", nil)
}

// RollbackAudited is Rollback. When it gives a routine without an origin binding
// the one of the version, restored records that in the same transaction. userID
// is who approves the version by making it live; without one it goes live
// unapproved, and a version that needs a review does not run.
func (s *Store) RollbackAudited(ctx context.Context, pipelineID string, targetVersion int, userID string, restored func(tx *sql.Tx, origin string) error) (*Pipeline, error) {
	target, err := s.GetVersion(ctx, pipelineID, targetVersion)
	if err != nil {
		return nil, fmt.Errorf("Rollback: load target: %w", err)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("Rollback: begin: %w", err)
	}
	defer tx.Rollback() // best effort after commit
	// Keep the compatibility check and HEAD update atomic, just like Save.
	if err := s.checkSchedulePresetsTx(ctx, tx, pipelineID, target.DefinitionJSON); err != nil {
		return nil, fmt.Errorf("Rollback: validate schedule presets: %w", err)
	}
	now := tsformat.Format(time.Now())
	res, err := tx.ExecContext(ctx, `
UPDATE pipelines
SET head_version = ?, definition_json = ?, definition_hash = ?, updated_at = ?,
    publication_authority_fingerprint = (SELECT authority_fingerprint FROM pipeline_versions WHERE pipeline_id=? AND version=?)
WHERE id = ? AND deleted_at IS NULL`,
		target.Version, target.DefinitionJSON, target.DefinitionHash, now, pipelineID, targetVersion, pipelineID,
	)
	if err != nil {
		return nil, fmt.Errorf("Rollback: update pipeline: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, ErrNotFound
	}
	if userID != "" {
		if err := s.approveLiveTx(ctx, tx, pipelineID, userID, decisionRollback); err != nil {
			return nil, fmt.Errorf("Rollback: %w", err)
		}
	}
	origin, err := rollbackOrigin(ctx, tx, pipelineID, target.ChatOriginID)
	if err != nil {
		return nil, fmt.Errorf("Rollback: routine origin: %w", err)
	}
	if origin != "" && restored != nil {
		if err := restored(tx, origin); err != nil {
			return nil, fmt.Errorf("Rollback: audit origin: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("Rollback: commit: %w", err)
	}
	return s.GetByID(ctx, pipelineID)
}

// HeadVersion returns pipelines.head_version for the given pipeline —
// the version row whose content is live in definition_json. Display
// surfaces (versions API/CLI/UI) derive the HEAD marker from this,
// never from MAX(version): after a rollback (or a dedup'd A→B→A save)
// the head points at an OLDER row (#996).
func (s *Store) HeadVersion(ctx context.Context, pipelineID string) (int, error) {
	var head int
	err := s.db.QueryRowContext(ctx,
		`SELECT head_version FROM pipelines WHERE id = ? AND deleted_at IS NULL`, pipelineID,
	).Scan(&head)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrNotFound
	}
	if err != nil {
		return 0, fmt.Errorf("HeadVersion: %w", err)
	}
	return head, nil
}

// getVersionByID is the internal lookup by pipeline_versions.id —
// used by SaveVersion's idempotent return path.
func (s *Store) getVersionByID(ctx context.Context, id string) (*PipelineVersion, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT id, pipeline_id, version, definition_json, definition_hash,
       author_type, author_id, parent_version, COALESCE(change_summary, ''),
       created_at, COALESCE(chat_origin_id,'')
FROM pipeline_versions
WHERE id = ?`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	if !rows.Next() {
		return nil, ErrNotFound
	}
	return scanVersion(rows)
}

func scanVersion(rs rowScanner) (*PipelineVersion, error) {
	var (
		v            PipelineVersion
		parent       sql.NullInt64
		createdAtStr string
		summary      string
	)
	err := rs.Scan(
		&v.ID, &v.PipelineID, &v.Version, &v.DefinitionJSON, &v.DefinitionHash,
		&v.AuthorType, &v.AuthorID, &parent, &summary, &createdAtStr, &v.ChatOriginID,
	)
	if err != nil {
		return nil, err
	}
	if parent.Valid {
		x := int(parent.Int64)
		v.ParentVersion = &x
	}
	v.ChangeSummary = summary
	v.CreatedAt = parseTimeOrZero(createdAtStr)
	return &v, nil
}

// derefIntPtr converts a sql.NullInt64 to *int for the response shape.
func derefIntPtr(n sql.NullInt64) *int {
	if !n.Valid {
		return nil
	}
	x := int(n.Int64)
	return &x
}

// generateVersionID mints a "plnv_" CUID for pipeline_versions.id.
// Same shape as generatePipelineID but with a different prefix so
// log lines + journal entries can pattern-match by entity kind.
func generateVersionID() string {
	ts := time.Now().UnixMilli()
	c := versionIDCounter.Add(1)
	tail := c % 65536
	const hexdigits = "0123456789abcdef"
	var b strings.Builder
	b.WriteString("plnv_c")
	b.WriteString(strconv.FormatInt(ts, 36))
	b.WriteByte(hexdigits[(tail>>12)&0xf])
	b.WriteByte(hexdigits[(tail>>8)&0xf])
	b.WriteByte(hexdigits[(tail>>4)&0xf])
	b.WriteByte(hexdigits[tail&0xf])
	// 8 hex chars from random
	rb := make([]byte, 4)
	if _, err := cryptoReadFull(rb); err != nil {
		for i := range rb {
			rb[i] = byte(c >> (i * 8))
		}
	}
	for _, x := range rb {
		b.WriteByte(hexdigits[x>>4])
		b.WriteByte(hexdigits[x&0xf])
	}
	return b.String()
}

var versionIDCounter atomic.Uint64

// cryptoReadFull is a tiny shim around crypto/rand.Read so the test
// path can swap it. Production uses the real RNG; this signature
// makes future fault-injection trivial.
func cryptoReadFull(b []byte) (int, error) {
	return rand.Read(b)
}
