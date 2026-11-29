package api

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

const gridCraftMCPClaimExpired = "invocation_expired"
const gridCraftMCPAuditLimit = "audit_limit_reached"

// Hold an invocation longer than one receiver request. A timed-out executor
// cannot publish after expiration, even if it resumes before the next caller.
const gridCraftMCPClaimWindow = craftNativeChatRunWriteWindow + 30*time.Second

func (m *craftNativeAgentManager) beginHostedMCPClaim(ctx context.Context, a *artifactRunAuthority, application string, input craftNativeAgentToolRequest) (sheetApplyAudit, bool, error) {
	var audit sheetApplyAudit
	tx, err := m.writer(ctx)
	if err != nil {
		return audit, false, err
	}
	defer tx.Rollback()
	var strict bool
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE((SELECT strict_privacy FROM chat_run_audits
		WHERE chat_id=? AND run_id=?), 0)`, a.ChatID, a.RunID).Scan(&strict); err != nil || strict {
		return audit, false, err
	}

	// One SQLite writer serializes expiration, admission and publication.
	// Expiration is terminal for the old ID, including after a restart.
	if _, err := tx.ExecContext(ctx, `UPDATE chat_sheet_apply_audits SET state='refused', reason=?
		WHERE chat_id=? AND run_id=? AND state='pending' AND claim_until <= unixepoch()`,
		gridCraftMCPClaimExpired, a.ChatID, a.RunID); err != nil {
		return audit, false, err
	}
	canonical, _ := json.Marshal(input)
	digest := sha256.Sum256(canonical)
	audit, err = loadHostedApplyAudit(ctx, tx, a, application, input.RequestID, digest)
	if !errors.Is(err, sql.ErrNoRows) {
		if err != nil {
			return audit, false, err
		}
		return audit, false, tx.Commit()
	}
	var count, pending int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*),
		COUNT(CASE WHEN state='pending' AND claim_until IS NOT NULL THEN 1 END)
		FROM chat_sheet_apply_audits WHERE chat_id=? AND run_id=?`, a.ChatID, a.RunID).Scan(&count, &pending); err != nil {
		return audit, false, err
	}
	if count >= 256 || pending != 0 {
		if err := tx.Commit(); err != nil {
			return audit, false, err
		}
		if count >= 256 {
			return audit, false, errSheetApplyAuditLimit
		}
		return audit, false, errSheetApplyAuditClaimBusy
	}
	err = tx.QueryRowContext(ctx, `INSERT INTO chat_sheet_apply_audits(id, chat_id, run_id, request_id, request_digest, claim_until, application)
		VALUES(?,?,?,?,?,unixepoch()+?,?) RETURNING id, state, claim_until`, generateCUID(), a.ChatID, a.RunID,
		input.RequestID, digest[:], int64(gridCraftMCPClaimWindow/time.Second), application).Scan(&audit.ID, &audit.State, &audit.deadline)
	if err != nil {
		return audit, false, err
	}
	return audit, true, tx.Commit()
}
