package pipeline

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/crewship-ai/crewship/internal/runauthority"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

var ErrDraftConflict = errors.New("routine draft changed or its published recipe changed; reload and review before publishing")

// ScheduleDraftConflict identifies the preset that prevents publication, so
// clients can open that schedule without parsing an error message.
type ScheduleDraftConflict struct {
	ScheduleID string `json:"schedule_id"`
	Name       string `json:"name"`
	Reason     string `json:"reason"`
}

func (e *ScheduleDraftConflict) Error() string {
	return fmt.Sprintf("publication blocked by schedule %s: %s", e.Name, e.Reason)
}
func (e *ScheduleDraftConflict) Unwrap() error { return ErrDraftConflict }

type Draft struct {
	ChatOriginID   string          `json:"-"`
	SourceRunID    string          `json:"-"`
	SourceAgentID  string          `json:"-"`
	ID             string          `json:"id"`
	WorkspaceID    string          `json:"workspace_id"`
	Slug           string          `json:"slug"`
	Revision       int             `json:"revision"`
	BasePipelineID string          `json:"base_pipeline_id"`
	BaseRevision   int             `json:"base_revision"`
	Document       json.RawMessage `json:"document"`
	UpdatedBy      string          `json:"updated_by"`
	CreatedAt      string          `json:"created_at"`
	UpdatedAt      string          `json:"updated_at"`
	// TestResult is the latest Test run of exactly this definition, set on
	// read (never stored with the draft); absent when it was not tested.
	TestResult *TestResult `json:"test_result,omitempty"`
	// Warning says why publishing this draft would be refused, set on read and
	// on save (never stored). It does not stop the draft from being saved.
	Warning string `json:"warning,omitempty"`
}

// DraftPublication is internal to the validated publication path. The document
// must be exactly the one the handler validated, not a newer edit of the draft.
type DraftPublication struct {
	ApproveRisk bool
	ID          string
	Revision    int
	Document    string
}

func scanDraft(row interface{ Scan(...any) error }) (*Draft, error) {
	var d Draft
	var document string
	err := row.Scan(&d.ID, &d.WorkspaceID, &d.Slug, &d.Revision, &d.BasePipelineID, &d.BaseRevision, &document, &d.UpdatedBy, &d.CreatedAt, &d.UpdatedAt, &d.ChatOriginID)
	d.Document = json.RawMessage(document)
	return &d, err
}

const draftColumns = `id, workspace_id, slug, revision, base_pipeline_id, base_revision, document_json, updated_by, created_at, updated_at, COALESCE(chat_origin_id,'')`

type draftRowReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// A missing draft returns a revision-zero baseline from a single published-row
// read. Clients edit this document, then create the draft with that exact base.
func (s *Store) GetDraft(ctx context.Context, ws, slug string) (*Draft, error) {
	return s.getDraft(ctx, s.db, ws, slug)
}

// GetDraftIn reads the collaborative draft and its published baseline in the
// caller's snapshot. The caller owns authorization and transaction lifetime.
func (s *Store) GetDraftIn(ctx context.Context, tx *sql.Tx, ws, slug string) (*Draft, error) {
	if tx == nil {
		return nil, errors.New("draft transaction required")
	}
	return s.getDraft(ctx, tx, ws, slug)
}

func (s *Store) getDraft(ctx context.Context, q draftRowReader, ws, slug string) (*Draft, error) {
	d, err := scanDraft(q.QueryRowContext(ctx, `SELECT `+draftColumns+` FROM pipeline_drafts WHERE workspace_id=? AND slug=?`, ws, slug))
	if !errors.Is(err, sql.ErrNoRows) {
		return d, err
	}
	d = &Draft{WorkspaceID: ws, Slug: slug}
	var definition, name, description, crew, agent string
	err = q.QueryRowContext(ctx, `SELECT id, publication_revision, definition_json, name, COALESCE(description,''), COALESCE(author_crew_id,''), COALESCE(author_agent_id,'') FROM pipelines WHERE workspace_id=? AND slug=? AND deleted_at IS NULL`, ws, slug).Scan(&d.BasePipelineID, &d.BaseRevision, &definition, &name, &description, &crew, &agent)
	if errors.Is(err, sql.ErrNoRows) {
		d.Document = json.RawMessage(`{}`)
		return d, nil
	}
	if err != nil {
		return nil, err
	}
	d.Document, err = json.Marshal(map[string]any{"slug": slug, "name": name, "description": description, "definition": json.RawMessage(definition), "author_crew_id": crew, "author_agent_id": agent})
	return d, err
}

