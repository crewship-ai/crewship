package api

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"regexp"
	"time"

	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/chatbridge"
	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/featureflags"
	"github.com/crewship-ai/crewship/internal/journal"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

// ArtifactAgentAccessModesFlag turns on agent access modes for one workspace
// (D1+D2, #5317): structured artifact references on chat messages and the
// run scope they admit. An undefined flag is off, and off changes nothing.
const ArtifactAgentAccessModesFlag = "artifact_agent_access_modes"

// MaxArtifactRefs bounds one message's references.
const MaxArtifactRefs = 10

// errArtifactRefUnavailable is the ONE refusal for a reference: a missing
// artifact, one the human cannot read as an ordinary member, one in another
// workspace, a malformed id and a disabled workspace all read the same, so a
// refusal never tells the sender that something exists.
var errArtifactRefUnavailable = errors.New("an attached artifact is not available")

var artifactRefID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// errArtifactConsentStale refuses a message whose Sheet is no longer at the
// revision the person saw when they allowed the agent to change it. Only the
// sender's own readable Sheet gets here, so it tells nothing new.
var errArtifactConsentStale = chatbridge.ErrArtifactConsentStale

// errArtifactAgentsOff refuses a Craft document while agents may not use Craft
// documents here. Only a document the sender may read gets here.
var errArtifactAgentsOff = chatbridge.ErrArtifactAgentsOff

// CheckArtifactRefs is the read-only pre-check the chat bridge runs before it
// persists the human message: the same rules as RecordArtifactRefs. Access
// lost between this check and the record still refuses the record; the
// stored message then has no references and starts no run.
func (h *PageHandler) CheckArtifactRefs(ctx context.Context, receipt *chataudience.Receipt, pageIDs []string) error {
	return h.admitArtifactRefs(ctx, receipt, "", pageIDs, nil)
}

// CheckArtifactRefVersions is CheckArtifactRefs with the revision the person
// saw for each Sheet. Only a proved write by this chat's agent may advance it.
func (h *PageHandler) CheckArtifactRefVersions(ctx context.Context, receipt *chataudience.Receipt, pageIDs []string, versions map[string]int64) error {
	return h.admitArtifactRefs(ctx, receipt, "", pageIDs, versions)
}

// RecordArtifactRefVersions is RecordArtifactRefs with those revisions.
func (h *PageHandler) RecordArtifactRefVersions(ctx context.Context, receipt *chataudience.Receipt, message string, pageIDs []string, versions map[string]int64) error {
	if message == "" {
		return errArtifactRefUnavailable
	}
	return h.admitArtifactRefs(ctx, receipt, message, pageIDs, versions)
}

// RecordArtifactRefs is the trusted recorder. It runs in the human's own
// message admission, after the message is stored and before a model starts,
// and records each referenced artifact the human may read as an ordinary
// member. Role-only reach (a workspace ADMIN or OWNER reading what a member
// could not) is never recorded, so it never passes to an agent. An internal
// token or an agent cannot call it.
func (h *PageHandler) RecordArtifactRefs(ctx context.Context, receipt *chataudience.Receipt, message string, pageIDs []string) error {
	if message == "" {
		return errArtifactRefUnavailable
	}
	return h.admitArtifactRefs(ctx, receipt, message, pageIDs, nil)
}

