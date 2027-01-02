package pipeline

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/access"
	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

// ErrVersionNotApproved refuses a run of a routine version that needs a
// person's approval and has none.
var ErrVersionNotApproved = errors.New("this version of the routine needs approval before it can run; ask a MANAGER, an ADMIN or an OWNER to approve it, or run an approved version")

// ErrVersionUnreadable refuses a version whose stored definition cannot be
// read, so nobody can tell what it would do.
var ErrVersionUnreadable = errors.New("the stored definition of this routine version cannot be read; save the routine again")

// VersionRefused is ErrVersionNotApproved that names the routine and the
// version a run was refused for. Version is 0 when its content is no version.
type VersionRefused struct {
	Slug, ID string
	Version  int
	cause    refusalCause
	err      error
}

// refusalCause tells apart what helps against ErrVersionNotApproved.
type refusalCause string

const (
	// Somebody can approve the version.
	causeNotApproved refusalCause = "not_approved"
	// The recipe that would run is not what the version says, so approving the
	// version again changes nothing.
	causeChangedStep refusalCause = "changed_step"
	// The content is none of the versions kept, so there is none to approve.
	causeNoVersion refusalCause = "no_version"
)

func (r *VersionRefused) Error() string { return r.err.Error() }
func (r *VersionRefused) Unwrap() error { return r.err }

// refusedCallError is a refusal further down a chain of calls. Its text already
// names every routine on the way.
type refusedCallError struct {
	error
	refused *VersionRefused
}

func (e refusedCallError) Unwrap() error { return e.refused }

// refusedStart answers whether err kept a run from starting: the routine's own
// state, or a check that could not be made.
func refusedStart(err error) bool {
	var unchecked *StartCheckFailed
	return errors.As(err, &unchecked) || errors.Is(err, ErrVersionNotApproved) || errors.Is(err, ErrVersionUnreadable) ||
		errors.Is(err, ErrPinnedVersionNotFound) || errors.Is(err, ErrRoutineNotActive) || errors.Is(err, ErrRoutineChanged)
}

// Where an approval in routine_version_approvals comes from.
const (
	decisionApproved  = "approved"  // a proposal or a disabled routine was made live
	decisionVersion   = "version"   // one stored version was approved on its own
	decisionPublished = "published" // a person saved, published or imported it live
	decisionRollback  = "rollback"
	// decisionBefore is nobody's decision: the version was live when approvals
	// began, and counts only while it stays live.
	decisionBefore = "before_approvals"
)

// versionChoice names what is about to run or to be named by a trigger.
type versionChoice struct {
	workspace, id string
	version       *int   // nil: the version with hash, or the live one
	hash          string // the content the caller goes on with, "" when it has none yet
	// effective is the recipe as it would run, nil for the stored one. A step
	// override and the recipe of a waiting run can differ from the version.
	effective *DSL
	// crew the caller goes on with. A routine that has since moved to another
	// one is ErrRoutineChanged. nil when nothing depends on it.
	crew *string
	// start also asks that the routine may run now.
	start bool
}

// checkVersion answers whether the chosen version may run. One statement reads
// the routine, its version and the approval, so inside the transaction that
// writes a run they all belong to the same moment.
func checkVersion(ctx context.Context, q sqlExecQuerier, c versionChoice) error {
	_, err := inspectVersion(ctx, q, c)
	if err != nil && !isVersionAnswer(err) {
		return NewStartCheckFailed(err)
	}
	return err
}

// versionAnswer is what inspectVersion found out about a version that may run.
type versionAnswer struct {
	version int
	risky   bool         // it needs a review at all
	decided bool         // and a person is known to have approved it
	recipe  *DSL         // what it does, once it could be read
	cause   refusalCause // of an ErrVersionNotApproved
}

