package pipeline

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/crewship-ai/crewship/internal/runauthority"
)

// bindSaveOrigin freezes active host provenance in the recipe transaction.
// Public edits without a fresh chat source preserve the current binding.
func bindSaveOrigin(ctx context.Context, tx *sql.Tx, in *SaveInput, pipelineID string) error {
	if in.SourceRunID != "" {
		o, err := runauthority.CaptureOrigin(ctx, tx, in.SourceRunID, in.SourceAgentID, in.WorkspaceID)
		if err != nil {
			return err
		}
		in.ChatOriginID = o.ID
	}
	var bound string
	if pipelineID != "" {
		err := tx.QueryRowContext(ctx, `SELECT COALESCE(chat_origin_id,'') FROM pipelines WHERE id=?`, pipelineID).Scan(&bound)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if in.ChatOriginID == "" {
			in.ChatOriginID = bound
			if savedByPerson(in) {
				if in.ChatOriginID, err = runauthority.DropPageQuestions(ctx, tx, bound, in.WorkspaceID); err != nil {
					return err
				}
			}
		}
	}
	if in.SourceRunID == "" && in.Publication != nil {
		var origin string
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(chat_origin_id,'') FROM pipeline_drafts WHERE id=? AND workspace_id=? AND revision=?`, in.Publication.ID, in.WorkspaceID, in.Publication.Revision).Scan(&origin); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrDraftConflict
			}
			return err
		}
		if origin != "" {
			in.ChatOriginID = origin
			if _, err := runauthority.ValidateOriginReceipt(ctx, tx, origin, in.WorkspaceID); err != nil {
				return err
			}
		}
	}
	if pipelineID != "" {
		if _, err := tx.ExecContext(ctx, `UPDATE pipelines SET chat_origin_id=? WHERE id=?`, nullableStr(in.ChatOriginID), pipelineID); err != nil {
			return err
		}
		return releaseSchedules(ctx, tx, in, pipelineID, bound)
	}
	return nil
}

// savedByPerson: a person saves the routine, not an agent whose run is unknown.
func savedByPerson(in *SaveInput) bool {
	return in.SourceRunID == "" && (in.Author.Via == AuthoredViaUser || in.Author.Via == AuthoredViaImported)
}

// releaseSchedules lets the schedules saved together with a routine from a
// question about a page follow it when the routine is saved again outside that
// question.
func releaseSchedules(ctx context.Context, tx *sql.Tx, in *SaveInput, pipelineID, bound string) error {
	if bound == "" {
		return nil
	}
	// Still a question: the same one, or the routine was saved from another.
	if kept, err := runauthority.DropPageQuestions(ctx, tx, in.ChatOriginID, in.WorkspaceID); err != nil || kept != in.ChatOriginID {
		return err
	}
	return releaseSchedulesOf(ctx, tx, in.WorkspaceID, pipelineID, bound)
}

// releaseSchedulesOf takes the routine's schedules out of the questions the
// routine itself was saved from: bound and those of its versions. What the
// version they run was saved from is added when they run. A schedule pinned to
// a version stays with it, and one made from another question stays with that.
func releaseSchedulesOf(ctx context.Context, tx *sql.Tx, workspace, pipelineID, bound string) error {
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT chat_origin_id FROM pipeline_schedules WHERE target_pipeline_id=?1 AND target_pipeline_version IS NULL
 AND (chat_origin_id=?2 OR chat_origin_id IN (SELECT chat_origin_id FROM pipeline_versions WHERE pipeline_id=?1))`, pipelineID, bound)
	if err != nil {
		return err
	}
	var origins []string
	for rows.Next() {
		var origin string
		if err := rows.Scan(&origin); err != nil {
			_ = rows.Close()
			return err
		}
		origins = append(origins, origin)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, origin := range origins {
		released, err := runauthority.DropPageQuestions(ctx, tx, origin, workspace)
		if err != nil {
			return err
		}
		if released == origin {
			continue
		}
		if _, err := tx.ExecContext(ctx, `UPDATE pipeline_schedules SET chat_origin_id=? WHERE target_pipeline_id=? AND chat_origin_id=? AND target_pipeline_version IS NULL`, released, pipelineID, origin); err != nil {
			return err
		}
	}
	return nil
}

// scheduleOrigin is the origin of a schedule that is saved again. A person who
// sets what it runs takes it out of a question about a page. Turning it on or
// off and an agent's edit do not.
func scheduleOrigin(ctx context.Context, x runauthority.OriginWriter, in SaveScheduleInput, stored string) (string, error) {
	if in.CreatorKind == ScheduleCreatorHuman && !in.KeepCreator {
		if in.ChatOriginID != "" {
			return in.ChatOriginID, nil
		}
		return runauthority.DropPageQuestions(ctx, x, stored, in.WorkspaceID)
	}
	if in.ChatOriginID == "" {
		return stored, nil
	}
	return runauthority.KeepPageQuestions(ctx, x, in.ChatOriginID, in.WorkspaceID, stored)
}

// releaseVersion: the same content was saved again with origin next. A version
// from a question about a page leaves it when next is not one; a version that is
// from none never becomes one.
func releaseVersion(ctx context.Context, tx *sql.Tx, workspace, pipelineID string, version int, next string) error {
	var stored string
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(chat_origin_id,'') FROM pipeline_versions WHERE pipeline_id=? AND version=?`, pipelineID, version).Scan(&stored); err != nil {
		return err
	}
	if stored == "" || stored == next {
		return nil
	}
	released, err := runauthority.DropPageQuestions(ctx, tx, stored, workspace)
	if err != nil || released == stored {
		return err
	}
	if kept, err := runauthority.DropPageQuestions(ctx, tx, next, workspace); err != nil || kept != next {
		return err
	}
	if next == "" {
		next = released
	}
	_, err = tx.ExecContext(ctx, `UPDATE pipeline_versions SET chat_origin_id=? WHERE pipeline_id=? AND version=?`, next, pipelineID, version)
	return err
}

// rollbackOrigin is the binding of a routine whose head goes back to a version
// saved with origin target. Its rights stay. Whether it came from a question
// about a page is up to that version.
func rollbackOrigin(ctx context.Context, tx *sql.Tx, pipelineID, target string) error {
	var workspace, bound string
	if err := tx.QueryRowContext(ctx, `SELECT workspace_id,COALESCE(chat_origin_id,'') FROM pipelines WHERE id=?`, pipelineID).Scan(&workspace, &bound); err != nil {
		return err
	}
	if bound == "" || bound == target {
		return nil
	}
	if err := releaseSchedulesOf(ctx, tx, workspace, pipelineID, bound); err != nil {
		return err
	}
	next, err := runauthority.DropPageQuestions(ctx, tx, bound, workspace)
	if err != nil {
		return err
	}
	if next, err = runauthority.KeepPageQuestions(ctx, tx, next, workspace, target); err != nil || next == bound {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE pipelines SET chat_origin_id=? WHERE id=?`, next, pipelineID)
	return err
}

