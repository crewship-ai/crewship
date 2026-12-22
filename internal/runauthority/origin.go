package runauthority

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/tsformat"
)

// LegacyUnverifiedDelegationRootRunID identifies the permanently invalid upgrade
// fence for work admitted before durable delegation provenance existed.
const LegacyUnverifiedDelegationRootRunID = "legacy-unverified-delegation:20261013162000"

// Origin is immutable host state. It preserves the requesting human's original
// chat receipt separately from the agent that executes delegated work.
type Origin struct {
	ID, WorkspaceID, RootRunID, ChatID, TriggerMessageID string
	HumanAuthority                                       *chataudience.Receipt
}

type originKey struct{}

func WithOriginID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, originKey{}, id)
}

func OriginIDFromContext(ctx context.Context) string {
	id, _ := ctx.Value(originKey{}).(string)
	return id
}

func loadOrigin(ctx context.Context, q Queryer, id, workspaceID string) (Origin, error) {
	var origin Origin
	var raw string
	err := q.QueryRowContext(ctx, `SELECT id,workspace_id,root_run_id,chat_id,trigger_message_id,human_authority FROM execution_origins WHERE id=? AND workspace_id=?`, id, workspaceID).Scan(&origin.ID, &origin.WorkspaceID, &origin.RootRunID, &origin.ChatID, &origin.TriggerMessageID, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return origin, ErrUnavailable
	}
	if err != nil {
		return origin, err
	}
	if json.Unmarshal([]byte(raw), &origin.HumanAuthority) != nil || origin.HumanAuthority == nil {
		return origin, ErrUnavailable
	}
	if origin.withoutPerson() {
		return origin, ErrStartByPerson
	}
	r := origin.HumanAuthority
	if r.Kind != "" {
		if (r.Kind != "web_issue" && r.Kind != "web_recurring" && r.Kind != "web_channel" && r.Kind != "web_routine") || origin.RootRunID == "" || origin.ChatID != "" || origin.TriggerMessageID != "" || r.ChatID != "" || r.AgentID != "" || r.ResourceID == "" || (r.CrewID == "") != (r.Kind == "web_routine") || r.UserID == "" || r.WorkspaceID != workspaceID {
			return origin, ErrIdentityMismatch
		}
		return origin, nil
	}
	if origin.RootRunID == "" || origin.ChatID == "" || origin.TriggerMessageID == "" || r.UserID == "" || r.AgentID == "" || r.WorkspaceID != workspaceID || r.ChatID != origin.ChatID {
		return origin, ErrIdentityMismatch
	}
	return origin, nil
}

