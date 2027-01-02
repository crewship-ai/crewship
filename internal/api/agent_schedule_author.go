package api

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"time"

	"github.com/crewship-ai/crewship/internal/artifactrun"
	"github.com/crewship-ai/crewship/internal/pipeline"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

// Who vouches for a scheduled run's artifact access. A routine's schedule
// records its creator (#5339); the schedule set on an agent itself records who
// last saved it, in agents.schedule_set_by_user_id, schedule_set_by_member_id
// and schedule_set_at. Both are asked the same: still the same member, in good
// standing, with no access revocation since (pipeline.ScheduleAccess), and the
// schedule still runs what they saved: the same definition, or an agent set up
// the same way (pipeline.AgentSetup). A webhook's run asks the same standing of
// the person who issued the key it came with.

// agentScheduleAuthorColumns returns the three author columns for a request
// that changes an agent's schedule: the signed-in person and their current
// membership, or all NULL when an agent or an internal path makes the change.
// Nothing in the request body names an author.
func agentScheduleAuthorColumns(r *http.Request, tx *sql.Tx, workspaceID string) (user, member, at any, err error) {
	kind, id := scheduleCreatorFromRequest(r)
	if kind != pipeline.ScheduleCreatorHuman {
		return nil, nil, nil, nil
	}
	var membership string
	err = tx.QueryRowContext(r.Context(), `SELECT id FROM workspace_members WHERE workspace_id=? AND user_id=?`, workspaceID, id).Scan(&membership)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, nil, nil
	}
	if err != nil {
		return nil, nil, nil, err
	}
	return id, membership, tsformat.Format(time.Now().UTC()), nil
}

// readAgentScheduleAuthor is the recorded author of the agent's own schedule.
func readAgentScheduleAuthor(ctx context.Context, q pageAuthQueryer, workspaceID, agentID string) (pipeline.ScheduleCreator, error) {
	c := pipeline.ScheduleCreator{}
	err := q.QueryRowContext(ctx, `SELECT COALESCE(schedule_set_by_user_id,''),COALESCE(schedule_set_by_member_id,''),COALESCE(schedule_set_at,''),COALESCE(schedule_set_config_sha256,'') FROM agents WHERE id=? AND workspace_id=? AND deleted_at IS NULL`, agentID, workspaceID).Scan(&c.UserID, &c.MemberID, &c.SetAt, &c.SavedAs)
	if err != nil || c.UserID == "" {
		return c, err
	}
	c.Kind = pipeline.ScheduleCreatorHuman
	c.RunsAs = func(ctx context.Context) (string, error) { return pipeline.AgentSetup(ctx, q, workspaceID, agentID) }
	return c, nil
}

// readWebhookKeyIssuer is the recorded issuer of the agent's current webhook
// secret, or who last confirmed it.
func readWebhookKeyIssuer(ctx context.Context, q pageAuthQueryer, workspaceID, agentID string) (pipeline.ScheduleCreator, error) {
	c := pipeline.ScheduleCreator{}
	err := q.QueryRowContext(ctx, `SELECT COALESCE(webhook_secret_set_by_user_id,''),COALESCE(webhook_secret_set_by_member_id,''),COALESCE(webhook_secret_set_at,''),COALESCE(webhook_secret_set_config_sha256,'') FROM agents WHERE id=? AND workspace_id=? AND deleted_at IS NULL`, agentID, workspaceID).Scan(&c.UserID, &c.MemberID, &c.SetAt, &c.SavedAs)
	if err != nil || c.UserID == "" {
		return c, err
	}
	c.Kind = pipeline.ScheduleCreatorHuman
	c.RunsAs = func(ctx context.Context) (string, error) { return pipeline.AgentSetup(ctx, q, workspaceID, agentID) }
	return c, nil
}