// inspectVersion is checkVersion that also tells what it found.
//
// The live version is the one that holds the live content under the authority
// the routine is published with: the same content can be kept once per
// authority, and an approval of one says nothing about the other. head_version
// names it too, except in routines from before a repeated content moved it
// there, and a routine older than its versions has live content that is none of
// them. A content without a number is one an ordinary run read, and those run
// only what is kept under the ordinary authority.
func inspectVersion(ctx context.Context, q sqlExecQuerier, c versionChoice) (got versionAnswer, err error) {
	var status, crew, definition string
	var approval int // 2 by a person, 1 live since before approvals, 0 none
	var kept bool
	got.cause = causeNoVersion
	err = q.QueryRowContext(ctx, `
SELECT COALESCE(p.status, 'active'), COALESCE(p.author_crew_id, ''), s.version, s.kept, s.definition,
       COALESCE((SELECT CASE WHEN a.decision <> ?1 THEN 2 WHEN s.hash = p.definition_hash AND s.authority = p.publication_authority_fingerprint THEN 1 END
                   FROM routine_version_approvals a
                  WHERE a.pipeline_id = p.id AND a.workspace_id = p.workspace_id AND a.version = s.version
                    AND a.definition_hash = s.hash AND a.author_crew_id = COALESCE(p.author_crew_id, '')), 0)
FROM pipelines p
JOIN (SELECT pipeline_id AS id, version, definition_json AS definition, definition_hash AS hash,
             authority_fingerprint AS authority, 1 AS kept FROM pipeline_versions WHERE pipeline_id = ?2
      UNION ALL
      SELECT id, head_version, definition_json, definition_hash, publication_authority_fingerprint, 0 FROM pipelines h
       WHERE id = ?2 AND NOT EXISTS (SELECT 1 FROM pipeline_versions v WHERE v.pipeline_id = h.id
             AND v.definition_hash = h.definition_hash AND v.authority_fingerprint = h.publication_authority_fingerprint)) s ON s.id = p.id
WHERE p.id = ?2 AND p.workspace_id = ?3 AND p.deleted_at IS NULL
  AND CASE WHEN ?4 IS NOT NULL THEN s.version = ?4 AND (?5 = '' OR s.hash = ?5)
           WHEN ?5 <> '' THEN s.hash = ?5 AND s.authority = ?6
           ELSE s.hash = p.definition_hash AND s.authority = p.publication_authority_fingerprint END
ORDER BY s.kept DESC LIMIT 1`,
		decisionBefore, c.id, c.workspace, c.version, c.hash, access.LegacyPublicationAuthorityFingerprint).Scan(&status, &crew, &got.version, &kept, &definition, &approval)
	if errors.Is(err, sql.ErrNoRows) {
		if c.version != nil {
			return got, ErrPinnedVersionNotFound
		}
		return got, ErrVersionNotApproved // Deleted, or its content is no version of it any more.
	}
	if err != nil {
		return got, fmt.Errorf("read routine version approval: %w", err)
	}
	if c.start && !routineStatusRunnable(status) {
		return got, fmt.Errorf("%w: status=%s", ErrRoutineNotActive, status)
	}
	if c.crew != nil && *c.crew != crew {
		return got, ErrRoutineChanged
	}
	stored, err := Parse([]byte(definition))
	if err != nil {
		return got, ErrVersionUnreadable
	}
	got.recipe = stored
	runs := c.effective
	if runs == nil {
		runs = stored
	}
	reasons, err := RiskReasons(ctx, q, c.workspace, crew, runs)
	if err != nil {
		return got, err
	}
	if len(reasons) == 0 {
		return got, nil
	}
	got.risky, got.decided = true, approval == 2
	if c.effective != nil {
		within, err := withinApproved(stored, runs)
		if err != nil {
			return got, err
		}
		if !within {
			got.cause = causeChangedStep
			return got, fmt.Errorf("%w: a changed step uses something the approved version does not", ErrVersionNotApproved)
		}
	}
	if approval == 0 {
		if kept {
			got.cause = causeNotApproved
		}
		return got, ErrVersionNotApproved
	}
	return got, nil
}

