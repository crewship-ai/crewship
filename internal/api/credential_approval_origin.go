package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/keeper"
	"github.com/crewship-ai/crewship/internal/runauthority"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

// Who may approve a credential request where a second person is required. What
// is known about the request is recorded when it is made and never completed
// later: an approval is only as independent as what was proven then. The same
// rule decides an escalation, a supplied value and a Keeper request.

const (
	originEscalation = "escalation"
	originKeeper     = "keeper"

	requesterPerson = "person"
	requesterNone   = "none"

	excludedRequester      = "requester"
	excludedOwner          = "owner"
	excludedResponsible    = "responsible"
	excludedTriggerFounder = "trigger_founder"
	excludedTriggerEditor  = "trigger_editor"
)

// excludeTriggerAuthors keeps whoever set up or last changed the schedule,
// webhook or automation of the run from approving what the run asks for.
const excludeTriggerAuthors = true

type credentialOrigin struct {
	state, userID   string // state "" = nothing is proven
	founder, editor string
}

func isUnprovenRun(err error) bool {
	return errors.Is(err, runauthority.ErrUnavailable) || errors.Is(err, runauthority.ErrIdentityMismatch) ||
		errors.Is(err, runauthority.ErrRequesterStale)
}

// readRequestOrigin says who started exactly this run. A run is without a
// person only when its schedule, webhook or automation is found together with
// both people who answer for it. Anything else that names nobody is unproven,
// also work one agent gave to another.
func readRequestOrigin(ctx context.Context, tx *sql.Tx, runID, agentID, workspaceID string) (credentialOrigin, error) {
	if runID == "" {
		return credentialOrigin{}, nil
	}
	a, err := runauthority.Resolve(ctx, tx, runID, agentID, workspaceID)
	if isUnprovenRun(err) {
		return credentialOrigin{}, nil
	}
	if err != nil {
		return credentialOrigin{}, err
	}
	if a.HumanAuthority != nil {
		if a.HumanAuthority.UserID == "" {
			return credentialOrigin{}, nil
		}
		return credentialOrigin{state: requesterPerson, userID: a.HumanAuthority.UserID}, nil
	}
	starter, err := runauthority.ReadRoutineStarter(ctx, tx, runID, agentID, workspaceID)
	if err != nil {
		return credentialOrigin{}, err
	}
	if starter.UserID != "" {
		return credentialOrigin{state: requesterPerson, userID: starter.UserID}, nil
	}
	var founder, editor sql.NullString
	switch a.TriggerType {
	case "SCHEDULED", "WEBHOOK":
		err = tx.QueryRowContext(ctx, `SELECT t.founder_user_id, t.editor_user_id FROM work_attempts w
			JOIN run_trigger_authors t ON t.run_kind = 'work' AND t.run_ref = w.work_id
			WHERE w.run_id = ? AND t.workspace_id = ?`, runID, workspaceID).Scan(&founder, &editor)
	case "ROUTINE":
		var raw string
		if err = tx.QueryRowContext(ctx, `SELECT COALESCE(payload,'') FROM journal_entries
			WHERE trace_id = ? AND workspace_id = ? AND agent_id = ? AND entry_type = 'run.started'`,
			runID, workspaceID, agentID).Scan(&raw); err != nil {
			break
		}
		var start struct {
			Metadata struct {
				RoutineRunID string `json:"pipeline_run_id"`
			} `json:"metadata"`
		}
		if json.Unmarshal([]byte(raw), &start) != nil || start.Metadata.RoutineRunID == "" {
			return credentialOrigin{}, nil
		}
		// A start that waited was accepted with its waiting row.
		err = tx.QueryRowContext(ctx, `SELECT founder_user_id, editor_user_id FROM run_trigger_authors t
			WHERE t.workspace_id = ?1 AND ((t.run_kind = 'pending' AND t.run_ref IN (SELECT id FROM pending_runs WHERE fired_run_id = ?2 AND workspace_id = ?1))
			   OR (t.run_kind = 'routine' AND t.run_ref = ?2 AND NOT EXISTS (SELECT 1 FROM pending_runs WHERE fired_run_id = ?2 AND workspace_id = ?1)))`,
			workspaceID, start.Metadata.RoutineRunID).Scan(&founder, &editor)
	default:
		return credentialOrigin{}, nil
	}
	if errors.Is(err, sql.ErrNoRows) {
		return credentialOrigin{}, nil
	}
	if err != nil {
		return credentialOrigin{}, fmt.Errorf("read who set up the run's trigger: %w", err)
	}
	if founder.String == "" || editor.String == "" {
		return credentialOrigin{}, nil
	}
	return credentialOrigin{state: requesterNone, founder: founder.String, editor: editor.String}, nil
}