// vouchedSince is the author's id when they vouch for the schedule now and
// saved it no later than at, and "" otherwise. A schedule saved after the run
// began is not the one the run came from.
func vouchedSince(ctx context.Context, q pageAuthQueryer, workspaceID string, c pipeline.ScheduleCreator, at time.Time) (string, error) {
	stopped, err := pipeline.NewScheduleAccess(q, workspaceID).Stopped(ctx, c, "")
	if err != nil || stopped != "" {
		return "", err
	}
	set, err := time.Parse(time.RFC3339Nano, c.SetAt) // tsformat:allow: comparing two stored instants; nothing is written
	if err != nil || set.After(at) {
		return "", nil
	}
	return c.UserID, nil
}

// unattendedVouchedBy is the person who vouches for a scheduled run or for a
// webhook's, or "". It is asked on every use, inside the access's own transaction.
func (h *PageHandler) unattendedVouchedBy(ctx context.Context, a *artifactRunAuthority) (string, error) {
	q := h.pageAuthReader(ctx)
	var c pipeline.ScheduleCreator
	var err error
	if a.Trigger == artifactrun.TriggerWebhook {
		c, err = readWebhookKeyIssuer(ctx, q, a.WorkspaceID, a.AgentID)
	} else if id := artifactrun.ScheduleID(a.Trigger, a.Source); id != "" {
		var ran string
		err = q.QueryRowContext(ctx, `SELECT COALESCE(creator_kind,''),COALESCE(creator_user_id,''),COALESCE(creator_member_id,''),COALESCE(creator_set_at,''),COALESCE(creator_setup_sha256,''),
 COALESCE((SELECT COALESCE(NULLIF(r.definition_hash,''),'unknown') FROM journal_entries s JOIN pipeline_runs r ON r.id=json_extract(s.payload,'$.metadata.pipeline_run_id') AND r.workspace_id=s.workspace_id
  WHERE s.trace_id=? AND s.workspace_id=? AND s.agent_id=? AND s.entry_type='run.started' AND json_valid(s.payload)),'')
 FROM pipeline_schedules WHERE id=? AND workspace_id=? AND deleted_at IS NULL`, a.RunID, a.WorkspaceID, a.AgentID, id, a.WorkspaceID).Scan(&c.Kind, &c.UserID, &c.MemberID, &c.SetAt, &c.SavedAs, &ran)
		c.RunsAs = func(ctx context.Context) (string, error) { return pipeline.ScheduleSetup(ctx, q, id, ran) }
	} else if a.Source == artifactrun.SourceAgentSchedule {
		c, err = readAgentScheduleAuthor(ctx, q, a.WorkspaceID, a.AgentID)
	} else {
		return "", nil
	}
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	// When the routine run started, or when this fire was accepted.
	var began string
	err = q.QueryRowContext(ctx, `SELECT COALESCE(
 (SELECT p.started_at FROM pipeline_runs p WHERE json_valid(s.payload) AND p.id=json_extract(s.payload,'$.metadata.pipeline_run_id') AND p.workspace_id=s.workspace_id),
 (SELECT w.created_at FROM work_attempts t JOIN work_items w ON w.id=t.work_id WHERE t.run_id=s.trace_id),
 s.ts) FROM journal_entries s WHERE s.trace_id=? AND s.workspace_id=? AND s.agent_id=? AND s.entry_type='run.started'`, a.RunID, a.WorkspaceID, a.AgentID).Scan(&began)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	at, err := time.Parse(time.RFC3339Nano, began) // tsformat:allow: comparing two stored instants; nothing is written
	if err != nil {
		return "", nil
	}
	return vouchedSince(ctx, q, a.WorkspaceID, c, at)
}