// admitArtifactRefs checks every reference against the sending human and,
// when message is set, records them in one transaction. For a native Sheet,
// the person names the revision they saw. Only proved writes by the same
// chat's agent may advance it to the current head. A client without a version
// uses the head in the admission transaction.
func (h *PageHandler) admitArtifactRefs(ctx context.Context, receipt *chataudience.Receipt, message string, pageIDs []string, versions map[string]int64) error {
	if receipt == nil || len(pageIDs) == 0 || len(pageIDs) > MaxArtifactRefs ||
		InternalTokenWorkspaceFromContext(ctx) != "" || InternalTokenCrewFromContext(ctx) != "" {
		return errArtifactRefUnavailable
	}
	seen := map[string]bool{}
	for _, id := range pageIDs {
		if !artifactRefID.MatchString(id) || seen[id] {
			return errArtifactRefUnavailable
		}
		seen[id] = true
	}
	ctx = context.WithValue(ctx, ctxWorkspaceID, receipt.WorkspaceID)
	tx, err := h.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if message != "" {
		if _, err = tx.ExecContext(ctx, `UPDATE workspace_members SET role=role WHERE workspace_id=? AND user_id=?`, receipt.WorkspaceID, receipt.UserID); err != nil {
			return err
		}
	}
	ctx = context.WithValue(ctx, pageAuthReaderKey{}, tx)
	enabled, err := featureflags.IsEnabledWith(ctx, tx, receipt.WorkspaceID, ArtifactAgentAccessModesFlag)
	if err != nil {
		return err
	}
	// With the stored flag off, only references that are all Sheets the
	// instance switch opens are admitted (craft_chat_sheet_switch.go).
	if !enabled && !chatSheetRefsOpen(ctx, tx, h.instanceAgents, receipt.WorkspaceID, pageIDs) {
		return errArtifactRefUnavailable
	}
	current, err := chataudience.RevalidateOriginalUserQuery(ctx, tx, receipt)
	if err != nil || current == nil {
		return errArtifactRefUnavailable
	}
	// Artifact runs are admitted only in the human's own private chat with
	// this agent, never in a shared or group chat.
	var own int
	if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM chats c WHERE c.id=? AND c.workspace_id=? AND c.created_by=? AND c.agent_id=? AND c.visibility='private'`,
		receipt.ChatID, receipt.WorkspaceID, receipt.UserID, receipt.AgentID).Scan(&own); err != nil {
		return err
	}
	if own != 1 {
		return errArtifactRefUnavailable
	}
	if message != "" {
		if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM conversation_messages m WHERE m.id=? AND m.session_id=? AND m.author_user_id=? AND m.agent_id=? AND m.role='user'`,
			message, receipt.ChatID, receipt.UserID, receipt.AgentID).Scan(&own); err != nil {
			return err
		}
		if own != 1 {
			return errArtifactRefUnavailable
		}
	}
	viewer, err := h.delegableViewer(ctx, receipt.WorkspaceID, receipt.UserID)
	if err != nil {
		return err
	}
	now := tsformat.Format(time.Now().UTC())
	for _, id := range pageIDs {
		ok, err := h.delegableRead(ctx, receipt.WorkspaceID, id, viewer)
		if err != nil {
			return err
		}
		if !ok {
			return errArtifactRefUnavailable
		}
		var consent sql.NullInt64
		var head int64
		var contentType string
		// A native Craft document (Sheet, Word, CAD, FigCraft, PDF) records the
		// revision the person saw as the consent revision.
		switch err = tx.QueryRowContext(ctx, `SELECT latest_version, content_type FROM artifact_version_heads WHERE workspace_id=? AND page_id=? AND content_type GLOB '[a-z]*craft'`, receipt.WorkspaceID, id).Scan(&head, &contentType); {
		case errors.Is(err, sql.ErrNoRows):
			// Not a native Craft document: no consent revision.
		case err != nil:
			return err
		case h.instanceAgents != nil && !craftapps.AgentsOpen(ctx, h.instanceAgents, tx) || !craftAgentModes(ctx, tx, h.instanceAgents, receipt.WorkspaceID) && !chatSheetAgentsOpen(ctx, tx, h.instanceAgents, receipt.WorkspaceID, id):
			// The run could not open it: say so now, not after it started. With
			// agents turned off for the server that holds in every workspace,
			// also in one that turned agent access on itself.
			return errArtifactAgentsOff
		case contentType != "gridcraft":
			// Only the revision the person saw; the agent's own later versions
			// are followed for a Sheet only (sheetConsentFollowsAgentWrites).
			if seen, given := versions[id]; given && seen != head {
				return errArtifactConsentStale
			}
			consent = sql.NullInt64{Int64: head, Valid: true}
		default:
			if seen, given := versions[id]; given && seen != head {
				sameAgent, err := sheetConsentFollowsAgentWrites(ctx, tx, receipt, id, seen, head)
				if err != nil {
					return err
				}
				if !sameAgent {
					return errArtifactConsentStale
				}
			}
			consent = sql.NullInt64{Int64: head, Valid: true}
		}
		if message == "" {
			continue
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO artifact_message_refs(message_id,workspace_id,human_user_id,chat_id,page_id,created_at,consent_version) VALUES(?,?,?,?,?,?,?) ON CONFLICT(message_id,page_id) DO NOTHING`,
			message, receipt.WorkspaceID, receipt.UserID, receipt.ChatID, id, now, consent); err != nil {
			return err
		}
		// The page stays with the agent for later chats (agent_files grants nothing by itself).
		if _, err = tx.ExecContext(ctx, `INSERT INTO agent_files(agent_id,page_id,workspace_id,added_by,added_at) VALUES(?,?,?,?,?)
 ON CONFLICT(agent_id,page_id) DO UPDATE SET removed_at=NULL,removed_by=NULL,added_by=excluded.added_by,added_at=excluded.added_at WHERE agent_files.removed_at IS NOT NULL`,
			receipt.AgentID, id, receipt.WorkspaceID, receipt.UserID, now); err != nil {
			return err
		}
	}
	if message == "" {
		return nil
	}
	// An exact retry is the same set; a different set for one message is not.
	var recorded int
	if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM artifact_message_refs WHERE message_id=? AND workspace_id=? AND human_user_id=? AND chat_id=?`,
		message, receipt.WorkspaceID, receipt.UserID, receipt.ChatID).Scan(&recorded); err != nil {
		return err
	}
	if recorded != len(pageIDs) {
		return errArtifactRefUnavailable
	}
	return tx.Commit()
}

