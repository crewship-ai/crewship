package pipeline

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"time"

	"github.com/crewship-ai/crewship/internal/artifactrun"
	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/runauthority"
)

// EntryArtifactRunCapabilityWithheld records that a scheduled routine step
// got no artifact run capability because its schedule's creator does not
// (or no longer) vouch for it (#5339). Payload: schedule_id, step_id, reason.
const EntryArtifactRunCapabilityWithheld journal.EntryType = "artifact.run_capability_withheld"

// Why a step of a schedule's fire gets no capability. These are what the
// journal says; a person's standing is one generic reason there (journal
// readers need not learn why a colleague lost standing), with the detail in
// the server log only.
const (
	withheldScheduleUnverified    = "schedule_fire_unverified"
	withheldScheduleCreatorAgent  = "schedule_saved_by_agent"
	withheldScheduleCreatorLegacy = "schedule_creator_unknown"
	withheldScheduleStanding      = "schedule_creator_not_in_good_standing"
	withheldScheduleTarget        = "schedule_target_mismatch"
	withheldScheduleRoutineAgent  = "schedule_routine_agent_authored"
	withheldScheduleChanged       = "schedule_routine_changed_since_saved"
	withheldScheduleScript        = "schedule_routine_runs_script"
)

// scheduleCreatorRoles may create schedules on their own role (MANAGER+);
// only they can vouch for a schedule's fire.
var scheduleCreatorRoles = map[string]bool{"OWNER": true, "ADMIN": true, "MANAGER": true}

// withheldJournaled journals a withheld schedule fire once per fire, not once
// per step.
var withheldJournaled artifactrun.Once

// maxRoutineArtifactAccess bounds a step's access to artifacts, also while it is
// at work and even when its end is never reported.
const maxRoutineArtifactAccess = 2 * time.Hour

// routineArtifactAdmission decides whether one routine step may get an
// artifact run capability (#5339), and which trigger it records as. Never
// when an agent invoked the run or authored the routine. Otherwise:
//
//   - a person's own start (UI, CLI or API, admitted as routine.run or
//     routine.batch, trigger manual): yes, as a routine run that also needs
//     this person's own access to each artifact; a replay only when it
//     repeats such a start (replaysPersonsStart);
//   - the host's own fire of a schedule (the cron scheduler or the
//     schedule's "run now"): yes, as a scheduled run, only when a person
//     created or last changed what the schedule runs and, checked now at
//     this step, that person still holds the same membership of the
//     workspace (not left and rejoined) with a MANAGER+ role, is a trusted
//     (not restricted) member, is not suspended, and has not had their
//     access revoked since. The person who pressed "run now" lends nothing;
//   - anything else (call_pipeline, a webhook, an automation, an issue, a
//     wake check, a delayed or debounced start, a queued occurrence, a
//     resumed run, a schedule an agent saved or whose creator is unknown):
//     no.
//
// withheld (the journal reason) is set only for a schedule fire refused
// because of the fire or its schedule; detail adds the server-log detail.
func routineArtifactAdmission(ctx context.Context, db *sql.DB, req AgentStepRequest) (trigger, withheld, detail string, ok bool, err error) {
	if req.InvokingAgentID != "" {
		return "", "", "", false, nil
	}
	if req.TriggeredVia == TriggeredViaSchedule {
		// The agent author is refused inside, by the same check the
		// schedule list shows.
		return scheduleFireAdmission(ctx, db, req)
	}
	if req.AuthorAgentID != "" || req.InvokingUserID == "" {
		return "", "", "", false, nil
	}
	if req.InvocationAuthority != RoutineRunAuthority && req.InvocationAuthority != RoutineBatchAuthority {
		return "", "", "", false, nil
	}
	if req.TriggeredVia != "" && req.TriggeredVia != TriggeredViaManual {
		return "", "", "", false, nil
	}
	if req.ReplayOf != "" {
		person, err := replaysPersonsStart(ctx, db, req.WorkspaceID, req.ReplayOf)
		if err != nil || !person {
			return "", "", "", false, err
		}
	}
	return artifactrun.TriggerRoutine, "", "", true, nil
}