// recordAgentScheduleArtifactRun is recordUnattendedArtifactRun for a run of
// the agent's own schedule. Without a person who vouches for the schedule the
// fire was accepted with, the run starts as always and reaches no artifact.
func recordAgentScheduleArtifactRun(ctx context.Context, db *sql.DB, logger interface {
	Info(string, ...any)
	Warn(string, ...any)
}, run artifactrun.Run, accepted time.Time, ttl time.Duration) (string, func()) {
	none := func() {}
	if on, err := artifactrun.On(ctx, db, run.WorkspaceID); err != nil || !on {
		return "", none
	}
	c, err := readAgentScheduleAuthor(ctx, db, run.WorkspaceID, run.AgentID)
	author := ""
	if err == nil {
		author, err = vouchedSince(ctx, db, run.WorkspaceID, c, accepted)
	}
	if err != nil {
		logger.Warn("agent schedule author not read; the run reaches no artifact", "run_id", run.RunID, "error", err)
		return "", none
	}
	if author == "" {
		logger.Info("scheduled agent run gets no artifact access: nobody vouches for its schedule", "run_id", run.RunID, "agent_id", run.AgentID)
		return "", none
	}
	return recordUnattendedArtifactRun(ctx, db, logger, run, ttl)
}

// webhookDelivery is how the delivery behind a webhook's run was accepted:
// when, and whether with the key a rotation had already replaced.
type webhookDelivery struct {
	accepted    time.Time
	previousKey bool
}

type webhookDeliveryKey struct{}

// recordWebhookArtifactRun is recordUnattendedArtifactRun for a webhook's run.
// Without a person who vouches for the key the delivery came with, the run
// starts as always and reaches no artifact.
func recordWebhookArtifactRun(ctx context.Context, db *sql.DB, logger interface {
	Info(string, ...any)
	Warn(string, ...any)
}, run artifactrun.Run, ttl time.Duration) (string, func()) {
	none := func() {}
	if db == nil {
		return "", none
	}
	if on, err := artifactrun.On(ctx, db, run.WorkspaceID); err != nil || !on {
		return "", none
	}
	issuer := ""
	if d, ok := ctx.Value(webhookDeliveryKey{}).(webhookDelivery); ok && !d.previousKey {
		c, err := readWebhookKeyIssuer(ctx, db, run.WorkspaceID, run.AgentID)
		if err == nil {
			issuer, err = vouchedSince(ctx, db, run.WorkspaceID, c, d.accepted)
		}
		if err != nil {
			logger.Warn("webhook key issuer not read; the run reaches no artifact", "run_id", run.RunID, "error", err)
			return "", none
		}
	}
	if issuer == "" {
		logger.Info("webhook run gets no artifact access: nobody vouches for the key it came with", "run_id", run.RunID, "agent_id", run.AgentID)
		return "", none
	}
	return recordUnattendedArtifactRun(ctx, db, logger, run, ttl)
}

// vouchedArtifactAccess says whether runs of the agent's own schedule, or of
// its webhook (read tells who vouches for it), reach artifacts now ("active" or "stopped", with why). Both are empty where
// the workspace did not turn agent access modes on. A reason about the author
// as a person is shown only to them and to an OWNER or ADMIN.
func (h *AgentHandler) vouchedArtifactAccess(r *http.Request, workspaceID, agentID string, read func(context.Context, pageAuthQueryer, string, string) (pipeline.ScheduleCreator, error)) (state, reason string) {
	ctx := r.Context()
	if on, err := artifactrun.On(ctx, h.db, workspaceID); err != nil || !on {
		return "", ""
	}
	c, err := read(ctx, h.db, workspaceID, agentID)
	if err == nil {
		reason, err = pipeline.NewScheduleAccess(h.db, workspaceID).Stopped(ctx, c, "")
	}
	if err != nil {
		h.logger.Warn("agent artifact access state", "agent_id", agentID, "error", err)
		return "", ""
	}
	if reason == "" {
		return "active", ""
	}
	if pipeline.ScheduleStoppedIsPersonal(reason) {
		viewer, role := UserFromContext(ctx), RoleFromContext(ctx)
		if (viewer == nil || viewer.ID != c.UserID) && role != "OWNER" && role != "ADMIN" {
			reason = pipeline.ScheduleStoppedNotInGoodStanding
		}
	}
	return "stopped", reason
}