func (s *Store) SaveDraft(ctx context.Context, d Draft) (*Draft, error) {
	if d.WorkspaceID == "" || d.Slug == "" || d.UpdatedBy == "" || !json.Valid(d.Document) || d.Revision < 0 {
		return nil, errors.New("invalid draft")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	saved, err := s.SaveDraftIn(ctx, tx, d)
	if err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return saved, nil
}

// SaveDraftIn keeps the existing revision/base/origin checks and leaves commit
// to the caller, so live resource authority and audit can share the write.
func (s *Store) SaveDraftIn(ctx context.Context, tx *sql.Tx, d Draft) (*Draft, error) {
	if d.WorkspaceID == "" || d.Slug == "" || d.UpdatedBy == "" || !json.Valid(d.Document) || d.Revision < 0 {
		return nil, errors.New("invalid draft")
	}
	if tx == nil {
		return nil, errors.New("draft transaction required")
	}

	if d.SourceRunID != "" {
		o, e := runauthority.CaptureOrigin(ctx, tx, d.SourceRunID, d.SourceAgentID, d.WorkspaceID)
		if e != nil {
			return nil, e
		}
		d.ChatOriginID = o.ID
	}
	if err := bindDraftOrigin(ctx, tx, &d); err != nil {
		return nil, err
	}
	now := tsformat.Format(s.now().UTC())
	var saved *Draft
	var err error
	if d.ID == "" && d.Revision == 0 {
		d.ID = generatePipelineID()
		saved, err = scanDraft(tx.QueryRowContext(ctx, `INSERT INTO pipeline_drafts (id,workspace_id,slug,revision,base_pipeline_id,base_revision,document_json,updated_by,created_at,updated_at,chat_origin_id) SELECT ?,?,?,1,?,?,?,?,?,?,? WHERE COALESCE((SELECT id FROM pipelines WHERE workspace_id=? AND slug=? AND deleted_at IS NULL),'')=? AND COALESCE((SELECT publication_revision FROM pipelines WHERE workspace_id=? AND slug=? AND deleted_at IS NULL),0)=? ON CONFLICT(workspace_id,slug) DO NOTHING RETURNING `+draftColumns, d.ID, d.WorkspaceID, d.Slug, d.BasePipelineID, d.BaseRevision, string(d.Document), d.UpdatedBy, now, now, nullableStr(d.ChatOriginID), d.WorkspaceID, d.Slug, d.BasePipelineID, d.WorkspaceID, d.Slug, d.BaseRevision))
	} else {
		// Only unpublished drafts can move to an unused slug. Preserve the ID,
		// revision CAS and base metadata so renaming cannot orphan an old draft
		// or turn an edit of a published recipe into a new recipe.
		saved, err = scanDraft(tx.QueryRowContext(ctx, `UPDATE pipeline_drafts
          SET slug=?,document_json=?,revision=revision+1,updated_by=?,updated_at=?,chat_origin_id=COALESCE(?,chat_origin_id)
          WHERE id=? AND workspace_id=? AND revision=?
          AND (slug=? OR (base_pipeline_id='' AND NOT EXISTS (
            SELECT 1 FROM pipelines WHERE workspace_id=? AND slug=? AND deleted_at IS NULL)))
          AND NOT EXISTS (SELECT 1 FROM pipeline_drafts other WHERE other.workspace_id=? AND other.slug=? AND other.id<>?)
          RETURNING `+draftColumns, d.Slug, string(d.Document), d.UpdatedBy, now, nullableStr(d.ChatOriginID), d.ID, d.WorkspaceID, d.Revision, d.Slug, d.WorkspaceID, d.Slug, d.WorkspaceID, d.Slug, d.ID))
	}
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrDraftConflict
	}
	// RETURNING reads the exact written revision and immutable base metadata,
	// never a subsequent edit or caller-supplied replacement of that base.
	if err != nil {
		return nil, err
	}
	return saved, nil
}

// bindDraftOrigin is the origin a draft is saved with. One without its own keeps
// what it is edited from: the stored draft, or the routine a new draft is for. A
// person who saves it takes it out of a question about a page. An agent in a
// question adds that question to the one it is from.
func bindDraftOrigin(ctx context.Context, tx *sql.Tx, d *Draft) error {
	query, args := `SELECT COALESCE(chat_origin_id,'') FROM pipelines WHERE workspace_id=? AND slug=? AND deleted_at IS NULL`, []any{d.WorkspaceID, d.Slug}
	if d.ID != "" {
		query, args = `SELECT COALESCE(chat_origin_id,'') FROM pipeline_drafts WHERE id=? AND workspace_id=?`, []any{d.ID, d.WorkspaceID}
	}
	var stored string
	err := tx.QueryRowContext(ctx, query, args...).Scan(&stored)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if d.ChatOriginID == "" {
		d.ChatOriginID = stored
	}
	if d.SourceRunID == "" && d.SourceAgentID == "" && !draftSavedByAgent(d.UpdatedBy) {
		d.ChatOriginID, err = runauthority.DropPageQuestions(ctx, tx, d.ChatOriginID, d.WorkspaceID)
		return err
	}
	asked, err := runauthority.IsPageQuestion(ctx, tx, d.ChatOriginID, d.WorkspaceID)
	if err != nil || !asked {
		return err
	}
	d.ChatOriginID, err = runauthority.KeepPageQuestions(ctx, tx, d.ChatOriginID, d.WorkspaceID, stored)
	return err
}

func draftSavedByAgent(updatedBy string) bool {
	return strings.HasPrefix(updatedBy, "crew:") || strings.HasPrefix(updatedBy, "agent:")
}