// replaysPersonsStart reports whether the run a replay repeats, through any
// earlier replays, was itself a person's own start. A replay repeats inputs
// that a schedule, a webhook, an agent or another routine chose, so it reaches
// no artifact: neither with the access of the schedule's creator nor with that
// of the person replaying it. An original that is gone counts the same.
func replaysPersonsStart(ctx context.Context, db *sql.DB, workspaceID, runID string) (bool, error) {
	for range 100 {
		var via, agent, person, replayOf string
		err := db.QueryRowContext(ctx, `SELECT COALESCE(triggered_via,''),COALESCE(invoking_agent_id,''),COALESCE(invoking_user_id,''),COALESCE(replay_of,'') FROM pipeline_runs WHERE id=? AND workspace_id=?`, runID, workspaceID).Scan(&via, &agent, &person, &replayOf)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if (via != "" && TriggeredVia(via) != TriggeredViaManual) || agent != "" || person == "" {
			return false, nil
		}
		if replayOf == "" {
			return true, nil
		}
		runID = replayOf
	}
	return false, nil
}

func scheduleFireAdmission(ctx context.Context, db *sql.DB, req AgentStepRequest) (trigger, withheld, detail string, ok bool, err error) {
	if req.ArtifactScheduleID == "" || req.ArtifactScheduleID != req.TriggeredByID {
		return "", withheldScheduleUnverified, "", false, nil
	}
	var c ScheduleCreator
	var target string
	var ran string
	// The definition is the one this run started with, where it is recorded.
	err = db.QueryRowContext(ctx, `SELECT COALESCE(creator_kind,''),COALESCE(creator_user_id,''),COALESCE(creator_member_id,''),COALESCE(creator_set_at,''),COALESCE(creator_setup_sha256,''),
 COALESCE((SELECT COALESCE(NULLIF(r.definition_hash,''),'unknown') FROM pipeline_runs r WHERE r.id=? AND r.workspace_id=pipeline_schedules.workspace_id),''),target_pipeline_id FROM pipeline_schedules WHERE id=? AND workspace_id=? AND deleted_at IS NULL`, req.PipelineRunID, req.ArtifactScheduleID, req.WorkspaceID).Scan(&c.Kind, &c.UserID, &c.MemberID, &c.SetAt, &c.SavedAs, &ran, &target)
	c.RunsAs = func(ctx context.Context) (string, error) { return ScheduleSetup(ctx, db, req.ArtifactScheduleID, ran) }
	if errors.Is(err, sql.ErrNoRows) {
		return "", withheldScheduleUnverified, "", false, nil
	}
	if err != nil {
		return "", "", "", false, err
	}
	if target != req.PipelineID {
		return "", withheldScheduleTarget, "", false, nil
	}
	stopped, err := NewScheduleAccess(db, req.WorkspaceID).Stopped(ctx, c, req.AuthorAgentID)
	if err != nil {
		return "", "", "", false, err
	}
	switch stopped {
	case "":
		return artifactrun.TriggerScheduled, "", "", true, nil
	case ScheduleStoppedRoutineAgentAuthored:
		return "", withheldScheduleRoutineAgent, "", false, nil
	case ScheduleStoppedAgentCreated:
		return "", withheldScheduleCreatorAgent, "", false, nil
	case ScheduleStoppedCreatorUnknown:
		return "", withheldScheduleCreatorLegacy, "", false, nil
	case ScheduleStoppedChanged:
		return "", withheldScheduleChanged, "", false, nil
	case ScheduleStoppedScript:
		return "", withheldScheduleScript, "", false, nil
	}
	return "", withheldScheduleStanding, stopped, false, nil
}

