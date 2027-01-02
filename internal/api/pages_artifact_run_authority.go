package api

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"time"

	"github.com/crewship-ai/crewship/internal/artifactrun"
	"github.com/crewship-ai/crewship/internal/auth"
	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/database/accessreads"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

// Only trusted human-chat admission can create this immutable binding. Neither
// crew IPC nor general run metadata can nominate a human principal.
func captureArtifactChatPrincipal(r *http.Request, db *sql.DB, run, ws, agent, crew, chat, message string, receipt *chataudience.Receipt) error {
	return captureArtifactChatPrincipalQuery(r, db, run, ws, agent, crew, chat, message, receipt)
}

// artifactRunBound is how long a run without a work item keeps its person's
// access. A run with one has no fixed end (artifactrun.AccessEnd).
const artifactRunBound = time.Hour

type artifactPrincipalQueryer interface {
	pageAuthQueryer
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func captureArtifactChatPrincipalQuery(r *http.Request, db artifactPrincipalQueryer, run, ws, agent, crew, chat, message string, receipt *chataudience.Receipt) error {
	return captureArtifactChatPrincipalContextQuery(r.Context(), db, run, ws, agent, crew, chat, message, receipt)
}

func captureArtifactChatPrincipalContextQuery(ctx context.Context, db artifactPrincipalQueryer, run, ws, agent, crew, chat, message string, receipt *chataudience.Receipt) error {
	// Generic runs retain provenance without replacing their normal principal
	// lifetime with the original JWT deadline. Mooring uses the strict wrapper.
	if InternalTokenWorkspaceFromContext(ctx) != "" || InternalTokenCrewFromContext(ctx) != "" || receipt == nil || message == "" {
		return errors.New("host human admission required")
	}
	current, err := chataudience.CaptureTrustedQuery(ctx, db, chat, receipt.UserID, receipt)
	if err != nil {
		return err
	}
	if current == nil || current.WorkspaceID != ws || current.AgentID != agent {
		return errors.New("human admission changed")
	}
	var n int
	if err = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM conversation_messages WHERE id=? AND session_id=? AND agent_id=? AND author_user_id=? AND role='user'`, message, chat, agent, receipt.UserID).Scan(&n); err != nil {
		return err
	}
	if n != 1 {
		return errors.New("human message missing")
	}
	if err = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM artifact_run_principals WHERE run_id=?`, run).Scan(&n); err != nil {
		return err
	}
	if n == 0 {
		if err = sessionStartsRun(ctx, db, receipt); err != nil {
			return err
		}
	}
	end, err := artifactrun.AccessEnd(ctx, db, run, time.Now().UTC(), artifactRunBound)
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, `INSERT INTO artifact_run_principals(run_id,workspace_id,agent_id,crew_id,human_user_id,chat_id,message_id,member_id,member_revision,chat_generation,chat_revision,expires_at,user_authority_revision,source_credential_kind,source_credential_id,source_credential_expires_at,source_credential_binding) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(run_id) DO NOTHING`, run, ws, agent, crew, receipt.UserID, chat, message, receipt.MemberID, receipt.MemberRevision, receipt.ChatGeneration, receipt.ChatRevision, tsformat.Format(end), receipt.UserAuthorityRevision, receipt.SourceCredentialKind, receipt.SourceCredentialID, receipt.SourceCredentialExpiresAt, receipt.SourceCredentialBinding)
	if err != nil {
		return err
	}
	// An exact retry keeps its original expiry. A run cannot silently reuse
	// a different human, message or captured authority epoch.
	err = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM artifact_run_principals WHERE run_id=? AND workspace_id=? AND agent_id=? AND crew_id=? AND human_user_id=? AND chat_id=? AND message_id=? AND member_id=? AND member_revision=? AND chat_generation=? AND chat_revision=? AND user_authority_revision=? AND source_credential_kind=? AND source_credential_id=? AND source_credential_expires_at=? AND source_credential_binding=?`, run, ws, agent, crew, receipt.UserID, chat, message, receipt.MemberID, receipt.MemberRevision, receipt.ChatGeneration, receipt.ChatRevision, receipt.UserAuthorityRevision, receipt.SourceCredentialKind, receipt.SourceCredentialID, receipt.SourceCredentialExpiresAt, receipt.SourceCredentialBinding).Scan(&n)
	if err != nil {
		return err
	}
	if n != 1 {
		return errors.New("immutable artifact principal binding changed")
	}
	return nil
}

// New Mooring admissions require the original global user fence and exact
// credential provenance. A legacy queued receipt must not gain either through
// late retention.
// The caller still supplies its writer transaction and performs all current
// run, attempt, credential, mandate and Page authorization checks separately.
func captureOriginalUserArtifactPrincipalQuery(r *http.Request, db artifactPrincipalQueryer, run, ws, agent, crew, chat, message string, receipt *chataudience.Receipt) error {
	return captureOriginalUserArtifactPrincipalContextQuery(r.Context(), db, run, ws, agent, crew, chat, message, receipt)
}

// The context form is for a trusted host's ORIGINAL sealed receipt, never a
// human assertion recovered from an agent bearer or serialized run metadata.
// Callers still establish that provenance before this current SQL validation.
func captureOriginalUserArtifactPrincipalContextQuery(ctx context.Context, db artifactPrincipalQueryer, run, ws, agent, crew, chat, message string, receipt *chataudience.Receipt) error {
	current, err := chataudience.RevalidateOriginalUserQuery(ctx, db, receipt)
	if err != nil {
		return err
	}
	if current == nil || !receipt.OriginalCredential().Valid() {
		return errors.New("original user authority required")
	}
	if _, err := validateOriginalHumanCredential(ctx, db, receipt.OriginalCredential(), scopeSelf); err != nil {
		return err
	}
	return captureArtifactChatPrincipalContextQuery(ctx, db, run, ws, agent, crew, chat, message, receipt)
}

type artifactRunAuthority struct {
	WorkspaceID, AgentID, CrewID, RunID, HumanUserID, ChatID, MessageID, RequestID string
	// Unattended marks a run without a human (#5339): admitted only from a
	// host-recorded run and its capability, never from a human principal.
	// Trigger and Source are copied from that record for the audit.
	Unattended      bool
	Trigger, Source string
	// StartedBy is the person who started the routine of an Unattended run
	// ("" for a webhook or a schedule). They did not act themselves, but the
	// run reaches only what they may reach.
	StartedBy string
	// VouchedBy is the person who saved the schedule of a scheduled Unattended
	// run, or issued the key of a webhook's, set once they vouched for the
	// access being decided.
	VouchedBy string
}
type artifactRunKey struct{}

// This additional admission requirement is deliberately not imposed on legacy
// Docs/GridCraft principals. It does not replace the remaining Mooring checks.
func (h *PageHandler) checkOriginalUserArtifactRunPrincipal(ctx context.Context, a *artifactRunAuthority) error {
	if a == nil {
		return errors.New("original user authority required")
	}
	var revision string
	err := h.pageAuthReader(ctx).QueryRowContext(ctx, `SELECT user_authority_revision FROM artifact_run_principals WHERE run_id=? AND workspace_id=? AND agent_id=? AND crew_id=? AND human_user_id=?`, a.RunID, a.WorkspaceID, a.AgentID, a.CrewID, a.HumanUserID).Scan(&revision)
	if err != nil || !chataudience.ValidUserAuthorityRevision(revision) {
		return errors.New("original user authority required")
	}
	if _, err := h.validateArtifactPrincipalOriginalCredential(ctx, a, scopeSelf); err != nil {
		return err
	}
	return h.checkArtifactRunPrincipal(ctx, a)
}

func (h *PageHandler) artifactPrincipalOriginalCredential(ctx context.Context, a *artifactRunAuthority) (auth.OriginalCredential, error) {
	var reference auth.OriginalCredential
	if a == nil {
		return reference, errContentCredentialNotCurrent
	}
	err := h.pageAuthReader(ctx).QueryRowContext(ctx, `SELECT human_user_id,user_authority_revision,source_credential_kind,source_credential_id,source_credential_expires_at,source_credential_binding FROM artifact_run_principals WHERE run_id=? AND workspace_id=? AND agent_id=? AND crew_id=? AND human_user_id=?`, a.RunID, a.WorkspaceID, a.AgentID, a.CrewID, a.HumanUserID).Scan(&reference.UserID, &reference.UserAuthorityRevision, &reference.Kind, &reference.ID, &reference.ExpiresAt, &reference.Binding)
	return reference, err
}

// The horizon belongs to the ORIGINAL credential, shortened by current expiry.
// Mooring callers additionally intersect the principal/attempt/mandate horizons.
func (h *PageHandler) validateArtifactPrincipalOriginalCredential(ctx context.Context, a *artifactRunAuthority, requiredScope string) (time.Time, error) {
	reference, err := h.artifactPrincipalOriginalCredential(ctx, a)
	if err != nil {
		return time.Time{}, err
	}
	return validateOriginalHumanCredential(ctx, h.pageAuthReader(ctx), reference, requiredScope)
}

const liveArtifactPrincipalQuery accessreads.Query = `SELECT COUNT(*) FROM artifact_run_principals p JOIN users human ON human.id=p.human_user_id AND human.suspended_at IS NULL AND (p.user_authority_revision='' OR p.user_authority_revision=CAST(human.authority_revision AS TEXT)) JOIN workspace_members wm ON wm.workspace_id=p.workspace_id AND wm.user_id=p.human_user_id AND wm.id=p.member_id AND wm.access_revision=p.member_revision JOIN chats c ON c.id=p.chat_id AND c.workspace_id=p.workspace_id AND c.agent_id=p.agent_id AND c.authority_generation=p.chat_generation AND c.authority_revision=p.chat_revision WHERE p.run_id=? AND NOT EXISTS(SELECT 1 FROM workspace_members WHERE user_id=p.human_user_id AND access_mode='restricted') AND (p.source_credential_kind='' OR p.source_credential_kind='session' AND ` + chataudience.SessionStands + `p.source_credential_id` + chataudience.SessionStandsFor + `p.human_user_id` + chataudience.SessionStandsEnd + ` OR p.source_credential_kind='cli_token' AND EXISTS(SELECT 1 FROM cli_tokens t WHERE t.id=p.source_credential_id AND t.user_id=p.human_user_id AND t.revoked_at IS NULL))`

// Checked again through pageAuthReader after the publication's SQLite write
// fence. Journal terminal commits and ledger generation changes serialize with it.
func (h *PageHandler) checkArtifactRunPrincipal(ctx context.Context, a *artifactRunAuthority) error {
	q := h.pageAuthReader(ctx)
	var liveHuman int
	if err := liveArtifactPrincipalQuery.Row(ctx, q, a.RunID).Scan(&liveHuman); err != nil || liveHuman != 1 {
		return errors.New("human chat authority changed")
	}
	var expiry string
	if err := q.QueryRowContext(ctx, `SELECT COALESCE(NULLIF(p.approval_expires_at,''),p.expires_at) FROM artifact_run_principals p JOIN workspaces w ON w.id=p.workspace_id AND w.deleted_at IS NULL JOIN crews cr ON cr.id=p.crew_id AND cr.workspace_id=p.workspace_id AND cr.deleted_at IS NULL JOIN agents ag ON ag.id=p.agent_id AND ag.workspace_id=p.workspace_id AND ag.crew_id=p.crew_id AND ag.deleted_at IS NULL AND ag.expired_at IS NULL WHERE p.run_id=? AND p.workspace_id=? AND p.agent_id=? AND p.crew_id=? AND p.human_user_id=?`, a.RunID, a.WorkspaceID, a.AgentID, a.CrewID, a.HumanUserID).Scan(&expiry); err != nil {
		return errors.New("artifact principal missing")
	}
	limit, e := time.Parse(time.RFC3339Nano, expiry) // tsformat:allow: parsing a stored expiry for time comparison; no timestamp is written
	if e != nil || !time.Now().Before(limit) {
		return errors.New("artifact principal expired")
	}
	var started, ended int
	err := q.QueryRowContext(ctx, `SELECT COALESCE(SUM(CASE WHEN entry_type='run.started' THEN 1 ELSE 0 END),0),COALESCE(SUM(CASE WHEN entry_type IN ('run.completed','run.failed','run.cancelled','run.timeout','run.recovered_stop') THEN 1 ELSE 0 END),0) FROM journal_entries WHERE workspace_id=? AND agent_id=? AND trace_id=?`, a.WorkspaceID, a.AgentID, a.RunID).Scan(&started, &ended)
	confirmed := craftRunConfirmed(ctx, a.RunID)
	if err != nil || started == 0 || (ended != 0 && !confirmed) {
		return errors.New("artifact run is not live")
	}
	var state, itemWS, itemAgent, itemCrew, source, ledgerHuman string
	var deadline sql.NullString
	var generation, attemptGeneration int64
	var endedAt sql.NullString
	err = q.QueryRowContext(ctx, `SELECT w.state,w.generation,at.generation,at.ended_at,w.workspace_id,w.agent_id,w.crew_id,w.source,w.authorized_by_user_id,w.deadline_at FROM work_attempts at JOIN work_items w ON w.id=at.work_id WHERE at.run_id=?`, a.RunID).Scan(&state, &generation, &attemptGeneration, &endedAt, &itemWS, &itemAgent, &itemCrew, &source, &ledgerHuman, &deadline)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err != nil && limit.Equal(artifactrun.NoEnd) && !confirmed {
		// Without its work item nothing would end this access after a crash.
		return errors.New("artifact work attempt is not current")
	}
	if err == nil && deadline.Valid && !confirmed {
		limit, e := time.Parse(time.RFC3339Nano, deadline.String)
		if e != nil || !time.Now().Before(limit) {
			return errors.New("artifact work deadline expired")
		}
	}
	if err == nil && ((source != "chat" && source != "assignment") || (ledgerHuman != "" && ledgerHuman != a.HumanUserID) || itemWS != a.WorkspaceID || itemAgent != a.AgentID || itemCrew != a.CrewID || generation != attemptGeneration || (!confirmed && (!memoryRunStateIsLive(state) || endedAt.Valid))) {
		return errors.New("artifact work attempt is not current")
	}
	return nil
}