// Advance only over a complete run-attributed journal for this human and chat,
// and over the server's own recalculations, which change nothing a person allowed.
// The referenced prior run had its own consent; today's receipt is still
// revalidated by admission, and the new message records the current head.
func sheetConsentFollowsAgentWrites(ctx context.Context, tx *sql.Tx, receipt *chataudience.Receipt, page string, seen, head int64) (bool, error) {
	const maxConsentRevisions = 128
	if seen < 1 || head <= seen || head-seen > maxConsentRevisions {
		return false, nil
	}
	var proved int64
	err := tx.QueryRowContext(ctx, `SELECT count(*)
FROM craft_version_ops o
JOIN artifact_run_principals p ON p.run_id=o.run_id AND p.workspace_id=o.workspace_id
 AND p.agent_id=o.actor_id AND p.chat_id=o.chat_id
JOIN artifact_message_refs r ON r.message_id=p.message_id AND r.workspace_id=o.workspace_id AND r.page_id=o.page_id
 AND r.chat_id=p.chat_id AND r.human_user_id=p.human_user_id
WHERE o.workspace_id=? AND o.page_id=? AND o.version>? AND o.version<=? AND o.base_version=o.version-1
 AND o.actor_kind='agent' AND o.actor_id=? AND o.chat_id=? AND o.replayable=1
 AND p.human_user_id=? AND p.member_id=? AND p.member_revision=?
 AND p.chat_generation=? AND p.chat_revision=? AND p.user_authority_revision=?
 AND r.consent_version>0 AND r.consent_version<=o.base_version`,
		receipt.WorkspaceID, page, seen, head, receipt.AgentID, receipt.ChatID, receipt.UserID,
		receipt.MemberID, receipt.MemberRevision, receipt.ChatGeneration, receipt.ChatRevision, receipt.UserAuthorityRevision).Scan(&proved)
	if err != nil {
		return false, err
	}
	var recalculated int64
	err = tx.QueryRowContext(ctx, `SELECT count(*) FROM artifact_versions v WHERE v.workspace_id=? AND v.page_id=? AND v.version>? AND v.version<=? AND `+craftRecalculatedVersion,
		receipt.WorkspaceID, page, seen, head).Scan(&recalculated)
	return proved+recalculated == head-seen, err
}

