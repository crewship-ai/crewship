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
	// Whose content this is: a person's, or an agent's from a known message. An
	// agent whose run is unknown or has no person says nothing about it.
	known := in.ChatOriginID != "" || savedByPerson(in)
	person := savedByPerson(in)
	if in.SourceRunID == "" && in.Publication != nil {
		var origin, savedBy string
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(chat_origin_id,''),updated_by FROM pipeline_drafts WHERE id=? AND workspace_id=? AND revision=?`, in.Publication.ID, in.WorkspaceID, in.Publication.Revision).Scan(&origin, &savedBy); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrDraftConflict
			}
			return err
		}
		// Publishing a draft is not saving it: the content is its last editor's.
		if draftSavedByAgent(savedBy) {
			known, person = false, false
		}
		if origin != "" {
			in.ChatOriginID = origin
			if _, err := runauthority.ValidateOriginReceipt(ctx, tx, origin, in.WorkspaceID); err != nil {
				return err
			}
		}
	}
	var bound string
	if pipelineID != "" {
		err := tx.QueryRowContext(ctx, `SELECT COALESCE(chat_origin_id,'') FROM pipelines WHERE id=?`, pipelineID).Scan(&bound)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if in.ChatOriginID == "" {
			in.ChatOriginID = bound
			if person {
				if in.ChatOriginID, err = runauthority.DropPageQuestions(ctx, tx, bound, in.WorkspaceID); err != nil {
					return err
				}
			}
		}
	}
	asked, err := runauthority.IsPageQuestion(ctx, tx, in.ChatOriginID, in.WorkspaceID)
	if err != nil {
		return err
	}
	in.leavesQuestion = known && !asked
	if pipelineID == "" {
		return nil
	}
	if asked {
		// A question about another page adds to the one the routine is from.
		if in.ChatOriginID, err = runauthority.KeepPageQuestions(ctx, tx, in.ChatOriginID, in.WorkspaceID, bound); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE pipelines SET chat_origin_id=? WHERE id=?`, nullableStr(in.ChatOriginID), pipelineID); err != nil {
		return err
	}
	// A published draft with another origin was saved outside the question.
	if bound == "" || asked || (!in.leavesQuestion && in.ChatOriginID == bound) {
		return nil
	}
	return releaseSchedulesOf(ctx, tx, in.WorkspaceID, pipelineID, bound)
}

// savedByPerson: a person saves the routine, not an agent whose run is unknown.
func savedByPerson(in *SaveInput) bool {
	return in.SourceRunID == "" && (in.Author.Via == AuthoredViaUser || in.Author.Via == AuthoredViaImported)
}

// bindVersionOrigin: the save repeats the content of a version. When it takes the
// content out of a question about a page, the version leaves it too. Otherwise
// the routine is again from the question the version came from.
func bindVersionOrigin(ctx context.Context, tx *sql.Tx, in SaveInput, pipelineID string, version int) error {
	if in.leavesQuestion {
		return releaseVersion(ctx, tx, in.WorkspaceID, pipelineID, version, in.ChatOriginID)
	}
	var stored string
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(chat_origin_id,'') FROM pipeline_versions WHERE pipeline_id=? AND version=?`, pipelineID, version).Scan(&stored); err != nil {
		return err
	}
	if in.ChatOriginID == "" {
		// The routine has no binding, and only a person brings one back.
		asked, err := runauthority.IsPageQuestion(ctx, tx, stored, in.WorkspaceID)
		if err == nil && asked {
			err = ErrOriginBindingCleared
		}
		return err
	}
	origin, err := runauthority.KeepPageQuestions(ctx, tx, in.ChatOriginID, in.WorkspaceID, stored)
	if err != nil || origin == in.ChatOriginID {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE pipelines SET chat_origin_id=? WHERE id=?`, origin, pipelineID)
	return err
}

// ErrOriginBindingCleared refuses to save content from a question about a page
// into a routine whose binding an administrator cleared, or a schedule for such
// a version of it, when no person saves it.
var ErrOriginBindingCleared = errors.New("an administrator cleared this routine's binding, and this content was written while a question about a page was answered; nothing was saved. A person can save it themselves")