func (s *Store) DeleteDraft(ctx context.Context, ws, slug, id string, revision int) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM pipeline_drafts WHERE workspace_id=? AND slug=? AND id=? AND revision=?`, ws, slug, id, revision)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrDraftConflict
	}
	return nil
}

// Deleting the draft first takes SQLite's write lock. Every following check,
// recipe/version/trigger write and this deletion either commits together or
// rolls back together. A second editor/publisher therefore cannot race validation.
func (s *Store) consumeDraftTx(ctx context.Context, tx *sql.Tx, in SaveInput) error {
	if in.Publication == nil {
		return nil
	}
	p := in.Publication
	d, err := scanDraft(tx.QueryRowContext(ctx, `DELETE FROM pipeline_drafts WHERE id=? AND workspace_id=? AND slug=? AND revision=? AND document_json=? RETURNING `+draftColumns, p.ID, in.WorkspaceID, in.Slug, p.Revision, p.Document))
	if errors.Is(err, sql.ErrNoRows) {
		return ErrDraftConflict
	}
	if err != nil {
		return fmt.Errorf("draft publication: consume reviewed draft: %w", err)
	}
	var id string
	var revision int
	err = tx.QueryRowContext(ctx, `SELECT id,publication_revision FROM pipelines WHERE workspace_id=? AND slug=? AND deleted_at IS NULL`, in.WorkspaceID, in.Slug).Scan(&id, &revision)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("draft publication: read published base: %w", err)
	}
	if id != d.BasePipelineID || revision != d.BaseRevision {
		return ErrDraftConflict
	}
	return nil
}

// checkSchedulePresetsTx refuses a definition an existing plan's stored
// preset can no longer satisfy, and it runs on EVERY door that changes an
// active recipe — Edit → Publish, `crewship routine save`, the agent/internal
// save, an import, a manifest apply. It used to live inside
// consumeDraftTx's publication branch, which meant a direct save walked past
// it and left a plan pointing at a recipe its preset no longer fits: the
// silent broken plan PRD §9 rules out (#2495).
//
// It runs inside the caller's transaction, after the draft consumption has
// taken SQLite's write lock, so a refusal rolls back the recipe row, the
// version row and the trigger together — the caller is left with the
// original recipe and the original plan, not half of each.
//
// What it deliberately does not gate, because none of it is a plan that
// breaks today:
//
//   - a DISABLED plan — it is not firing;
//   - a PINNED plan (target_pipeline_version set) — it keeps running the
//     version it names, whatever HEAD becomes;
//   - an input with no form contract (hasInputForm) — execution does not
//     validate those either, and the gate must match execution rather than
//     invent a stricter rule for plans;
//   - a save whose definition is unchanged — a rename, a description edit
//     or a status flip must not start failing because some plan's preset was
//     already imperfect before this gate existed.
//
// The returned *ScheduleDraftConflict names the schedule and the reason so a
// caller can open that plan and repair the preset; it unwraps to
// ErrDraftConflict, which is what the HTTP layer already maps to 409.
func (s *Store) checkSchedulePresetsTx(ctx context.Context, tx *sql.Tx, pipelineID, definitionJSON string) error {
	if pipelineID == "" {
		return nil
	}
	dsl, err := Parse([]byte(definitionJSON))
	if err != nil {
		return fmt.Errorf("schedule preset gate: parse definition: %w", err)
	}
	rows, err := tx.QueryContext(ctx, `SELECT id,name,inputs_json FROM pipeline_schedules WHERE target_pipeline_id=? AND target_pipeline_version IS NULL AND enabled=1 AND deleted_at IS NULL
UNION ALL SELECT id,name,wake_inputs_json FROM pipeline_schedules
WHERE wake_pipeline_id=? AND enabled=1 AND deleted_at IS NULL ORDER BY id`, pipelineID, pipelineID)
	if err != nil {
		return fmt.Errorf("schedule preset gate: read enabled schedules: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var schedule, name, raw string
		if err := rows.Scan(&schedule, &name, &raw); err != nil {
			return fmt.Errorf("schedule preset gate: read schedule preset: %w", err)
		}
		var supplied map[string]any
		if err := json.Unmarshal([]byte(raw), &supplied); err != nil {
			return &ScheduleDraftConflict{schedule, name, "Stored inputs are unreadable"}
		}
		values := mergeInputs(supplied, dsl)
		for _, spec := range dsl.Inputs {
			// Legacy inputs have no form contract; match execution's validation.
			if !hasInputForm(spec) {
				continue
			}
			value, exists := values[spec.Name]
			if !exists || value == nil {
				if spec.Required {
					return &ScheduleDraftConflict{schedule, name, fmt.Sprintf("Input %s is required by the new recipe", spec.Name)}
				}
				continue
			}
			if err := validateFormValue(spec, value); err != nil {
				return &ScheduleDraftConflict{schedule, name, err.Error()}
			}
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("schedule preset gate: iterate schedules: %w", err)
	}
	return nil
}