// CaptureOrigin must share the admission transaction with the child resource.
// Source identity comes from the sidecar's verified token, never tool arguments.
func CaptureOrigin(ctx context.Context, tx *sql.Tx, activeRunID, actorAgentID, workspaceID string) (Origin, error) {
	if tx == nil {
		return Origin{}, ErrUnavailable
	}
	a, err := Resolve(ctx, tx, activeRunID, actorAgentID, workspaceID)
	if err != nil {
		return Origin{}, err
	}
	// Work handed on from a step of a routine a person started is that
	// person's, also when the routine itself was written for someone else.
	starter, err := ReadRoutineStarter(ctx, tx, activeRunID, actorAgentID, workspaceID)
	if err != nil {
		return Origin{}, err
	}
	if starter.UserID != "" && (a.HumanAuthority == nil || a.HumanAuthority.UserID != starter.UserID) {
		o, err := CaptureRoutineOrigin(ctx, tx, starter, workspaceID)
		if err != nil {
			return Origin{}, err
		}
		id, err := KeepPageQuestions(ctx, tx, o.ID, workspaceID, a.ChatOriginID)
		if err != nil || id == o.ID {
			return o, err
		}
		return loadOrigin(ctx, tx, id, workspaceID)
	}
	if a.HumanAuthority == nil {
		return Origin{}, nil
	}
	if a.ChatOriginID != "" {
		return loadOrigin(ctx, tx, a.ChatOriginID, workspaceID)
	}
	var entropy [16]byte
	if _, err := rand.Read(entropy[:]); err != nil {
		return Origin{}, err
	}
	id := "c" + hex.EncodeToString(entropy[:])
	raw, err := json.Marshal(a.HumanAuthority)
	if err != nil {
		return Origin{}, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO execution_origins(id,workspace_id,root_run_id,chat_id,trigger_message_id,human_authority,created_at) VALUES(?,?,?,?,?,?,?) ON CONFLICT(workspace_id,root_run_id) DO NOTHING`, id, workspaceID, activeRunID, a.ChatID, a.TriggerMessageID, string(raw), tsformat.Format(time.Now())); err != nil {
		return Origin{}, err
	}
	if err := tx.QueryRowContext(ctx, `SELECT id FROM execution_origins WHERE workspace_id=? AND root_run_id=?`, workspaceID, activeRunID).Scan(&id); err != nil {
		return Origin{}, err
	}
	origin, err := loadOrigin(ctx, tx, id, workspaceID)
	if err != nil {
		return Origin{}, err
	}
	if *origin.HumanAuthority != *a.HumanAuthority || origin.ChatID != a.ChatID || origin.TriggerMessageID != a.TriggerMessageID {
		return Origin{}, ErrIdentityMismatch
	}
	return origin, nil
}

// ValidateOriginReceipt checks authoring and publication provenance before an
// executor exists. Execution must additionally use ValidateOrigin.
func ValidateOriginReceipt(ctx context.Context, q Queryer, originID, workspaceID string) (Origin, error) {
	if q == nil || originID == "" || workspaceID == "" {
		return Origin{}, ErrUnavailable
	}
	origin, err := loadOrigin(ctx, q, originID, workspaceID)
	if err != nil {
		return origin, err
	}
	live, err := chataudience.RevalidateTrustedQuery(ctx, q, origin.HumanAuthority)
	if err != nil {
		return origin, err
	}
	if live == nil {
		return origin, ErrRequesterStale
	}
	if live.Kind == "web_routine" {
		var revoked bool
		if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM users u JOIN execution_origins o ON o.id=? WHERE u.id=? AND u.access_revoked_at>=o.created_at)`, originID, live.UserID).Scan(&revoked); err != nil {
			return origin, err
		}
		if revoked {
			return origin, ErrRequesterStale
		}
	}
	origin.HumanAuthority = live
	return origin, nil
}

// ValidateOrigin rechecks the root receipt even after the parent has finished.
// It never substitutes the executor's identity into the human's receipt.
func ValidateOrigin(ctx context.Context, q Queryer, originID, executorAgentID, workspaceID string) (Authority, error) {
	a := Authority{AgentID: executorAgentID, WorkspaceID: workspaceID, ChatOriginID: originID}
	if q == nil || originID == "" || executorAgentID == "" || workspaceID == "" {
		return a, ErrUnavailable
	}
	var exists bool
	if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM agents WHERE id=? AND workspace_id=? AND deleted_at IS NULL)`, executorAgentID, workspaceID).Scan(&exists); err != nil {
		return a, err
	}
	if !exists {
		return a, ErrIdentityMismatch
	}
	origin, err := ValidateOriginReceipt(ctx, q, originID, workspaceID)
	if err != nil {
		return a, err
	}
	a.ChatID, a.TriggerMessageID, a.HumanAuthority = origin.ChatID, origin.TriggerMessageID, origin.HumanAuthority
	return a, nil
}

// CaptureWebOrigin persists a host-authenticated admission in the caller's
// transaction. It has no synthetic chat, message, or run identity.
func CaptureWebOrigin(ctx context.Context, tx *sql.Tx, kind, resource, user, workspace string) (Origin, error) {
	if tx == nil {
		return Origin{}, ErrUnavailable
	}
	receipt, err := chataudience.CaptureWebTrustedQuery(ctx, tx, kind, resource, user, workspace, nil)
	if err != nil {
		return Origin{}, err
	}
	if receipt == nil {
		return Origin{}, ErrRequesterStale
	}
	var entropy [16]byte
	if _, err = rand.Read(entropy[:]); err != nil {
		return Origin{}, err
	}
	id := "c" + hex.EncodeToString(entropy[:])
	raw, err := json.Marshal(receipt)
	if err != nil {
		return Origin{}, err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO execution_origins(id,workspace_id,root_run_id,chat_id,trigger_message_id,human_authority,created_at) VALUES(?,?,?,'','',?,?)`, id, workspace, "web-admission:"+id, string(raw), tsformat.Format(time.Now()))
	if err != nil {
		return Origin{}, err
	}
	return loadOrigin(ctx, tx, id, workspace)
}