// withinApproved answers whether runs is the approved recipe with nothing but
// the words and the model of its agent steps changed, and names no credential
// the approved one does not.
func withinApproved(approved, runs *DSL) (bool, error) {
	shape := func(d *DSL) ([]byte, map[string]struct{}, error) {
		raw, err := json.Marshal(d)
		if err != nil {
			return nil, nil, fmt.Errorf("compare routine recipe: %w", err)
		}
		plain, err := Parse(raw)
		if err != nil {
			return nil, nil, ErrVersionUnreadable
		}
		secrets := map[string]struct{}{}
		walkAllSteps(plain, func(st *Step) {
			for key := range secretTypesInStep(*st) {
				secrets[NormalizeCredentialRef(key)] = struct{}{}
			}
		})
		for i := range plain.Steps {
			plain.Steps[i].Prompt, plain.Steps[i].ModelOverride, plain.Steps[i].Complexity = "", "", ""
		}
		raw, err = json.Marshal(plain)
		return raw, secrets, err
	}
	want, allowed, err := shape(approved)
	if err != nil {
		return false, err
	}
	got, used, err := shape(runs)
	if err != nil {
		return false, err
	}
	for key := range used {
		if _, ok := allowed[key]; !ok {
			return false, nil
		}
	}
	return bytes.Equal(want, got), nil
}

// admission is what the start of this run asks checkVersion.
func (in RunInput) admission(p *Pipeline, effective *DSL) versionChoice {
	c := versionChoice{workspace: p.WorkspaceID, id: p.ID, version: in.PinnedVersion, hash: p.DefinitionHash, effective: effective, crew: &p.AuthorCrewID, start: true}
	if in.resume && in.resumeDefinitionJSON != "" {
		c.hash = in.resumeDefinitionHash
	}
	return c
}

// checkVersion is checkVersion for this run of p. A refusal names p.
func (in RunInput) checkVersion(ctx context.Context, q sqlExecQuerier, p *Pipeline, effective *DSL) error {
	got, err := inspectVersion(ctx, q, in.admission(p, effective))
	if errors.Is(err, ErrVersionNotApproved) {
		return &VersionRefused{Slug: p.Slug, ID: p.ID, Version: got.version, cause: got.cause, err: err}
	}
	if err != nil && !isVersionAnswer(err) {
		return NewStartCheckFailed(err)
	}
	return err
}

// checkRunVersion is checkVersion for a run that is about to start or go on.
func (e *Executor) checkRunVersion(ctx context.Context, in RunInput, p *Pipeline, effective *DSL) error {
	if in.Mode != ModeRun || p == nil || e.store == nil || e.store.db == nil {
		return nil
	}
	// One moment for the routine, its approval and its crew's integrations. The
	// snapshot ends here: the run must not hold a connection.
	tx, err := e.store.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return NewStartCheckFailed(fmt.Errorf("read routine version approval: %w", err))
	}
	defer func() { _ = tx.Rollback() }()
	return in.checkVersion(ctx, tx, p, effective)
}

// checkTriggerVersion refuses to store a trigger pinned to a version that
// could not run.
func checkTriggerVersion(ctx context.Context, q sqlExecQuerier, workspace, id string, version *int) error {
	if version == nil {
		return nil
	}
	return checkVersion(ctx, q, versionChoice{workspace: workspace, id: id, version: version})
}

// CheckVersionApproved answers whether version of the routine may run.
func (s *Store) CheckVersionApproved(ctx context.Context, workspace, id string, version int) error {
	return checkTriggerVersion(ctx, s.db, workspace, id, &version)
}

