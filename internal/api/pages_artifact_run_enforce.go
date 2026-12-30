package api

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"github.com/crewship-ai/crewship/internal/artifactrun"
	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/featureflags"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

// Agent access modes, enforcement (D1, #5317 PR2).
//
// With the workspace flag on, a chat run no longer needs an exact-run consent
// bound to one page. It reaches an artifact in one of four ways, each checked
// on every use:
//
//   - referenced: the human attached it to the message that started the run
//     (artifact_run_scope, written only by trusted human-message admission);
//   - asked: the human's message that started the run asks about it
//     (pages_ask_in_chat.go), read only even where a way below would write;
//   - created: the run created it in this chat, and the human still owns it;
//   - standing: the agent holds its own live grant on it (amendment 1).
//
// Whatever the way, the human must still be able to read the artifact as an
// ordinary member (delegableViewer), so access held only through the ADMIN or
// OWNER role never passes to the agent (amendment 2). Anything else is refused
// exactly like a missing artifact (amendment 5). Writes stay narrower: only an
// artifact the human owns, that the run created in this chat or was given
// through "edit with agent". An attached artifact is read only, except a native
// Craft document, whose attachment is the human's consent to edit it. With the
// flag off none of this runs and the consent path is unchanged.

// Defaults of a saved policy (and the column defaults). The hourly limit
// applies only where a workspace saved a policy: elsewhere an agent saves pages
// as it always did, and only the run's create limit stops it.
const (
	// A guard against a loop, not a limit on work (owner decision, 23 Dec 2026).
	// Well under the default page limit of a workspace (100), so one run can
	// not use it up. An administrator may raise it to maxChatRunCreateLimit.
	defaultChatRunCreateLimit  = 25
	maxChatRunCreateLimit      = 200
	defaultRunReadLimit        = 50
	defaultCrewHourlyPageLimit = 20
)

// artifactRunLimits are the per-workspace caps, read on every use.
type artifactRunLimits struct {
	ChatRunCreate  int `json:"chat_run_create_limit"`
	RunRead        int `json:"run_read_limit"`
	CrewHourlyPage int `json:"crew_hourly_page_limit"`
}

// loadArtifactRunLimits returns the limits in force. Without a saved policy
// there is no hourly limit, which reads as 0.
func loadArtifactRunLimits(ctx context.Context, q pageAuthQueryer, workspace string) (artifactRunLimits, error) {
	l := artifactRunLimits{ChatRunCreate: defaultChatRunCreateLimit, RunRead: defaultRunReadLimit}
	err := q.QueryRowContext(ctx, `SELECT COALESCE(chat_run_create_cap,?),run_read_limit,crew_hourly_page_limit FROM workspace_artifact_creation_policy WHERE workspace_id=?`, defaultChatRunCreateLimit, workspace).Scan(&l.ChatRunCreate, &l.RunRead, &l.CrewHourlyPage)
	if errors.Is(err, sql.ErrNoRows) {
		return l, nil
	}
	return l, err
}

// artifactRunModesOn reports the workspace flag through the caller's reader,
// so a check inside a writer transaction sees the same snapshot.
func (h *PageHandler) artifactRunModesOn(ctx context.Context, workspace string) bool {
	if workspace == "" {
		return false
	}
	// Only inside the craft chat-run path, for its one checked Sheet.
	if chatSheetRunFor(ctx, workspace) {
		return true
	}
	on, err := featureflags.IsEnabledWith(ctx, h.pageAuthReader(ctx), workspace, ArtifactAgentAccessModesFlag)
	return err == nil && on
}

// artifactRunModesRun returns the run when the request is an agent run in a
// workspace with the flag on, and nil otherwise.
func (h *PageHandler) artifactRunModesRun(ctx context.Context) *artifactRunAuthority {
	a, _ := ctx.Value(artifactRunKey{}).(*artifactRunAuthority)
	if a == nil || !h.artifactRunModesOn(ctx, a.WorkspaceID) {
		return nil
	}
	return a
}

// checkScopedArtifactRun is the run-level gate with the flag on. It replaces
// the exact-run consent and keeps everything else: a live, unchanged human
// principal, the workspace policy ceiling, the original credential, and the
// human's own private chat with this agent.
func (h *PageHandler) checkScopedArtifactRun(ctx context.Context, a *artifactRunAuthority, scope string) error {
	if a == nil || !scopedRunFamilyChecked(ctx) && !h.artifactRunFamilyEnabled(ctx, a.WorkspaceID, "") {
		return errArtifactProjectAccess
	}
	if h.checkOriginalUserArtifactRunPrincipal(ctx, a) != nil || !h.artifactScopedPolicyAllows(ctx, a.WorkspaceID, a.CrewID) {
		return errArtifactProjectAccess
	}
	if !h.artifactRunInOwnPrivateChat(ctx, a) {
		return errArtifactProjectAccess
	}
	if _, err := h.validateArtifactPrincipalOriginalCredential(ctx, a, scope); err != nil {
		return errArtifactProjectAccess
	}
	return nil
}