// recordCredentialRequestOrigin stores what is proven about a request, in the
// transaction that creates it. It stores nothing when nothing is proven, and
// such a request can only be rejected.
func recordCredentialRequestOrigin(ctx context.Context, tx *sql.Tx, source, requestID, workspaceID, agentID, runID string) error {
	o, err := readRequestOrigin(ctx, tx, runID, agentID, workspaceID)
	if err != nil {
		return fmt.Errorf("credential request origin: %w", err)
	}
	return storeCredentialRequestOrigin(ctx, tx, source, requestID, workspaceID, agentID, o)
}

func storeCredentialRequestOrigin(ctx context.Context, tx *sql.Tx, source, requestID, workspaceID, agentID string, o credentialOrigin) error {
	if o.state == "" {
		return nil
	}
	var owner, responsible sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT a.created_by_user_id, o.user_id FROM agents a
		LEFT JOIN agent_approval_owners o ON o.agent_id = a.id AND o.ended_at IS NULL
		WHERE a.id = ? AND a.workspace_id = ?`, agentID, workspaceID).Scan(&owner, &responsible); err != nil {
		return fmt.Errorf("credential request origin: read who answers for the agent: %w", err)
	}
	known := owner.String != "" || responsible.String != ""
	if _, err := tx.ExecContext(ctx, `INSERT INTO credential_request_origins
		(source, request_id, workspace_id, agent_id, requester_state, requester_user_id, responsible_known, created_at)
		VALUES (?, ?, ?, ?, ?, NULLIF(?, ''), ?, ?)`,
		source, requestID, workspaceID, agentID, o.state, o.userID, boolToInt(known), tsformat.Format(time.Now())); err != nil {
		return fmt.Errorf("credential request origin: %w", err)
	}
	excluded := [][2]string{{o.userID, excludedRequester}, {owner.String, excludedOwner}, {responsible.String, excludedResponsible}}
	if excludeTriggerAuthors {
		excluded = append(excluded, [2]string{o.founder, excludedTriggerFounder}, [2]string{o.editor, excludedTriggerEditor})
	}
	for _, e := range excluded {
		if e[0] == "" {
			continue
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO credential_request_exclusions (source, request_id, workspace_id, user_id, reason)
			SELECT ?, ?, ?, id, ? FROM users WHERE id = ?`, source, requestID, workspaceID, e[1], e[0]); err != nil {
			return fmt.Errorf("credential request exclusion: %w", err)
		}
	}
	return nil
}

// approvalRefusal is why this person may not approve. blockedSelf marks an
// attempt that has to be audited.
type approvalRefusal struct {
	code, message, reason string
	blockedSelf           bool
}

const (
	refusedUnproven     = "requester_unknown"
	refusedNoOwner      = "owner_unknown"
	refusedNoIdentity   = "approver_unknown"
	refusedSelf         = "self_approval"
	rejectAndAskAgain   = "Reject it and let the agent ask again."
	saveTriggerAndRetry = "If a schedule, a webhook or an automation started the run, save it again first, so that it is recorded who answers for it."
)

// credentialNeedsSecondApprover reads the rule inside the decision's own
// transaction. An unreadable tier or setting counts as the strict case.
func credentialNeedsSecondApprover(ctx context.Context, tx *sql.Tx, workspaceID, credentialID string) (bool, string, error) {
	if credentialID != "" {
		var level int
		err := tx.QueryRowContext(ctx, `SELECT `+credentialEffectiveLevelSQL("c")+` FROM credentials c WHERE c.id = ? AND c.workspace_id = ?`,
			credentialID, workspaceID).Scan(&level)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return false, "", fmt.Errorf("read the credential's tier: %w", err)
		}
		if err == nil && keeper.SecurityLevel(level).Tier().SecondApprover {
			return true, "critical credential tier", nil
		}
	}
	// Only this setting: another one that cannot be read is no reason to refuse.
	var required bool
	err := tx.QueryRowContext(ctx, `SELECT require_second_approver FROM keeper_governance_settings WHERE workspace_id = ?`, workspaceID).Scan(&required)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, "", fmt.Errorf("read the second approver rule: %w", err)
	}
	return required, "workspace policy", nil
}

// requestOriginGapSQL is the refusal everybody meets for a request, "" when an
// independent person can approve it. source is one of the constants above.
func requestOriginGapSQL(source, requestID string) string {
	return `COALESCE((SELECT CASE WHEN o.requester_state = 'person' AND o.requester_user_id IS NULL THEN '` + refusedUnproven + `'
		WHEN o.responsible_known = 0 THEN '` + refusedNoOwner + `' ELSE '' END
		FROM credential_request_origins o WHERE o.source = '` + source + `' AND o.request_id = ` + requestID + `), '` + refusedUnproven + `')`
}