// approveLiveTx keeps the decision that made the version that is live now live.
func (s *Store) approveLiveTx(ctx context.Context, tx *sql.Tx, id, userID, decision string) error {
	var workspace, hash string
	var version int
	// The live version as inspectVersion finds it.
	if err := tx.QueryRowContext(ctx, `SELECT p.workspace_id, COALESCE((SELECT v.version FROM pipeline_versions v
			WHERE v.pipeline_id = p.id AND v.definition_hash = p.definition_hash
			  AND v.authority_fingerprint = p.publication_authority_fingerprint), p.head_version),
			p.definition_hash
		FROM pipelines p WHERE p.id = ?`, id).Scan(&workspace, &version, &hash); err != nil {
		return fmt.Errorf("read routine to approve: %w", err)
	}
	return s.approveTx(ctx, tx, workspace, id, version, hash, userID, decision)
}

// approveTx also writes the decision to the audit log and to the signed journal,
// in the same transaction. Both are history; nothing reads them to decide.
func (s *Store) approveTx(ctx context.Context, tx *sql.Tx, workspace, id string, version int, hash, userID, decision string) error {
	if userID == "" {
		return errors.New("approve routine version: no person")
	}
	now := tsformat.Format(time.Now())
	if _, err := tx.ExecContext(ctx, `
INSERT INTO routine_version_approvals (pipeline_id, workspace_id, version, definition_hash, author_crew_id, decision, approved_by, approved_at)
SELECT id, workspace_id, ?, ?, COALESCE(author_crew_id, ''), ?, ?, ? FROM pipelines WHERE id = ?
ON CONFLICT (pipeline_id, version, definition_hash, author_crew_id)
DO UPDATE SET decision = excluded.decision, approved_by = excluded.approved_by, approved_at = excluded.approved_at`,
		version, hash, decision, userID, now, id); err != nil {
		return fmt.Errorf("approve routine version: %w", err)
	}
	facts := map[string]any{"version": version, "definition_hash": hash, "decision": decision}
	metadata, err := json.Marshal(facts)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO audit_logs (id, workspace_id, user_id, action, entity_type, entity_id, metadata, created_at)
		VALUES (?, ?, (SELECT id FROM users WHERE id = ?), 'routine.version_approved', 'PIPELINE', ?, ?, ?)`,
		"rva_"+generateVersionID(), workspace, userID, id, string(metadata), now); err != nil {
		return fmt.Errorf("record routine version approval: %w", err)
	}
	entry := journal.Entry{
		WorkspaceID: workspace, Type: journal.EntryAuditEntityUpdated, Severity: journal.SeverityNotice,
		ActorType: journal.ActorUser, ActorID: userID, Summary: "Routine version approved",
		Payload: map[string]any{"action": "routine.version_approved", "entity_type": "PIPELINE", "entity_id": id, "metadata": facts},
	}
	// The notification for open pages is dropped: they learn of the change from
	// the save or the approval itself.
	if s.auditJournal != nil {
		_, err = s.auditJournal.AppendTx(ctx, tx, entry)
	} else {
		_, err = journal.AppendTx(ctx, tx, entry)
	}
	if err != nil {
		return fmt.Errorf("record routine version approval: %w", err)
	}
	return nil
}

// approveSavedTx keeps the decision of a person whose save went live. An
// agent's save decides nothing.
func (s *Store) approveSavedTx(ctx context.Context, tx *sql.Tx, in SaveInput, id, status string) error {
	userID := in.ApprovedBy
	if userID == "" && in.Author.Via != AuthoredViaAgent {
		userID = in.Author.UserID
	}
	if userID == "" || status != "active" {
		return nil
	}
	return s.approveLiveTx(ctx, tx, id, userID, decisionPublished)
}

func dropApprovalsTx(ctx context.Context, tx *sql.Tx, id string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM routine_version_approvals WHERE pipeline_id = ?`, id); err != nil {
		return fmt.Errorf("drop routine version approvals: %w", err)
	}
	return nil
}

