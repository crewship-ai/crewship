package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/craftsession"
	"github.com/crewship-ai/crewship/internal/mooring"
)

var errSheetApplyAuditRequestConflict = errors.New("sheet apply request id has a different input")
var errSheetApplyAuditClaimExpired = errors.New("native Sheet apply claim expired")
var errSheetApplyAuditClaimBusy = errors.New("native Sheet apply claim pending")
var errSheetApplyAuditLimit = errors.New("Sheet apply audit limit reached")

type sheetApplyAuditKey struct{}

type sheetApplyAudit struct {
	receipt    []byte
	deadline   int64
	ID         string                      `json:"id"`
	State      string                      `json:"state"`
	Reason     string                      `json:"reason,omitempty"`
	Parts      []craftsession.FidelityPart `json:"parts,omitempty"`
	RequestKey string                      `json:"request_key,omitempty"`
}

func beginSheetApplyAudit(ctx context.Context, db *sql.DB, a *artifactRunAuthority, input craftNativeAgentToolRequest) (sheetApplyAudit, bool, error) {
	var audit sheetApplyAudit
	var strict bool
	if err := db.QueryRowContext(ctx, `SELECT COALESCE((SELECT strict_privacy FROM chat_run_audits
		WHERE chat_id=? AND run_id=?), 0)`, a.ChatID, a.RunID).Scan(&strict); err != nil || strict {
		return audit, false, err
	}
	canonical, _ := json.Marshal(input)
	digest := sha256.Sum256(canonical)
	id := generateCUID()
	err := db.QueryRowContext(ctx, `INSERT INTO chat_sheet_apply_audits (id, chat_id, run_id, request_id, request_digest)
		SELECT ?, ?, ?, ?, ? WHERE
			(EXISTS (SELECT 1 FROM chat_sheet_apply_audits WHERE chat_id=? AND run_id=? AND request_id=?)
			OR (SELECT COUNT(*) FROM chat_sheet_apply_audits WHERE chat_id=? AND run_id=?) < 256)
		ON CONFLICT (chat_id, run_id, request_id) DO UPDATE
		SET state='pending', reason=NULL, parts=NULL, failure_receipt=NULL WHERE state='retryable' AND request_digest=excluded.request_digest
		RETURNING id, state`, id, a.ChatID, a.RunID, input.RequestID, digest[:], a.ChatID, a.RunID, input.RequestID, a.ChatID, a.RunID).Scan(&audit.ID, &audit.State)
	if err != sql.ErrNoRows {
		return audit, err == nil, err
	}

	audit, err = loadSheetApplyAudit(ctx, db, a, input.RequestID, digest)
	return audit, false, err
}

func loadSheetApplyAudit(ctx context.Context, q craftapps.Querier, a *artifactRunAuthority, requestID string, digest [32]byte) (sheetApplyAudit, error) {
	return loadHostedApplyAudit(ctx, q, a, craftapps.Sheet, requestID, digest)
}

func loadHostedApplyAudit(ctx context.Context, q craftapps.Querier, a *artifactRunAuthority, application, requestID string, digest [32]byte) (sheetApplyAudit, error) {
	var audit sheetApplyAudit
	var storedDigest, storedParts []byte
	err := q.QueryRowContext(ctx, `SELECT id, state, COALESCE(reason, ''), parts, receipt, request_digest, COALESCE(claim_until,0)
		FROM chat_sheet_apply_audits WHERE chat_id=? AND run_id=? AND request_id=? AND application=?`,
		a.ChatID, a.RunID, requestID, application).Scan(&audit.ID, &audit.State, &audit.Reason, &storedParts, &audit.receipt, &storedDigest, &audit.deadline)
	if err == nil && !bytes.Equal(storedDigest, digest[:]) {
		return audit, errSheetApplyAuditRequestConflict
	}
	if err != nil {
		return audit, err
	}
	audit.Parts, err = decodeSheetApplyParts(storedParts)
	return audit, err
}

type sheetApplyAuditScanner interface{ Scan(...any) error }

func scanSheetApplyAudit(row sheetApplyAuditScanner) (sheetApplyAudit, error) {
	var audit sheetApplyAudit
	var parts []byte
	var requestID string
	if err := row.Scan(&audit.ID, &audit.State, &audit.Reason, &parts, &requestID); err != nil {
		return audit, err
	}
	digest := sha256.Sum256([]byte(requestID))
	audit.RequestKey = hex.EncodeToString(digest[:])
	var err error
	audit.Parts, err = decodeSheetApplyParts(parts)
	return audit, err
}

func decodeSheetApplyParts(raw []byte) ([]craftsession.FidelityPart, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var parts []craftsession.FidelityPart
	if err := json.Unmarshal(raw, &parts); err != nil {
		return nil, err
	}
	return approvedSheetApplyRefusal(parts), nil
}

func approvedSheetApplyRefusal(parts []craftsession.FidelityPart) []craftsession.FidelityPart {
	if len(parts) > 32 {
		return nil
	}
	var out []craftsession.FidelityPart
	for _, part := range parts {
		if part.Count > 0 {
			out = append(out, craftsession.AuditFidelityPart(part))
		}
	}
	return out
}