// Why a schedule's fires reach no artifact, as the schedule's creator and the
// workspace's admins see it (owner decision for #5356). The person-standing
// reasons are personal: everyone else sees ScheduleStoppedNotInGoodStanding.
const (
	ScheduleStoppedRoutineAgentAuthored = "routine_agent_authored"
	ScheduleStoppedAgentCreated         = "agent_created"
	ScheduleStoppedCreatorUnknown       = "creator_unknown"
	ScheduleStoppedNotMember            = "creator_not_member"
	ScheduleStoppedSuspended            = "creator_suspended"
	ScheduleStoppedAccessRevoked        = "creator_access_revoked"
	ScheduleStoppedRole                 = "creator_role"
	ScheduleStoppedRestricted           = "creator_restricted"
	ScheduleStoppedNotInGoodStanding    = "creator_not_in_good_standing"
	// ScheduleStoppedChanged: what the schedule runs is not what its creator
	// saved it with (or that was never recorded).
	ScheduleStoppedChanged = "changed_since_saved"
	// ScheduleStoppedScript: a step of the routine, or of one it calls, runs a
	// script file, which nobody can vouch for (ErrSetupScript).
	ScheduleStoppedScript = "routine_runs_script"
)

// ScheduleStoppedIsPersonal reports whether a stopped reason says something
// about the creator as a person (shown only to them and to admins).
func ScheduleStoppedIsPersonal(reason string) bool {
	switch reason {
	case ScheduleStoppedNotMember, ScheduleStoppedSuspended, ScheduleStoppedAccessRevoked, ScheduleStoppedRole, ScheduleStoppedRestricted:
		return true
	}
	return false
}

// ScheduleCreator is a schedule's recorded creator. SavedAs is the digest of
// what the schedule ran when the creator was written (ScheduleSetup, or
// AgentSetup for an agent's own) and RunsAs computes it as it is now; it is
// asked only once everything else is in order.
type ScheduleCreator struct {
	Kind, UserID, MemberID, SetAt, SavedAs string
	RunsAs                                 func(context.Context) (string, error)
}

// CreatorOf is the schedule's recorded creator; q reads what it runs now.
func CreatorOf(q SetupQuerier, s *Schedule) ScheduleCreator {
	return ScheduleCreator{Kind: s.CreatorKind, UserID: s.CreatorUserID, MemberID: s.CreatorMemberID, SetAt: s.CreatorSetAt, SavedAs: s.CreatorSetup,
		RunsAs: func(ctx context.Context) (string, error) { return ScheduleSetup(ctx, q, s.ID, "") }}
}

// ScheduleAccess is the one check of whether a schedule's fire reaches
// artifacts, used at every fire and to show the schedule's state. It
// remembers each creator's standing for its own lifetime (one fire, or one
// list response), so a list reads each creator once.
type ScheduleAccess struct {
	q           RowQuerier
	workspaceID string
	standing    map[[2]string]creatorStanding
}

type creatorStanding struct {
	found              bool
	role, mode         string
	suspended, revoked sql.NullString
}

// NewScheduleAccess checks schedules of one workspace.
func NewScheduleAccess(q RowQuerier, workspaceID string) *ScheduleAccess {
	return &ScheduleAccess{q: q, workspaceID: workspaceID, standing: map[[2]string]creatorStanding{}}
}