// CaptureRoutineOrigin records whom work handed on from this routine run is
// for. The host names the starter; all steps of the run share one origin. It
// dates from the routine's start, so access revoked since then ends it.
func CaptureRoutineOrigin(ctx context.Context, tx *sql.Tx, starter Starter, workspace string) (Origin, error) {
	if tx == nil || starter.UserID == "" || starter.RoutineRunID == "" {
		return Origin{}, ErrUnavailable
	}
	receipt, err := chataudience.CaptureWebTrustedQuery(ctx, tx, "web_routine", starter.RoutineRunID, starter.UserID, workspace, nil)
	if err != nil {
		return Origin{}, err
	}
	if receipt == nil {
		return Origin{}, ErrRequesterStale
	}
	since := time.Now()
	started := starter.StartedAt
	// A nested routine and a tried-out step have no run row of their own.
	if err := tx.QueryRowContext(ctx, `SELECT started_at FROM pipeline_runs WHERE id=? AND workspace_id=?`, starter.RoutineRunID, workspace).Scan(&started); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return Origin{}, err
	}
	if started != "" {
		if since, err = time.Parse(time.RFC3339Nano, started); err != nil { // tsformat:allow: reading a stored instant; it is written with tsformat below
			return Origin{}, ErrUnavailable
		}
	}
	var entropy [16]byte
	if _, err = rand.Read(entropy[:]); err != nil {
		return Origin{}, err
	}
	raw, err := json.Marshal(receipt)
	if err != nil {
		return Origin{}, err
	}
	root := "routine-run:" + starter.RoutineRunID
	if _, err = tx.ExecContext(ctx, `INSERT INTO execution_origins(id,workspace_id,root_run_id,chat_id,trigger_message_id,human_authority,created_at) VALUES(?,?,?,'','',?,?) ON CONFLICT(workspace_id,root_run_id) DO NOTHING`, "c"+hex.EncodeToString(entropy[:]), workspace, root, string(raw), tsformat.Format(since)); err != nil {
		return Origin{}, err
	}
	var id string
	if err = tx.QueryRowContext(ctx, `SELECT id FROM execution_origins WHERE workspace_id=? AND root_run_id=?`, workspace, root).Scan(&id); err != nil {
		return Origin{}, err
	}
	origin, err := ValidateOriginReceipt(ctx, tx, id, workspace)
	if err != nil {
		return Origin{}, err
	}
	if origin.HumanAuthority.UserID != starter.UserID {
		return Origin{}, ErrIdentityMismatch
	}
	return origin, nil
}

// DeriveWebIssueOrigin freezes a validated template's existing human grant for
// one issued resource. It never refreshes a revoked membership epoch, and later
// deletion or editing of the template cannot revoke an already-issued resource.
func DeriveWebIssueOrigin(ctx context.Context, tx *sql.Tx, templateOriginID, issueID, workspace string) (Origin, error) {
	source, err := ValidateOriginReceipt(ctx, tx, templateOriginID, workspace)
	if err != nil {
		return Origin{}, err
	}
	if source.HumanAuthority.Kind != "web_recurring" {
		return Origin{}, ErrIdentityMismatch
	}
	child, err := CaptureWebOrigin(ctx, tx, "web_issue", issueID, source.HumanAuthority.UserID, workspace)
	if err != nil {
		return Origin{}, err
	}
	old, current := source.HumanAuthority, child.HumanAuthority
	if old.MemberID != current.MemberID || old.MemberRevision != current.MemberRevision || old.CrewID != current.CrewID {
		return Origin{}, ErrRequesterStale
	}
	return child, nil
}
