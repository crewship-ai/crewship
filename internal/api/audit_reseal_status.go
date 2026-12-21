package api

import (
	"context"
	"database/sql"
	"errors"
	"net/http"

	"github.com/crewship-ai/crewship/internal/journal"
)

// auditChainState is one audit chain as the reseal status reports it.
type auditChainState struct {
	// NeedsReseal: the chain's tail no longer admits appends, so audited
	// writes (and, for a workspace, agent runs) are refused until a new
	// segment is attested.
	NeedsReseal bool `json:"needs_reseal"`
	// Reason is journal.RefusalSigningKeyUnavailable or
	// journal.RefusalChainIntegrity while NeedsReseal, else empty.
	Reason string `json:"reason,omitempty"`
	// TailSeq and TailAt describe the last recorded entry: the state the
	// chain ends in. A new segment starts after it; it and the entries
	// before it stay stored and are not verified again.
	TailSeq int64  `json:"tail_seq"`
	TailAt  string `json:"tail_at,omitempty"`
	// CanReseal: the caller holds the authority to attest a new segment
	// (POST /api/v1/admin/audit/reseal would not refuse them).
	CanReseal bool `json:"can_reseal"`
}

type auditResealStatus struct {
	WorkspaceID   string          `json:"workspace_id"`
	WorkspaceName string          `json:"workspace_name"`
	Workspace     auditChainState `json:"workspace"`
	// Instance is present only for a caller who holds the instance
	// authority: the instance chain is not workspace members' business.
	Instance *auditChainState `json:"instance,omitempty"`
}

// auditResealStatus tells a workspace's members whether its audit chain, and
// for the instance authority the instance chain, needs an explicit new
// segment (#5985). It reads only; the reseal itself stays the OWNER flow of
// GET /api/v1/admin/audit/head and POST /api/v1/admin/audit/reseal.
func (r *Router) auditResealStatus(w http.ResponseWriter, request *http.Request) {
	ctx := request.Context()
	workspace := WorkspaceIDFromContext(ctx)
	keys, err := journal.SigningKeysForContext(ctx)
	if err != nil {
		replyError(w, http.StatusServiceUnavailable, "The audit signing keys are unavailable")
		return
	}
	status := auditResealStatus{WorkspaceID: workspace}
	if err := r.db.QueryRowContext(ctx, `SELECT name FROM workspaces WHERE id=?`, workspace).Scan(&status.WorkspaceName); err != nil && !errors.Is(err, sql.ErrNoRows) {
		replyInternalError(w, r.logger, "read workspace name", err)
		return
	}
	tail, err := journal.WorkspaceTailState(ctx, r.db, workspace, keys)
	if err != nil {
		replyInternalError(w, r.logger, "read workspace audit tail", err)
		return
	}
	status.Workspace = auditChainState{NeedsReseal: !tail.Admits, Reason: tail.Refusal, TailSeq: tail.Seq, TailAt: tail.TS}
	status.Workspace.CanReseal = auditResealAuthority(request, r.db, "workspace", workspace) == nil
	// The instance authority is decided as the reseal decides it, after the
	// one-time naming of instance admins (a no-op once done).
	if err := r.nameInstanceAdmins(ctx); err != nil {
		replyInternalError(w, r.logger, "name instance admins", err)
		return
	}
	if auditResealAuthority(request, r.db, "instance", "") == nil {
		instance, err := instanceAuditTailState(ctx, r.db, keys)
		if err != nil {
			replyInternalError(w, r.logger, "read instance audit tail", err)
			return
		}
		instance.CanReseal = true
		status.Instance = &instance
	}
	writeJSON(w, http.StatusOK, status)
}

// instanceAuditTailState reads the instance chain tail and reports whether a
// chained instance record would be admitted, by the check
// appendInstanceAuditTxMode makes.
func instanceAuditTailState(ctx context.Context, db *sql.DB, keys *journal.SigningKeys) (auditChainState, error) {
	var tail journal.InstanceAuditFields
	var proof instanceAuditProof
	err := db.QueryRowContext(ctx, `SELECT `+instanceAuditColumns+`,`+instanceAuditChainColumns+` FROM instance_audit_logs a`+instanceAuditPredecessor+` WHERE a.chain_seq IS NOT NULL ORDER BY a.chain_seq DESC LIMIT 1`).Scan(proof.scanArgs(&tail)...)
	if errors.Is(err, sql.ErrNoRows) {
		return auditChainState{}, nil
	}
	if err != nil {
		return auditChainState{}, err
	}
	state := auditChainState{TailSeq: proof.seq.Int64, TailAt: tail.CreatedAt}
	switch proof.integrityWithKeys(keys, tail) {
	case "entry_verified":
	case "key_unavailable":
		state.NeedsReseal, state.Reason = true, journal.RefusalSigningKeyUnavailable
	default:
		state.NeedsReseal, state.Reason = true, journal.RefusalChainIntegrity
	}
	return state, nil
}