const (
	runReachNone       = ""
	runReachReferenced = "referenced"
	runReachCreated    = "created"
	runReachStanding   = "standing"
	// The two below behave like referenced and standing; they are kept apart
	// only so the audit names why the run reached the artifact.
	runReachConsented = "consented"
	runReachFolder    = "folder"
	// The artifact the person's message asks about ("Ask in chat"), read only.
	runReachAsked = "asked"
)

// readOnlyReach: standing, folder and asked reach never write.
func readOnlyReach(reach string) bool {
	return reach == runReachStanding || reach == runReachFolder || reach == runReachAsked
}

// artifactRunReach says how the run reaches the page, without writing.
// standingNew is true when the standing path would count a new distinct read.
func (h *PageHandler) artifactRunReach(ctx context.Context, a *artifactRunAuthority, rec *pageRecord) (reach string, standingNew bool, err error) {
	q := h.pageAuthReader(ctx)
	var n int
	if err = q.QueryRowContext(ctx, `SELECT count(*) FROM artifact_run_scope WHERE run_id=? AND workspace_id=? AND page_id=?`, a.RunID, a.WorkspaceID, rec.ID).Scan(&n); err != nil {
		return
	}
	if n == 1 {
		return runReachReferenced, false, nil
	}
	if reach, err = h.artifactRunWriteReach(ctx, a, rec); err != nil || reach != runReachNone {
		return reach, false, err
	}
	grants, err := h.ownerChatAgentGrants(ctx, a, rec)
	if err != nil {
		return runReachNone, false, err
	}
	readable, standing := false, runReachStanding
	for _, g := range grants {
		switch g.Level {
		case pageGrantRead, pageGrantPropose, pageGrantWrite:
			readable = true
		}
	}
	if !readable {
		level, e := folderAgentLevel(ctx, q, a.WorkspaceID, rec.ID, a.AgentID, a.CrewID)
		if e != nil || level == folderAgentAccessNone {
			return runReachNone, false, e
		}
		standing = runReachFolder
	}
	if err = q.QueryRowContext(ctx, `SELECT count(*) FROM artifact_run_access WHERE run_id=? AND page_id=? AND source='standing'`, a.RunID, rec.ID).Scan(&n); err != nil {
		return
	}
	return standing, n == 0, nil
}

// runReadsSharedOnly reports whether the request is a run that reaches rec only
// by the rule of its folder. The rule opens what readers of the folder see:
// the shared version, without history or origin, even when the run works for
// the owner or an editor. Every read that picks a version asks it, in the
// transaction it reads in.
func (h *PageHandler) runReadsSharedOnly(ctx context.Context, tx *sql.Tx, rec *pageRecord) (bool, error) {
	ctx = context.WithValue(ctx, pageAuthReaderKey{}, tx)
	a := h.artifactRunModesRun(ctx)
	if a == nil || a.Unattended {
		return false, nil // a run without a person has its own, narrower rule
	}
	reach, _, err := h.artifactRunReach(ctx, a, rec)
	return reach == runReachFolder, err
}

// artifactRunWriteReach is the part of the run's reach that an attachment
// neither gives nor takes away: consented, asked or created, or none.
func (h *PageHandler) artifactRunWriteReach(ctx context.Context, a *artifactRunAuthority, rec *pageRecord) (string, error) {
	q := h.pageAuthReader(ctx)
	// The exact-run consent of today (an explicit "edit with agent" or a
	// comment task) keeps its one page in reach, so turning the flag on never
	// takes away what the human deliberately granted to this run.
	if bound, e := h.artifactProjectRunPage(ctx, a); e == nil && bound.Valid && bound.String == rec.ID && h.checkArtifactProjectRunConsent(ctx, a, rec.ID) == nil {
		return runReachConsented, nil
	}
	// A question is read only: it is decided before the wider ways below.
	// A Craft document merely open beside the chat (no version) is no question:
	// one the agent created keeps its reach below.
	asked, version, err := messageAsksAbout(ctx, q, a.WorkspaceID, a.ChatID, a.HumanUserID, a.MessageID, rec.ID)
	if err != nil {
		return runReachNone, err
	}
	open := asked && version == 0 && craftNativeDocument(ctx, q, a.WorkspaceID, rec.ID)
	if asked && !open {
		return runReachAsked, nil
	}
	// Created in this chat by this agent and still owned by the human
	// (amendment 4): it stays in reach for later messages of the chat.
	var n int
	if err = q.QueryRowContext(ctx, `SELECT count(*) FROM artifact_project_origins o JOIN pages p ON p.id=o.page_id AND p.workspace_id=o.workspace_id AND p.owner_user_id=o.human_user_id AND p.owner_crew_id IS NULL
WHERE o.page_id=? AND o.workspace_id=? AND o.human_user_id=? AND o.chat_id=? AND o.agent_id=?`, rec.ID, a.WorkspaceID, a.HumanUserID, a.ChatID, a.AgentID).Scan(&n); err != nil {
		return runReachNone, err
	}
	if n == 1 {
		return runReachCreated, nil
	}
	if asked {
		return runReachAsked, nil
	}
	return runReachNone, nil
}

