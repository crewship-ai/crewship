package api

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"log/slog"
	"net/http"
	"time"

	"github.com/crewship-ai/crewship/internal/craftsession"
)

type sheetApplyAudit struct {
	ID     string                      `json:"id"`
	State  string                      `json:"state"`
	Reason string                      `json:"reason,omitempty"`
	Parts  []craftsession.FidelityPart `json:"parts,omitempty"`
}

func beginSheetApplyAudit(ctx context.Context, db *sql.DB, a *artifactRunAuthority, input craftNativeAgentToolRequest) (sheetApplyAudit, bool, error) {
	var audit sheetApplyAudit
	canonical, _ := json.Marshal(input)
	digest := sha256.Sum256(canonical)
	id := generateCUID()
	err := db.QueryRowContext(ctx, `INSERT INTO chat_sheet_apply_audits (id, chat_id, run_id, request_id, request_digest)
		SELECT ?, ?, ?, ?, ? WHERE
			(SELECT COUNT(*) FROM chat_sheet_apply_audits WHERE chat_id=? AND run_id=?) < 256
		ON CONFLICT (chat_id, run_id, request_id, request_digest) DO UPDATE
		SET state='pending', reason=NULL, parts=NULL WHERE state='retryable'
		RETURNING id, state`, id, a.ChatID, a.RunID, input.RequestID, digest[:], a.ChatID, a.RunID).Scan(&audit.ID, &audit.State)
	if err != sql.ErrNoRows {
		return audit, err == nil, err
	}

	row := db.QueryRowContext(ctx, `SELECT id, state, COALESCE(reason, ''), parts
		FROM chat_sheet_apply_audits WHERE chat_id=? AND run_id=? AND request_id=? AND request_digest=?`,
		a.ChatID, a.RunID, input.RequestID, digest[:])
	returned, err := scanSheetApplyAudit(row)
	return returned, false, err
}

type sheetApplyAuditScanner interface{ Scan(...any) error }

func scanSheetApplyAudit(row sheetApplyAuditScanner) (sheetApplyAudit, error) {
	var audit sheetApplyAudit
	var parts []byte
	if err := row.Scan(&audit.ID, &audit.State, &audit.Reason, &parts); err != nil {
		return audit, err
	}
	if len(parts) > 0 {
		var jsonParts []craftsession.FidelityPart
		if err := json.Unmarshal(parts, &jsonParts); err != nil {
			return audit, err
		}
		audit.Parts = approvedSheetApplyRefusal(jsonParts)
	}
	return audit, nil
}

func approvedSheetApplyRefusal(parts []craftsession.FidelityPart) []craftsession.FidelityPart {
	if len(parts) > 32 {
		return nil
	}
	var out []craftsession.FidelityPart
	for _, part := range parts {
		safe, ok := craftsession.ApproveFidelityParts([]craftsession.FidelityPart{part}, part.Source)
		if ok {
			out = append(out, safe[0])
		}
	}
	return out
}

func (a sheetApplyAudit) send(ctx context.Context, db *sql.DB, w http.ResponseWriter, captured *craftNativeChatBuffer) {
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
		state = "saved"
	} else if captured.status == http.StatusUnprocessableEntity && reply.Reason == CraftSheetReasonFidelityLoss {
		state = "refused"
	} else if captured.status >= 500 && reply.Reason != CraftSheetReasonBusy {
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
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	if _, err := db.ExecContext(writeCtx, `UPDATE chat_sheet_apply_audits SET state=?, reason=NULLIF(?, ''), parts=?
		WHERE id=? AND state='pending'`, state, reason, storedParts, a.ID); err != nil {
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
	rows, err := db.QueryContext(ctx, `SELECT id, state, COALESCE(reason, ''), parts FROM chat_sheet_apply_audits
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