// delegableViewer is what a human may hand to an agent: their reach as an
// ordinary member (memberViewer), never above their own role. A workspace
// VIEWER stays a VIEWER; an ADMIN or OWNER is read as a MEMBER.
func (h *PageHandler) delegableViewer(ctx context.Context, workspace, userID string) (*pageViewer, error) {
	ctx = withDelegationUser(ctx, userID)
	member, err := h.memberViewer(ctx, workspace, userID)
	if err != nil {
		return nil, err
	}
	var role string
	err = h.pageAuthReader(ctx).QueryRowContext(ctx, `SELECT m.role FROM workspace_members m JOIN users u ON u.id=m.user_id AND u.suspended_at IS NULL
WHERE m.workspace_id=? AND m.user_id=? AND m.access_mode IS NOT 'restricted'`, workspace, userID).Scan(&role)
	if errors.Is(err, sql.ErrNoRows) {
		return &pageViewer{UserID: userID, Crews: map[string]bool{}}, nil
	}
	if err != nil {
		return nil, err
	}
	if !canRole(role, "manage") && role != "MEMBER" && role != "MANAGER" {
		member.Role = role
	}
	return member, nil
}

// delegableRead answers whether viewer, an ordinary-member reading, may read
// the page with this id in this workspace. A page elsewhere is "no".
func (h *PageHandler) delegableRead(ctx context.Context, workspace, pageID string, viewer *pageViewer) (bool, error) {
	if viewer == nil || viewer.Role == "" || !artifactRefID.MatchString(pageID) {
		return false, nil
	}
	ctx = withDelegationUser(ctx, viewer.UserID)
	rec, err := h.loadPage(ctx, workspace, "@"+pageID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if rec.ArchivedAt != "" {
		return false, nil
	}
	panels, err := h.loadPanels(ctx, workspace, rec.ID)
	if err != nil {
		return false, err
	}
	return h.canSeePage(ctx, workspace, rec, panels, viewer)
}

// delegableEdit: may the human edit this artifact as an ordinary member
// (delegableViewer)? Edit held only through the ADMIN or OWNER role does not
// count (amendment 2), so it never passes to an agent. Used for a Design write
// and for a Docs proposal with the flag on.
func (h *PageHandler) delegableEdit(ctx context.Context, workspace, humanID string, rec *pageRecord) (bool, error) {
	viewer, err := h.delegableViewer(ctx, workspace, humanID)
	if err != nil {
		return false, err
	}
	if viewer.Role == "" || canRole(viewer.Role, "manage") {
		return false, nil
	}
	return h.mayEditSpec(withDelegationUser(ctx, humanID), workspace, humanID, viewer.Role, rec), nil
}

// withDelegationUser names the delegating human for loaders that read the
// caller from context. It never replaces a different authenticated user.
func withDelegationUser(ctx context.Context, userID string) context.Context {
	if user := UserFromContext(ctx); user != nil {
		return ctx
	}
	return context.WithValue(ctx, ctxUser, &AuthUser{ID: userID})
}

// bindArtifactRunScopeTx copies the run's own principal message references
// into its scope, inside the admission transaction that captured the
// principal. The table trigger refuses any row that does not mirror them.
func bindArtifactRunScopeTx(ctx context.Context, tx *sql.Tx, run, workspace, message, human string) (int64, error) {
	res, err := tx.ExecContext(ctx, `INSERT INTO artifact_run_scope(run_id,workspace_id,message_id,page_id)
SELECT ?,workspace_id,message_id,page_id FROM artifact_message_refs WHERE message_id=? AND workspace_id=? AND human_user_id=?
ON CONFLICT(run_id,page_id) DO NOTHING`, run, message, workspace, human)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// ArtifactRefsEnabled reports whether the workspace has agent access modes
// on. With it off the chat bridge ignores `artifact_refs` metadata entirely,
// exactly as before the flag existed.
func (h *PageHandler) ArtifactRefsEnabled(ctx context.Context, workspace string) (bool, error) {
	return featureflags.IsEnabledWith(ctx, h.db, workspace, ArtifactAgentAccessModesFlag)
}

// errArtifactRefsDisabled means the workspace flag is off: the run is started
// the ordinary way and nothing is bound.
var errArtifactRefsDisabled = errors.New("artifact agent access modes are off")

// messageHasArtifactRefs reports whether the trusted recorder kept references
// for this message and the workspace still has the flag on. A kill switch
// returns runs to the ordinary path instead of failing them.
func messageHasArtifactRefs(ctx context.Context, q pageAuthQueryer, agents *craftapps.Policy, workspace, message string) (bool, error) {
	if message == "" {
		return false, nil
	}
	var n int
	if err := q.QueryRowContext(ctx, `SELECT count(*) FROM artifact_message_refs WHERE message_id=? AND workspace_id=?`, message, workspace).Scan(&n); err != nil || n == 0 {
		return false, err
	}
	if on, err := featureflags.IsEnabledWith(ctx, q, workspace, ArtifactAgentAccessModesFlag); err != nil || on {
		return on, err
	}
	return messageSheetRefsOpen(ctx, q, agents, workspace, message)
}

// MessageHasArtifactRefs reports whether a chat message holds recorded
// references (an edit of it would drop them, so the bridge refuses it).
func (h *PageHandler) MessageHasArtifactRefs(ctx context.Context, workspaceID, messageID string) (bool, error) {
	return messageHasArtifactRefs(ctx, h.db, h.instanceAgents, workspaceID, messageID)
}

// admitArtifactRefsRun is CreateRun's branch for a referenced human message.
// It reports admitted=false, with no error, when the message has no
// references or the flag is off, and the caller starts the run normally.
func (h *InternalHandler) admitArtifactRefsRun(r *http.Request, entry journal.Entry, triggerType, originID string, receipt *chataudience.Receipt, workspace, message string) (bool, int, error) {
	hasRefs, err := messageHasArtifactRefs(r.Context(), h.db, h.instanceAgents, workspace, message)
	if err != nil {
		return false, http.StatusInternalServerError, err
	}
	if !hasRefs {
		// Decision 3 (#5317 PR2): with the flag on, every chat run started by
		// a human's own message in their private chat records that human,
		// under the same rules (trusted admission only, immutable, one hour,
		// checked on every use). A run without a human records nothing.
		plain, err := h.plainChatRunRecordsHuman(r.Context(), triggerType, originID, receipt, workspace, message)
		if err != nil || !plain {
			return false, 0, nil
		}
		// A refused capture (a stale receipt, a changed role) never blocks the
		// chat: the run starts the ordinary way without a principal, and so
		// reaches no artifact through this path.
		if _, err := h.admitArtifactChatRunStart(r, entry, receipt, message, false); err != nil {
			h.logger.Debug("plain chat run starts without an artifact principal", "run", entry.TraceID, "reason", err)
			return false, 0, nil
		}
		return true, 0, nil
	}
	if triggerType != "USER" || originID != "" || receipt == nil {
		return false, http.StatusForbidden, errArtifactRefUnavailable
	}
	status, err := h.admitArtifactRefsStart(r, entry, receipt, message)
	if errors.Is(err, errArtifactRefsDisabled) {
		return false, 0, nil
	}
	if err != nil {
		return false, status, err
	}
	return true, 0, nil
}

// admitArtifactRefsStart admits a plain chat run whose human message carries
// references: the journal start, the immutable human principal and the run
// scope commit together. Without a host human receipt nothing is bound.
func (h *InternalHandler) admitArtifactRefsStart(r *http.Request, entry journal.Entry, receipt *chataudience.Receipt, message string) (int, error) {
	return h.admitArtifactChatRunStart(r, entry, receipt, message, true)
}

// plainChatRunRecordsHuman: a host-dispatched USER run for the human's own
// message, in that human's private chat with this agent, with the flag on.
func (h *InternalHandler) plainChatRunRecordsHuman(ctx context.Context, triggerType, originID string, receipt *chataudience.Receipt, workspace, message string) (bool, error) {
	if triggerType != "USER" || originID != "" || receipt == nil || message == "" || receipt.WorkspaceID != workspace ||
		InternalTokenWorkspaceFromContext(ctx) != "" || InternalTokenCrewFromContext(ctx) != "" {
		return false, nil
	}
	on, err := featureflags.IsEnabledWith(ctx, h.db, workspace, ArtifactAgentAccessModesFlag)
	if err != nil {
		return false, err
	}
	// With the flag off, a message about a Craft document (open beside the
	// chat or named, KONTRAKT 6b) whose application the switch opens still
	// records its human, so the run may read that document.
	// So does every message while Apps are on: an agent may add content only
	// for the person who asked, and the record is how that is known. It
	// grants nothing by itself (pages_artifact_content.go).
	// Likewise while agents may use Craft documents: a new document belongs to
	// the person who asked for it (craft_agent_create.go).
	if !on && !NewPageHandler(h.db, nil, h.logger).artifactContentOpen(ctx, workspace) && !chatSheetSwitchOpen(ctx, h.db, h.instanceAgents, workspace) && !messageHasCraftDocument(ctx, h.db, h.instanceAgents, workspace, receipt.ChatID, receipt.UserID, message) {
		return false, nil
	}
	var own int
	err = h.db.QueryRowContext(ctx, `SELECT count(*) FROM chats c JOIN conversation_messages m ON m.session_id=c.id AND m.id=? AND m.author_user_id=c.created_by AND m.agent_id=c.agent_id AND m.role='user'
WHERE c.id=? AND c.workspace_id=? AND c.created_by=? AND c.agent_id=? AND c.visibility='private'`, message, receipt.ChatID, workspace, receipt.UserID, receipt.AgentID).Scan(&own)
	return err == nil && own == 1, err
}

// admitArtifactChatRunStart commits the journal start, the immutable human
// principal and, when requireRefs, the run scope, in one transaction.
func (h *InternalHandler) admitArtifactChatRunStart(r *http.Request, entry journal.Entry, receipt *chataudience.Receipt, message string, requireRefs bool) (int, error) {
	if receipt == nil || message == "" || InternalTokenWorkspaceFromContext(r.Context()) != "" || InternalTokenCrewFromContext(r.Context()) != "" {
		return http.StatusForbidden, errArtifactRefUnavailable
	}
	emitter, ok := h.journal.(journal.TransactionEmitter)
	if !ok {
		return http.StatusServiceUnavailable, errors.New("transactional run journal unavailable")
	}
	tx, err := h.db.BeginTx(r.Context(), nil)
	if err != nil {
		return http.StatusInternalServerError, err
	}
	defer tx.Rollback()
	ctx := context.WithValue(r.Context(), pageAuthReaderKey{}, tx)
	if _, err := tx.ExecContext(ctx, `UPDATE workspace_members SET role=role WHERE workspace_id=? AND user_id=?`, receipt.WorkspaceID, receipt.UserID); err != nil {
		return http.StatusInternalServerError, err
	}
	enabled, err := featureflags.IsEnabledWith(ctx, tx, receipt.WorkspaceID, ArtifactAgentAccessModesFlag)
	if err != nil {
		return http.StatusInternalServerError, err
	}
	// With the stored flag off, only a referenced message whose references
	// are all Sheets the instance switch opens; a plain run stays as before.
	if !enabled && requireRefs {
		if enabled, err = messageSheetRefsOpen(ctx, tx, h.instanceAgents, receipt.WorkspaceID, message); err != nil {
			return http.StatusInternalServerError, err
		}
	}
	senderOnly := false
	if !enabled && !requireRefs {
		enabled = messageHasCraftDocument(ctx, tx, h.instanceAgents, receipt.WorkspaceID, receipt.ChatID, receipt.UserID, message)
		if !enabled {
			senderOnly = NewPageHandler(h.db, nil, h.logger).artifactContentOpen(ctx, receipt.WorkspaceID) || chatSheetSwitchOpen(ctx, tx, h.instanceAgents, receipt.WorkspaceID)
			enabled = senderOnly
		}
	}
	if !enabled {
		return 0, errArtifactRefsDisabled
	}
	// An exact retry of an admitted start is idempotent, as on the plain path.
	// Otherwise the references are checked again: a human who lost read
	// access since sending does not hand it to the run.
	matched, err := matchRunStartQuery(ctx, tx, entry)
	if err != nil {
		if errors.Is(err, errRunStartIdentityConflict) || errors.Is(err, errRunAlreadyTerminal) {
			return http.StatusConflict, err
		}
		return http.StatusInternalServerError, err
	}

	ctx = context.WithValue(ctx, ctxWorkspaceID, receipt.WorkspaceID)
	rows, err := tx.QueryContext(ctx, `SELECT page_id FROM artifact_message_refs WHERE message_id=? AND workspace_id=? AND human_user_id=? AND chat_id=?`,
		message, receipt.WorkspaceID, receipt.UserID, receipt.ChatID)
	if err != nil {
		return http.StatusInternalServerError, err
	}
	var refs []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return http.StatusInternalServerError, err
		}
		refs = append(refs, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return http.StatusInternalServerError, err
	}
	if requireRefs && len(refs) == 0 || !requireRefs && len(refs) != 0 {
		return http.StatusForbidden, errArtifactRefUnavailable
	}
	pages := NewPageHandler(h.db, nil, h.logger)
	viewer, err := pages.delegableViewer(ctx, receipt.WorkspaceID, receipt.UserID)
	if err != nil {
		return http.StatusInternalServerError, err
	}
	for _, id := range refs {
		if matched {
			break
		}
		ok, err := pages.delegableRead(ctx, receipt.WorkspaceID, id, viewer)
		if err != nil {
			return http.StatusInternalServerError, err
		}
		if !ok {
			return http.StatusForbidden, errArtifactRefUnavailable
		}
	}
	var notify func()
	if !matched {
		if notify, err = emitter.AppendTx(ctx, tx, entry); err != nil {
			return http.StatusInternalServerError, err
		}
	}
	if senderOnly {
		// A retry, or a run recorded for its own purpose before it started,
		// keeps the record it has.
		var recorded bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM artifact_run_principals WHERE run_id=?)`, entry.TraceID).Scan(&recorded); err != nil {
			return http.StatusInternalServerError, err
		}
		senderOnly = !recorded
	}
	if err := captureArtifactChatPrincipalQuery(r, tx, entry.TraceID, entry.WorkspaceID, entry.AgentID, entry.CrewID, receipt.ChatID, message, receipt); err != nil {
		return http.StatusForbidden, err
	}
	if senderOnly {
		// The person can still approve something for this run later, with its own
		// hour (approvedRun).
		if _, err := tx.ExecContext(ctx, `UPDATE artifact_run_principals SET approval_expires_at='' WHERE run_id=?`, entry.TraceID); err != nil {
			return http.StatusInternalServerError, err
		}
	}
	n, err := bindArtifactRunScopeTx(ctx, tx, entry.TraceID, entry.WorkspaceID, message, receipt.UserID)
	if err != nil {
		return http.StatusForbidden, err
	}
	if int(n) != len(refs) && !matched {
		return http.StatusForbidden, errArtifactRefUnavailable
	}
	if err := tx.Commit(); err != nil {
		return http.StatusInternalServerError, err
	}
	if notify != nil {
		notify()
	}
	return 0, nil
}