// pinMayBind: the schedule is to run a version saved with origin version, and has
// no origin of its own. After an administrator cleared the routine's binding,
// only a person makes a schedule for a version from a question about a page.
func pinMayBind(ctx context.Context, x runauthority.OriginWriter, in SaveScheduleInput, version string) error {
	if in.CreatorKind == ScheduleCreatorHuman && !in.KeepCreator {
		return nil
	}
	asked, err := runauthority.IsPageQuestion(ctx, x, version, in.WorkspaceID)
	if err != nil || !asked {
		return err
	}
	var bound string
	if err := x.QueryRowContext(ctx, `SELECT COALESCE(chat_origin_id,'') FROM pipelines WHERE id=?`, in.TargetPipelineID).Scan(&bound); err != nil {
		return fmt.Errorf("routine origin: %w", err)
	}
	if bound == "" {
		return ErrOriginBindingCleared
	}
	return nil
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
		if in.ChatOriginID == "" {
			return runauthority.DropPageQuestions(ctx, x, stored, in.WorkspaceID)
		}
		// A draft an agent wrote for a question can carry the schedule.
		if asked, err := runauthority.IsPageQuestion(ctx, x, in.ChatOriginID, in.WorkspaceID); err != nil || !asked {
			return in.ChatOriginID, err
		}
	}
	if in.ChatOriginID == "" {
		return stored, nil
	}
	return runauthority.KeepPageQuestions(ctx, x, in.ChatOriginID, in.WorkspaceID, stored)
}

// onceTriggerOrigin is the origin of the routine's one-time start id, which a new
// save replaces. The rule is the one of a schedule.
func onceTriggerOrigin(ctx context.Context, tx *sql.Tx, in SaveInput, trigger *TriggerInput, id string) (string, error) {
	var stored string
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(chat_origin_id,'') FROM pending_runs WHERE id=?`, id).Scan(&stored); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	return scheduleOrigin(ctx, tx, SaveScheduleInput{WorkspaceID: in.WorkspaceID, ChatOriginID: in.ChatOriginID, CreatorKind: trigger.CreatorKind}, stored)
}

// releaseVersion: the content of the version was saved again outside a question
// about a page, with origin next. A version from a question leaves it, and so do
// the schedules pinned to it that were saved from the same one.
func releaseVersion(ctx context.Context, tx *sql.Tx, workspace, pipelineID string, version int, next string) error {
	var stored string
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(chat_origin_id,'') FROM pipeline_versions WHERE pipeline_id=? AND version=?`, pipelineID, version).Scan(&stored); err != nil {
		return err
	}
	released, err := runauthority.DropPageQuestions(ctx, tx, stored, workspace)
	if err != nil || released == stored {
		return err
	}
	if next == "" {
		next = released
	}
	if _, err = tx.ExecContext(ctx, `UPDATE pipeline_versions SET chat_origin_id=? WHERE pipeline_id=? AND version=?`, next, pipelineID, version); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE pipeline_schedules SET chat_origin_id=? WHERE target_pipeline_id=? AND target_pipeline_version=? AND chat_origin_id=?`, released, pipelineID, version, stored)
	return err
}

// rollbackOrigin is the binding of a routine whose head goes back to a version
// saved with origin target. Its rights stay. Whether it came from a question
// about a page is up to that version. A routine without a binding takes the
// question's; restored is then that binding.
func rollbackOrigin(ctx context.Context, tx *sql.Tx, pipelineID, target string) (restored string, err error) {
	var workspace, bound string
	if err := tx.QueryRowContext(ctx, `SELECT workspace_id,COALESCE(chat_origin_id,'') FROM pipelines WHERE id=?`, pipelineID).Scan(&workspace, &bound); err != nil {
		return "", err
	}
	if bound == target {
		return "", nil
	}
	asked, err := runauthority.IsPageQuestion(ctx, tx, target, workspace)
	if err != nil {
		return "", err
	}
	next := target
	if bound == "" {
		if !asked {
			return "", nil
		}
		restored = target
	} else {
		// A version from another question does not take a schedule out of its own.
		if !asked {
			if err := releaseSchedulesOf(ctx, tx, workspace, pipelineID, bound); err != nil {
				return "", err
			}
		}
		if next, err = runauthority.DropPageQuestions(ctx, tx, bound, workspace); err != nil {
			return "", err
		}
		if next, err = runauthority.KeepPageQuestions(ctx, tx, next, workspace, target); err != nil || next == bound {
			return "", err
		}
	}
	_, err = tx.ExecContext(ctx, `UPDATE pipelines SET chat_origin_id=? WHERE id=?`, next, pipelineID)
	return restored, err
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