// folderAgentLevel is the one rule for folder reach (D2, #5317 PR3 and step
// 5.2): a folder may let the agents of its owning crew read, or suggest on,
// the non-private pages filed in it. It returns that level ("read" or
// "propose") or "none". The agent must be live, its live crew must own the
// folder and equal crew (the run's crew), and that crew must not be deleted.
// A folder never gives write. It does not check the workspace flag; callers
// run only with the flag on.
func folderAgentLevel(ctx context.Context, q pageAuthQueryer, workspace, pageID, agentID, crew string) (string, error) {
	if crew == "" || agentID == "" {
		return folderAgentAccessNone, nil
	}
	var level string
	err := q.QueryRowContext(ctx, `SELECT f.agent_access FROM pages p JOIN page_folders f ON f.id=p.folder_id AND f.workspace_id=p.workspace_id
JOIN agents a ON a.id=? AND a.workspace_id=p.workspace_id AND a.deleted_at IS NULL AND a.crew_id=f.owner_crew_id AND a.crew_id=?
JOIN crews c ON c.id=f.owner_crew_id AND c.workspace_id=p.workspace_id AND c.deleted_at IS NULL
WHERE p.id=? AND p.workspace_id=? AND p.private_audience=0 AND f.agent_access IN ('read','propose')`, agentID, crew, pageID, workspace).Scan(&level)
	if errors.Is(err, sql.ErrNoRows) {
		return folderAgentAccessNone, nil
	}
	if err != nil {
		return folderAgentAccessNone, err
	}
	return level, nil
}

// errArtifactRunCap refuses past a per-run limit. It is only returned once the
// run already reaches the artifact, so it reveals nothing about existence.
var errArtifactRunCap = errors.New("artifact run limit reached")

// authorizeScopedArtifactRun decides a flag-on run's access to one artifact,
// inside the operation's own transaction. It returns the run's actor label.
func (h *PageHandler) authorizeScopedArtifactRun(ctx context.Context, tx *sql.Tx, a *artifactRunAuthority, workspace string, rec *pageRecord, write, share bool) (string, error) {
	if a != nil && a.Unattended {
		return h.authorizeUnattendedArtifactRun(ctx, tx, a, workspace, rec, write, share)
	}
	ctx = context.WithValue(ctx, pageAuthReaderKey{}, tx)
	if a.WorkspaceID != workspace || rec == nil || rec.ArchivedAt != "" {
		return "", errArtifactRefNotFound
	}
	// The run-level gate is the same for every slug; the write scope is
	// checked only once the run reaches the artifact, so its refusal says
	// nothing about artifacts the run does not reach.
	if err := h.checkScopedArtifactRun(ctx, a, "pages:read"); err != nil {
		return "", err
	}
	reach, standingNew, err := h.artifactRunReach(ctx, a, rec)
	if err != nil {
		return "", err
	}
	if reach == runReachNone {
		return "", errArtifactRefNotFound
	}
	viewer, err := h.delegableViewer(ctx, workspace, a.HumanUserID)
	if err != nil {
		return "", err
	}
	if ok, err := h.delegableRead(ctx, workspace, rec.ID, viewer); err != nil {
		return "", err
	} else if !ok {
		return "", errArtifactRefNotFound
	}
	// An agent never shares, grants, moves or publishes (spec §2).
	if share {
		return "", errArtifactProjectAccess
	}
	if write {
		if _, err := h.validateArtifactPrincipalOriginalCredential(ctx, a, "pages:write"); err != nil {
			return "", errArtifactProjectAccess
		}
	}
	if write && reach == runReachReferenced && !scopedRunAttachedWrites(ctx) {
		if reach, err = h.artifactRunWriteReach(ctx, a, rec); err != nil {
			return "", err
		}
	}
	if write {
		owned := rec.OwnerUserID == a.HumanUserID && rec.OwnerCrewID == ""
		if !owned && reach == runReachConsented && scopedRunDelegatedEdits(ctx) {
			owned = h.agentRunMayWrite(ctx, workspace, rec.ID, a)
		}
		if reach == runReachNone || readOnlyReach(reach) || !owned {
			return "", errArtifactProjectAccess
		}
	}
	if readOnlyReach(reach) && standingNew {
		if err := chargeArtifactRunRead(ctx, tx, a, workspace, rec.ID); err != nil {
			return "", err
		}
	}
	operation := "read"
	if write {
		operation = "write"
	}
	if err := recordAgentRunArtifactAccess(ctx, tx, a, rec.ID, reach, operation); err != nil {
		return "", err
	}
	return "agent:" + a.AgentID + ":" + a.RunID, nil
}