// Stopped is "" when a fire of the schedule with creator c, of a routine
// authored by routineAuthorAgentID ("" for a person's routine), reaches
// artifacts now, else why not. A routine an agent authored never does. A
// person vouches only while they hold the same membership they saved it with
// (not left and rejoined), are not suspended, have had no access revocation
// since the save, hold a MANAGER+ role and are a trusted (not restricted)
// member. What the schedule runs must still be what they saved it with.
func (a *ScheduleAccess) Stopped(ctx context.Context, c ScheduleCreator, routineAuthorAgentID string) (string, error) {
	switch {
	case routineAuthorAgentID != "":
		return ScheduleStoppedRoutineAgentAuthored, nil
	case c.Kind == ScheduleCreatorAgent:
		return ScheduleStoppedAgentCreated, nil
	case c.Kind != ScheduleCreatorHuman || c.UserID == "" || c.MemberID == "" || c.SetAt == "":
		return ScheduleStoppedCreatorUnknown, nil
	}
	key := [2]string{c.MemberID, c.UserID}
	st, cached := a.standing[key]
	if !cached {
		err := a.q.QueryRowContext(ctx, `SELECT m.role,m.access_mode,u.suspended_at,u.access_revoked_at FROM workspace_members m JOIN users u ON u.id=m.user_id WHERE m.id=? AND m.workspace_id=? AND m.user_id=?`, c.MemberID, a.workspaceID, c.UserID).Scan(&st.role, &st.mode, &st.suspended, &st.revoked)
		switch {
		case err == nil:
			st.found = true
		case !errors.Is(err, sql.ErrNoRows):
			return "", err
		}
		a.standing[key] = st
	}
	if !st.found {
		return ScheduleStoppedNotMember, nil
	}
	role, mode, suspended, revoked := st.role, st.mode, st.suspended, st.revoked
	switch {
	case suspended.Valid:
		return ScheduleStoppedSuspended, nil
	case revoked.Valid && revokedSince(revoked.String, c.SetAt):
		return ScheduleStoppedAccessRevoked, nil
	case !scheduleCreatorRoles[role]:
		return ScheduleStoppedRole, nil
	case mode != "trusted":
		return ScheduleStoppedRestricted, nil
	case c.RunsAs == nil:
		return ScheduleStoppedChanged, nil
	}
	now, err := c.RunsAs(ctx)
	if errors.Is(err, ErrSetupScript) {
		return ScheduleStoppedScript, nil
	}
	if err != nil {
		return "", err
	}
	if c.SavedAs == "" || now != c.SavedAs {
		return ScheduleStoppedChanged, nil
	}
	return "", nil
}

// revokedSince reports whether a revocation at revokedAt is not older than
// the creator write at setAt. Anything unreadable counts as revoked.
func revokedSince(revokedAt, setAt string) bool {
	r, err1 := time.Parse(time.RFC3339Nano, revokedAt) // tsformat:allow: comparing two stored instants; nothing is written
	s, err2 := time.Parse(time.RFC3339Nano, setAt)     // tsformat:allow: comparing two stored instants; nothing is written
	return err1 != nil || err2 != nil || !r.Before(s)
}

// routineStepMetadata is what the host records with a step's run start. It
// names the person who started the routine, whose own access then bounds what
// the step's agent reaches (runauthority.RoutineStarter).
func routineStepMetadata(req AgentStepRequest) map[string]interface{} {
	metadata := map[string]interface{}{"pipeline_id": req.PipelineID, "pipeline_run_id": req.PipelineRunID, "step_id": req.StepID}
	if req.StartedByUserID != "" {
		metadata[runauthority.StarterKey] = req.StartedByUserID
	}
	return metadata
}

// RootRunKey names the run a person sees. A routine that another one calls runs
// under an id of its own that is stored nowhere else.
const RootRunKey = "root_run_id"

func childRunMetadata(ctx context.Context, req AgentStepRequest) map[string]interface{} {
	metadata := routineStepMetadata(req)
	if root := executionIn(ctx).runID; root != "" {
		metadata[RootRunKey] = root
	}
	return metadata
}