func (a sheetApplyAudit) send(ctx context.Context, db *sql.DB, w http.ResponseWriter, captured *craftNativeChatBuffer, failure *sheetApplyFailureReceipt) {
	if captured.status == 0 {
		return
	}
	var reply struct {
		Reason string                      `json:"reason"`
		Parts  []craftsession.FidelityPart `json:"parts"`
	}
	_ = json.Unmarshal(captured.body.Bytes(), &reply)
	state := "retryable"
	if captured.status == http.StatusOK {
		// Publication or no-op confirmation persisted the receipt atomically.
		state = "pending"
	} else if captured.status == http.StatusUnprocessableEntity && reply.Reason == CraftSheetReasonFidelityLoss {
		state = "refused"
	} else if captured.status >= 500 && reply.Reason != CraftSheetReasonBusy &&
		!(captured.status == http.StatusInsufficientStorage && reply.Reason == artifactStorageHeadroomCode) {
		state = "pending"
	}
	reason := reply.Reason
	if craftSheetReasonText[reason] == "" && reason != CraftSheetReasonFidelityLoss && reason != CraftSheetReasonNotUndoable {
		reason = ""
	}
	var storedParts []byte
	if state == "refused" {
		safe := approvedSheetApplyRefusal(reply.Parts)
		if len(safe) > 0 {
			storedParts, _ = json.Marshal(safe)
		}
		terminal := &craftNativeChatBuffer{header: captured.header}
		replySheetApplyAuditRefusal(terminal, a.ID, safe)
		captured.status, captured.body = terminal.status, terminal.body
	}
	if captured.status != http.StatusUnprocessableEntity {
		failure = nil
	}
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	if _, err := db.ExecContext(writeCtx, `UPDATE chat_sheet_apply_audits SET state=?, reason=NULLIF(?, ''), parts=?, failure_receipt=?
		WHERE id=? AND state='pending'`, state, reason, storedParts, failure.encode(), a.ID); err != nil {
		// The buffer already holds the service's known outcome. Never run the
		// mutation again to compensate for an unavailable audit store.
		slog.WarnContext(writeCtx, "Sheet apply audit outcome unavailable")
	}
	for key, values := range captured.header {
		w.Header()[key] = values
	}
	w.Header().Set("X-Crewship-Sheet-Audit-ID", a.ID)
	w.WriteHeader(captured.status)
	_, _ = w.Write(captured.body.Bytes())
}

func querySheetApplyAudits(ctx context.Context, db *sql.DB, chatID, runID string) ([]sheetApplyAudit, error) {
	rows, err := db.QueryContext(ctx, `SELECT id, state, COALESCE(reason, ''), parts, request_id FROM chat_sheet_apply_audits
		WHERE chat_id=? AND run_id=? ORDER BY id LIMIT 256`, chatID, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []sheetApplyAudit
	for rows.Next() {
		entry, err := scanSheetApplyAudit(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, entry)
	}
	return result, rows.Err()
}

func replySheetApplyAuditRefusal(w http.ResponseWriter, id string, parts []craftsession.FidelityPart) {
	buffer := &craftNativeChatBuffer{header: http.Header{}}
	craftWorkbookFidelityRefusal(buffer, parts)
	var data struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(buffer.body.Bytes(), &data)
	writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
		"reason": CraftSheetReasonFidelityLoss, "error": data.Error, "parts": parts, "audit_id": id,
	})
}

func (a sheetApplyAudit) record(e *craftNativeAgentEntry, store *mooring.NativeStore, input craftNativeAgentToolRequest, attempt *craftNativeAgentToolAttempt, signed bool) mooring.NativeRecord {
	return func(ctx context.Context, tx *sql.Tx, committed artifacts.VersionReceipt, _ []byte) error {
		actual := store.ConcurrentWorkbookReceipt(attempt.lease, attempt.base, committed.Version, attempt.revision, attempt.hash)
		var slug string
		if err := tx.QueryRowContext(ctx, `SELECT slug FROM pages WHERE id=? AND workspace_id=?`, e.grant.Scope.ArtifactID, e.grant.Scope.WorkspaceID).Scan(&slug); err != nil {
			return err
		}
		result := buildChatApplyResult(e, input, actual, attempt, slug, signed)
		// Commands are reconstructed after a digest-matched retry. The
		// authoritative response keeps only its receipt and structural summary.
		result.Commands = nil
		body, err := json.Marshal(result)
		if err != nil {
			return err
		}
		return a.saveReceipt(ctx, tx, body)
	}
}

func (a sheetApplyAudit) saveReceipt(ctx context.Context, tx *sql.Tx, body []byte) error {
	updated, err := tx.ExecContext(ctx, `UPDATE chat_sheet_apply_audits SET state='saved', reason=NULL, parts=NULL, receipt=?
		WHERE id=? AND state='pending' AND (claim_until IS NULL OR claim_until > unixepoch())`, body, a.ID)
	if err != nil {
		return err
	}
	count, err := updated.RowsAffected()
	if err != nil {
		return err
	}
	if count == 1 {
		return nil
	}
	if a.deadline > 0 {
		return errSheetApplyAuditClaimExpired
	}
	return errors.New("durable Sheet apply receipt could not be stored")
}

func appendSheetApplyRecord(first, second mooring.NativeRecord) mooring.NativeRecord {
	return func(ctx context.Context, tx *sql.Tx, receipt artifacts.VersionReceipt, native []byte) error {
		if first != nil {
			if err := first(ctx, tx, receipt, native); err != nil {
				return err
			}
		}
		return second(ctx, tx, receipt, native)
	}
}
