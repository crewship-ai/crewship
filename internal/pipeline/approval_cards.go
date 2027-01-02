package pipeline

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/crewship-ai/crewship/internal/inbox"
	"github.com/crewship-ai/crewship/internal/notify"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

// Inbox cards about routine versions that wait for an approval. They are
// notices, because neither a retry nor "run now" helps before the approval.
const (
	approvalCardPrefix   = "routine_approval:"
	approvalCardSchedule = approvalCardPrefix + "schedule:"
	approvalCardSubkind  = "routine_approval"
	// approvalCardClosed marks a card the server closed because nothing it
	// named was refused any more.
	approvalCardClosed = "nothing_left_to_approve"
)

// about names the refusal: the card says something else once one part changes.
func (r *VersionRefused) about() string {
	return fmt.Sprintf("%s:%d:%s", r.ID, r.Version, r.cause)
}

// why is the refusal in words, fix is what helps against it. Neither offers an
// approval where approving would change nothing.
func (r *VersionRefused) why() string {
	switch r.cause {
	case causeChangedStep:
		return fmt.Sprintf("a step override makes `%s` use something version %d was not approved for", r.Slug, r.Version)
	case causeNoVersion:
		return fmt.Sprintf("the content of `%s` is not one of its stored versions, so there is none to approve", r.Slug)
	}
	return fmt.Sprintf("version %d of `%s` needs approval", r.Version, r.Slug)
}

func (r *VersionRefused) fix() string {
	switch r.cause {
	case causeChangedStep:
		return fmt.Sprintf("find it with `crewship routine step-override list %s` and clear it, or save the change as a new version of the routine", r.Slug)
	case causeNoVersion:
		return "save the routine again"
	}
	return fmt.Sprintf("`crewship routine approve %s --version %d`", r.Slug, r.Version)
}

const whoApproves = "A MANAGER in the routine's crew, an ADMIN or an OWNER can do this."

// alertRefused says that a schedule met a refused version. runID is set when
// the schedule's own routine ran and a routine it calls was refused.
func (s *PipelineScheduler) alertRefused(ctx context.Context, sched *Schedule, p *Pipeline, runID string, refused *VersionRefused) {
	title := "Schedule did not start: " + p.Slug
	body := fmt.Sprintf("Schedule **%s** did not start `%s`: %s.", sched.Name, p.Slug, refused.why())
	if runID != "" {
		title = "Scheduled run stopped where it calls " + refused.Slug
		body = fmt.Sprintf("Schedule **%s** ran `%s` and the run failed where it calls `%s`: %s. Steps before that call may already have done their work.",
			sched.Name, p.Slug, refused.Slug, refused.why())
	}
	body += fmt.Sprintf("\n\nTo fix it: %s. %s\n\nThe schedule stays on. This occurrence is not repeated: after the fix it runs again at its next time.",
		refused.fix(), whoApproves)
	if err := raiseApprovalCard(ctx, s.store.db, s.logger, inbox.Item{
		WorkspaceID: sched.WorkspaceID, SourceID: approvalCardSchedule + sched.ID, TargetRole: "MANAGER",
		Title: title, BodyMD: body, SenderName: sched.Name,
		Payload: map[string]any{
			"schedule_id": sched.ID, "pipeline_id": p.ID, "run_id": runID, "cause": string(refused.cause),
			"refused_pipeline_id": refused.ID, "refused_slug": refused.Slug, "refused_version": refused.Version,
		},
	}, refused.about()); err != nil {
		s.logger.Warn("pipeline scheduler: inbox card for a refused version", "error", err, "schedule", sched.ID)
	}
}

// raiseApprovalCard writes the card unless it already says the same. about is
// what it says: a card a person closed stays closed until that changes.
func raiseApprovalCard(ctx context.Context, db *sql.DB, logger *slog.Logger, in inbox.Item, about string) error {
	in.Kind, in.Category, in.SenderType, in.Priority = inbox.KindEscalation, notify.CategoryRoutinesMissed, "pipeline", "high"
	in.Payload["subkind"], in.Payload["about"] = approvalCardSubkind, about
	// Another one at every refusal, so a pass can tell the row it read from the
	// same words written since. A time could repeat.
	revision := uuid.NewString()
	in.Payload["revision"] = revision
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var said, closed string
	err = tx.QueryRowContext(ctx, `SELECT COALESCE(json_extract(payload_json, '$.about'), ''), CASE WHEN state = 'resolved' THEN COALESCE(resolved_action, '') ELSE '' END
		FROM inbox_items WHERE workspace_id = ? AND kind = ? AND source_id = ?`, in.WorkspaceID, in.Kind, in.SourceID).Scan(&said, &closed)
	if err == nil && said == about && closed != approvalCardClosed {
		if in.SourceID == approvalCardAll {
			return nil // Only the pass itself writes this one.
		}
		// Refused again. A pass that has already read this card must not close
		// it for what it found before.
		if _, err := tx.ExecContext(ctx, `UPDATE inbox_items SET updated_at = ?, payload_json = json_set(payload_json, '$.revision', ?) WHERE workspace_id = ? AND kind = ? AND source_id = ? AND state != 'resolved'`,
			tsformat.Format(time.Now()), revision, in.WorkspaceID, in.Kind, in.SourceID); err != nil {
			return err
		}
		return tx.Commit()
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err := inbox.UpsertTx(ctx, tx, logger, in); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	inbox.NotifyExternalChannels(ctx, in)
	return nil
}