// recipeOrigin is the origin the recipe p was saved with. A head edited since p
// was loaded is another recipe; p's own is then in the version with its content.
func (e *Executor) recipeOrigin(ctx context.Context, in *RunInput, p *Pipeline) (origin string, err error) {
	if in.PinnedVersion != nil {
		err = e.store.db.QueryRowContext(ctx, `SELECT COALESCE(chat_origin_id,'') FROM pipeline_versions WHERE pipeline_id=? AND version=?`, p.ID, *in.PinnedVersion).Scan(&origin)
	} else {
		err = e.store.db.QueryRowContext(ctx, `SELECT COALESCE(CASE WHEN definition_hash=?1 THEN chat_origin_id ELSE
 (SELECT v.chat_origin_id FROM pipeline_versions v WHERE v.pipeline_id=pipelines.id AND v.definition_hash=?1 AND v.authority_fingerprint='legacy-trusted:v1') END,'') FROM pipelines WHERE id=?2`, p.DefinitionHash, p.ID).Scan(&origin)
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("routine origin: %w", err)
	}
	return origin, nil
}

// bindRunOrigin gives a run without an origin the one of its recipe. A run that
// has one keeps it, with its rights, and also carries the question about a page
// that the recipe came from. A resumed run keeps what it started with.
func (e *Executor) bindRunOrigin(ctx context.Context, in *RunInput, p *Pipeline) error {
	recipe := ""
	if !in.resume {
		var err error
		if recipe, err = e.recipeOrigin(ctx, in, p); err != nil {
			return err
		}
	}
	if in.ChatOriginID == "" {
		in.ChatOriginID = recipe
	}
	if in.ChatOriginID == "" {
		return nil
	}
	if _, err := runauthority.ValidateOriginReceipt(ctx, e.store.db, in.ChatOriginID, in.WorkspaceID); err != nil {
		return err
	}
	if in.Mode == ModeDryRun {
		return nil
	}
	origin, err := runauthority.KeepPageQuestions(ctx, e.store.db, in.ChatOriginID, in.WorkspaceID, recipe)
	if err != nil {
		return fmt.Errorf("routine origin: %w", err)
	}
	in.ChatOriginID = origin
	return nil
}