// chargeArtifactRunRead counts one distinct standing or folder read of a page
// against the run's read limit (run_read_limit), in the access's own
// transaction. A page the run already counted is not counted again.
func chargeArtifactRunRead(ctx context.Context, tx *sql.Tx, a *artifactRunAuthority, workspace, pageID string) error {
	var counted int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM artifact_run_access WHERE run_id=? AND page_id=? AND source='standing'`, a.RunID, pageID).Scan(&counted); err != nil {
		return err
	}
	if counted != 0 {
		return nil
	}
	limits, err := loadArtifactRunLimits(ctx, tx, workspace)
	if err != nil {
		return err
	}
	var used int
	if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM artifact_run_access WHERE run_id=? AND source='standing'`, a.RunID).Scan(&used); err != nil {
		return err
	}
	if used >= limits.RunRead {
		return errArtifactRunCap
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO artifact_run_access(run_id,workspace_id,page_id,source,created_at) VALUES(?,?,?,'standing',?) ON CONFLICT(run_id,page_id) DO NOTHING`,
		a.RunID, workspace, pageID, tsformat.Format(time.Now().UTC()))
	return err
}

// errArtifactRefNotFound is how a flag-on run is refused an artifact it does
// not reach: the very error a missing artifact gets.
var errArtifactRefNotFound = artifacts.ErrVersionNotFound

// runCreationWithdrawn reports whether the person's typed request behind this
// run was revoked. Such a run creates nothing: no App, page or Craft document.
func runCreationWithdrawn(ctx context.Context, q pageAuthQueryer, run string) (bool, error) {
	var n int
	err := q.QueryRowContext(ctx, `SELECT count(*) FROM artifact_project_message_intents WHERE revoked_at IS NOT NULL
 AND (run_id=? OR message_id IN (SELECT p.message_id FROM artifact_run_principals p WHERE p.run_id=?))`, run, run).Scan(&n)
	return n != 0, err
}

// reserveScopedArtifactRunCreate checks the per-run create cap and records the
// new artifact as created by this run, in the create's own transaction.
func (h *PageHandler) reserveScopedArtifactRunCreate(ctx context.Context, tx *sql.Tx, a *artifactRunAuthority, workspace, pageID string) error {
	if withdrawn, err := runCreationWithdrawn(ctx, tx, a.RunID); err != nil {
		return err
	} else if withdrawn {
		return errArtifactProjectAccess
	}
	limits, err := loadArtifactRunLimits(ctx, tx, workspace)
	if err != nil {
		return err
	}
	var used int
	if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM artifact_run_access WHERE run_id=? AND source='created'`, a.RunID).Scan(&used); err != nil {
		return err
	}
	if used >= limits.ChatRunCreate {
		return errArtifactRunCap
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO artifact_run_access(run_id,workspace_id,page_id,source,created_at) VALUES(?,?,?,'created',?)`,
		a.RunID, workspace, pageID, tsformat.Format(time.Now().UTC())); err != nil {
		return err
	}
	return recordAgentRunArtifactAccess(ctx, tx, a, pageID, runReachCreated, "create")
}

// crewHourlyPageCapReached counts the crew's pages created in the last hour
// that no person authored (agent, routine and onboarding saves alike),
// inside the caller's transaction, with the flag on and a saved policy only.
func (h *PageHandler) crewHourlyPageCapReached(ctx context.Context, tx *sql.Tx, workspace, crew string) (bool, int, error) {
	ctx = context.WithValue(ctx, pageAuthReaderKey{}, tx)
	if crew == "" || !h.artifactRunModesOn(ctx, workspace) {
		return false, 0, nil
	}
	limits, err := loadArtifactRunLimits(ctx, tx, workspace)
	if err != nil {
		return false, 0, err
	}
	if limits.CrewHourlyPage == 0 {
		return false, 0, nil
	}
	since := tsformat.Format(h.evaluator().Now().Add(-time.Hour))
	var n int
	if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM pages p WHERE p.workspace_id=? AND p.owner_crew_id=? AND julianday(p.created_at) >= julianday(?) AND NOT EXISTS(SELECT 1 FROM page_versions v WHERE v.page_id=p.id AND v.seq=1 AND v.author_user_id IS NOT NULL)`, workspace, crew, since).Scan(&n); err != nil {
		return false, 0, err
	}
	return n >= limits.CrewHourlyPage, limits.CrewHourlyPage, nil
}