// refuseApprover decides whether approverID may approve the request, or returns
// nil. It has to run in the transaction that stores the decision, so nobody can
// change who answers for the agent in between.
func refuseApprover(ctx context.Context, tx *sql.Tx, source, requestID, workspaceID, approverID string) (*approvalRefusal, error) {
	if approverID == "" {
		return &approvalRefusal{code: refusedNoIdentity, message: "A second approver is required, and it is not known who is approving."}, nil
	}
	var state, agentID, created string
	var requester sql.NullString
	var known bool
	err := tx.QueryRowContext(ctx, `SELECT requester_state, requester_user_id, responsible_known, agent_id, created_at
		FROM credential_request_origins WHERE source = ? AND request_id = ? AND workspace_id = ?`,
		source, requestID, workspaceID).Scan(&state, &requester, &known, &agentID, &created)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("read who asked for the credential: %w", err)
	}
	// An erased person leaves "person" without an id. That is unproven, never
	// a request nobody made.
	if err != nil || (state == requesterPerson && requester.String == "") {
		return &approvalRefusal{code: refusedUnproven, message: "A second approver is required, but it is not recorded who asked for this credential, so nobody can approve it. " +
			rejectAndAskAgain + " " + saveTriggerAndRetry}, nil
	}
	if !known {
		return &approvalRefusal{code: refusedNoOwner, message: "A second approver is required, but nobody was recorded as answering for this agent when it asked, so nobody can approve it. " +
			"An owner or admin can set the person responsible for approvals in the agent's settings. Then reject this request and let the agent ask again."}, nil
	}
	var reason string
	err = tx.QueryRowContext(ctx, `SELECT reason FROM credential_request_exclusions WHERE source = ? AND request_id = ? AND user_id = ? ORDER BY reason LIMIT 1`,
		source, requestID, approverID).Scan(&reason)
	if errors.Is(err, sql.ErrNoRows) {
		// Whoever answered for the agent while the request waited, and whoever
		// changed that person meanwhile, is not independent either.
		err = tx.QueryRowContext(ctx, `SELECT 'responsible' FROM agent_approval_owners WHERE agent_id = ?1 AND workspace_id = ?2 AND (
			(user_id = ?3 AND (ended_at IS NULL OR ended_at >= ?4)) OR (set_by_user_id = ?3 AND set_at >= ?4) OR (ended_by_user_id = ?3 AND ended_at >= ?4)) LIMIT 1`,
			agentID, workspaceID, approverID, created).Scan(&reason)
	}
	if errors.Is(err, sql.ErrNoRows) {
		err = tx.QueryRowContext(ctx, `SELECT 'owner' FROM agents WHERE id = ? AND workspace_id = ? AND created_by_user_id = ?`,
			agentID, workspaceID, approverID).Scan(&reason)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read who may not approve: %w", err)
	}
	return &approvalRefusal{code: refusedSelf, reason: reason, blockedSelf: true, message: selfApprovalMessage(reason)}, nil
}

func selfApprovalMessage(reason string) string {
	why := map[string]string{
		excludedRequester:      "you started the run that asked for it",
		excludedOwner:          "it was raised by an agent you own",
		excludedResponsible:    "you answer for this agent's approvals, or changed who does while it waited",
		excludedTriggerFounder: "you are the first person recorded as saving what started the run",
		excludedTriggerEditor:  "you last changed what started the run",
	}[reason]
	return strings.TrimSpace("a second approver is required: " + why + ". You can reject it; somebody else has to approve it.")
}

// approvalRefusedError carries a refusal out of a decision's transaction.
type approvalRefusedError struct {
	approvalRefusal
	forcedBy string
}

func (e *approvalRefusedError) Error() string { return e.message }

// requireIndependentApprover is the whole rule for one decision. Rejecting is
// always allowed to whoever may decide: it gives nobody access.
func requireIndependentApprover(ctx context.Context, tx *sql.Tx, source, requestID, workspaceID, credentialID, approverID string) error {
	needed, forcedBy, err := credentialNeedsSecondApprover(ctx, tx, workspaceID, credentialID)
	if err != nil || !needed {
		return err
	}
	refusal, err := refuseApprover(ctx, tx, source, requestID, workspaceID, approverID)
	if err != nil {
		return err
	}
	if refusal != nil {
		return &approvalRefusedError{approvalRefusal: *refusal, forcedBy: forcedBy}
	}
	return nil
}