// ApproveVersion records userID's approval of one stored version whose reviewed
// content has the given hash, for the crew the routine was reviewed in. A
// routine that has moved to another crew since is ErrRoutineChanged. It changes
// nothing about the routine.
func (s *Store) ApproveVersion(ctx context.Context, workspace, id string, version int, hash, crew, userID string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("pipeline: begin approve version: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var stored, storedCrew string
	err = tx.QueryRowContext(ctx, `SELECT v.definition_hash, COALESCE(p.author_crew_id, '') FROM pipeline_versions v JOIN pipelines p ON p.id = v.pipeline_id
		 WHERE p.id = ? AND p.workspace_id = ? AND p.deleted_at IS NULL AND v.version = ?`, id, workspace, version).Scan(&stored, &storedCrew)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("pipeline: load version to approve: %w", err)
	}
	if !strings.EqualFold(stored, hash) || storedCrew != crew {
		return ErrRoutineChanged
	}
	if err := s.approveTx(ctx, tx, workspace, id, version, stored, userID, decisionVersion); err != nil {
		return err
	}
	return tx.Commit()
}

// ApprovalGap is a routine version an administrator should look at: an enabled
// trigger names it and it will be refused, or it is live and no person is
// known to have approved it.
type ApprovalGap struct {
	Workspace, Routine, Kind, Name, Reason string
	Version                                int
}

// ApprovalGaps lists them in every workspace. It changes nothing.
func ApprovalGaps(ctx context.Context, db *sql.DB) ([]ApprovalGap, error) {
	rows, err := db.QueryContext(ctx, `
SELECT w.slug, p.slug, t.kind, t.name, COALESCE(t.version, p.head_version), p.workspace_id, p.id
FROM (SELECT 'schedule' AS kind, name, workspace_id, target_pipeline_id AS routine, target_pipeline_version AS version FROM pipeline_schedules
       WHERE enabled = 1 AND deleted_at IS NULL AND target_pipeline_version IS NOT NULL
      UNION ALL
      SELECT 'webhook', name, workspace_id, target_pipeline_id, target_pipeline_version FROM pipeline_webhooks
       WHERE enabled = 1 AND deleted_at IS NULL AND target_pipeline_version IS NOT NULL
      UNION ALL
      SELECT 'live', '', workspace_id, id, NULL FROM pipelines WHERE COALESCE(status, 'active') = 'active') t
JOIN pipelines p ON p.id = t.routine AND p.workspace_id = t.workspace_id AND p.deleted_at IS NULL
JOIN workspaces w ON w.id = p.workspace_id AND w.deleted_at IS NULL
ORDER BY w.slug, p.slug, t.kind, t.name`)
	if err != nil {
		return nil, fmt.Errorf("read routines to check: %w", err)
	}
	defer rows.Close()
	type candidate struct {
		ApprovalGap
		workspaceID, id string
	}
	var found []candidate
	for rows.Next() {
		var c candidate
		if err := rows.Scan(&c.Workspace, &c.Routine, &c.Kind, &c.Name, &c.Version, &c.workspaceID, &c.id); err != nil {
			return nil, err
		}
		found = append(found, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	_ = rows.Close()
	var out []ApprovalGap
	for _, c := range found {
		choice := versionChoice{workspace: c.workspaceID, id: c.id}
		if c.Kind != "live" {
			choice.version = &c.Version
		}
		got, err := inspectVersion(ctx, db, choice)
		if got.version > 0 {
			c.Version = got.version
		}
		switch {
		case err == nil && c.Kind == "live" && got.risky && !got.decided:
			c.Reason = "live since before approvals, nobody is known to have approved it"
		case err == nil:
			continue
		case errors.Is(err, ErrVersionNotApproved):
			c.Reason = "needs approval"
		case errors.Is(err, ErrVersionUnreadable):
			c.Reason = "cannot be read"
		case errors.Is(err, ErrPinnedVersionNotFound):
			c.Reason = "version is gone"
		default:
			return nil, err
		}
		out = append(out, c.ApprovalGap)
	}
	return out, nil
}