// recordRoutineArtifactRun records a routine step's run as a run without a
// human (#5339) before its agent starts and returns its artifact capability
// plus a function that ends it. "" means the step reaches no artifact. With
// the flag not turned on by the workspace itself nothing is recorded or
// journaled.
func recordRoutineArtifactRun(ctx context.Context, db *sql.DB, logger *slog.Logger, emitter journal.Emitter, req AgentStepRequest, crewID, agentID, runID string, timeout time.Duration) (string, func()) {
	noop := func() {}
	if db == nil || crewID == "" || runID == "" {
		return "", noop
	}
	// Flag first: with it off nothing is read, recorded or journaled.
	if on, err := artifactrun.On(ctx, db, req.WorkspaceID); err != nil || !on {
		return "", noop
	}
	trigger, withheld, detail, ok, err := routineArtifactAdmission(ctx, db, req)
	if err != nil {
		if logger != nil {
			logger.Warn("unattended artifact run admission failed; the step reaches no artifact", "run_id", runID, "error", err)
		}
		return "", noop
	}
	if !ok {
		if withheld != "" {
			reportWithheldRoutineArtifactRun(ctx, logger, emitter, req, crewID, agentID, runID, withheld, detail)
		}
		return "", noop
	}
	source := "routine:" + req.PipelineID + "/" + req.StepID
	if trigger == artifactrun.TriggerScheduled {
		source = "schedule:" + req.ArtifactScheduleID + "/" + source
	}
	if len(source) > 500 {
		source = source[:500]
	}
	ttl := artifactrun.TTLFor(timeout)
	if ttl == 0 || ttl > maxRoutineArtifactAccess {
		ttl = maxRoutineArtifactAccess
	}
	capability, err := artifactrun.Record(ctx, db, artifactrun.Run{WorkspaceID: req.WorkspaceID, CrewID: crewID, AgentID: agentID, RunID: runID, Trigger: trigger, Source: source, Bounded: true}, ttl)
	if err != nil {
		if logger != nil {
			logger.Warn("unattended artifact run not recorded; the step reaches no artifact", "run_id", runID, "error", err)
		}
		return "", noop
	}
	if capability == "" {
		return "", noop
	}
	return capability, func() {
		endCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if err := artifactrun.End(endCtx, db, runID); err != nil && logger != nil {
			logger.Warn("unattended artifact run end not recorded", "run_id", runID, "error", err)
		}
	}
}

// withheldText is what a person reads in the run's history.
func withheldText(reason string) string {
	if reason == withheldScheduleScript {
		return "it has a script step, and the script's file can change after the schedule was saved"
	}
	return reason
}

// reportWithheldRoutineArtifactRun logs (with detail) and journals (without
// it) why a schedule's fire got no artifact access, once per fire. It never
// changes the decision. The schedule is named only when the host vouched for
// the fire; an unverified claim's schedule id came from the caller.
func reportWithheldRoutineArtifactRun(ctx context.Context, logger *slog.Logger, emitter journal.Emitter, req AgentStepRequest, crewID, agentID, runID, reason, detail string) {
	if logger != nil {
		logger.Info("scheduled routine step gets no artifact access", "run_id", runID, "schedule_id", req.ArtifactScheduleID, "claimed_schedule_id", req.TriggeredByID, "step_id", req.StepID, "reason", reason, "detail", detail)
	}
	fire := req.PipelineRunID
	if fire == "" {
		fire = runID
	}
	if emitter == nil || !withheldJournaled.First(fire) {
		return
	}
	payload := map[string]any{"pipeline_id": req.PipelineID, "pipeline_run_id": req.PipelineRunID, "step_id": req.StepID, "reason": reason}
	if reason != withheldScheduleUnverified {
		payload["schedule_id"] = req.ArtifactScheduleID
	}
	emitCtx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
	defer cancel()
	if _, err := emitter.Emit(emitCtx, journal.Entry{
		WorkspaceID: req.WorkspaceID,
		CrewID:      crewID,
		AgentID:     agentID,
		Type:        EntryArtifactRunCapabilityWithheld,
		Severity:    journal.SeverityWarn,
		ActorType:   journal.ActorOrchestrator,
		ActorID:     req.PipelineRunID,
		TraceID:     runID,
		Summary:     "Scheduled routine runs without artifact access: " + withheldText(reason),
		Payload:     payload,
	}); err != nil && logger != nil {
		logger.Warn("journal entry for withheld artifact access not written", "run_id", runID, "error", err)
	}
}