// auditActionAgentRunArtifactAccess records an agent run's access to an
// artifact on behalf of its human (#5317 PR4).
const auditActionAgentRunArtifactAccess = "artifact.agent_run_accessed"

// artifactAuditProbeKey marks a write-authority check that only shapes a read
// response (may the caller edit?); it is not an access and is not audited.
type artifactAuditProbeKey struct{}

// artifactAuditProbe marks an authorization that checks access without
// performing it (a pre-check before the write's own transaction, or a
// capability probe): it records no agent-run audit row.
func artifactAuditProbe(authorize artifacts.VersionAuthorize) artifacts.VersionAuthorize {
	return func(ctx context.Context, tx *sql.Tx) (string, error) {
		return authorize(context.WithValue(ctx, artifactAuditProbeKey{}, true), tx)
	}
}

// recordAgentRunArtifactAccess writes the audit of one flag-on run access in
// the access's own transaction. The human the agent acted for is the row's
// user; the record is content-free. A read and a write authorization are each
// recorded once per run and artifact (each committed version already names
// the run as its actor in the version history); a create every time. The row stays in audit_logs only:
// the audit listing applies the private-artifact audience filter, the journal
// has none. Any failure, including a silently dropped insert, refuses the
// access.
func recordAgentRunArtifactAccess(ctx context.Context, tx *sql.Tx, a *artifactRunAuthority, pageID, reach, operation string) error {
	fields := map[string]string{"agent_id": a.AgentID, "crew_id": a.CrewID, "run_id": a.RunID, "chat_id": a.ChatID, "reach": reach, "operation": operation}
	// A run without a human (#5339): no user acted, so the row has none
	// (user_id NULL, never the grant issuer, who did not perform this access).
	// The metadata names the trigger and source instead of a chat.
	var user any = a.HumanUserID
	if a.Unattended {
		if a.HumanUserID != "" {
			return errors.New("unattended run cannot carry a human")
		}
		user = nil
		delete(fields, "chat_id")
		fields["trigger"], fields["source"] = a.Trigger, a.Source
		if a.StartedBy != "" {
			fields["started_by_user_id"] = a.StartedBy
		}
		if a.VouchedBy != "" {
			key := "schedule_author_user_id"
			if a.Trigger == artifactrun.TriggerWebhook {
				key = "webhook_key_issuer_user_id"
			}
			fields[key] = a.VouchedBy
		}
		if sched := artifactrun.ScheduleID(a.Trigger, a.Source); sched != "" {
			fields["schedule_id"] = sched
		}
	}
	meta, err := json.Marshal(fields)
	if err != nil {
		return err
	}
	if probe, _ := ctx.Value(artifactAuditProbeKey{}).(bool); probe {
		return nil
	}
	id := generateCUID()
	if operation != "create" {
		sum := sha256.Sum256([]byte(a.RunID + "\x00" + pageID + "\x00" + operation))
		id = "agent-run-" + operation + "-" + hex.EncodeToString(sum[:16])
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO audit_logs(id,workspace_id,user_id,action,entity_type,entity_id,metadata,created_at) VALUES(?,?,?,?,'page',?,?,?) ON CONFLICT(id) DO NOTHING`,
		id, a.WorkspaceID, user, auditActionAgentRunArtifactAccess, pageID, string(meta), tsformat.Format(time.Now().UTC())); err != nil {
		return err
	}
	var n int
	if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM audit_logs WHERE id=? AND workspace_id=? AND user_id IS ? AND action=? AND entity_id=?`, id, a.WorkspaceID, user, auditActionAgentRunArtifactAccess, pageID).Scan(&n); err != nil {
		return err
	}
	if n != 1 {
		return errors.New("agent run artifact audit unavailable")
	}
	return nil
}
