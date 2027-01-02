package api

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/crewship-ai/crewship/internal/chataudience"
	"github.com/crewship-ai/crewship/internal/costvis"
)

// ChatRunAudit returns the private audit capture for one run of a readable chat.
func (h *ProxyHandler) ChatRunAudit(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	user := UserFromContext(ctx)
	workspace := WorkspaceIDFromContext(ctx)
	chatID, runID := r.PathValue("chatId"), r.PathValue("runId")
	if user == nil {
		replyError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}
	if !canRole(RoleFromContext(ctx), "read") {
		replyError(w, http.StatusForbidden, "Forbidden")
		return
	}
	allowed, err := chataudience.CanOversee(ctx, h.db, chatID, user.ID, workspace)
	if err != nil {
		replyInternalError(w, h.logger, "check chat audit audience", err)
		return
	}
	if !allowed {
		replyError(w, http.StatusNotFound, "Chat not found")
		return
	}
	sheetOnly := r.URL.Query().Get("sheet_only") == "1"
	var status string
	var strict bool
	var wire []byte
	err = h.db.QueryRowContext(ctx, `SELECT CASE WHEN status = 'staged' THEN 'incomplete' ELSE status END,
		CASE WHEN status = 'staged' OR ? THEN NULL ELSE wire END, strict_privacy
		FROM chat_run_audits WHERE chat_id = ? AND run_id = ?`, sheetOnly, chatID, runID).Scan(&status, &wire, &strict)
	archiveMissing := errors.Is(err, sql.ErrNoRows)
	if err != nil && !archiveMissing {
		replyInternalError(w, h.logger, "read chat run audit", err)
		return
	}
	if len(wire) > 0 && !canReadCosts(ctx) {
		wire, err = costvis.RedactJSON(wire)
		if err != nil {
			replyInternalError(w, h.logger, "filter chat run audit costs", err)
			return
		}
	}
	var sheetApply []sheetApplyAudit
	if !strict {
		sheetApply, err = querySheetApplyAudits(ctx, h.db, chatID, runID)
		if err != nil {
			replyInternalError(w, h.logger, "read Sheet run audit", err)
			return
		}
	}
	if archiveMissing {
		if len(sheetApply) == 0 {
			replyError(w, http.StatusNotFound, "Run audit not found")
			return
		}
		status = "incomplete"
	}
	// Decide again now that the answer is complete, and record it.
	allowed, err = chataudience.ReadConversation(ctx, h.db, chatID, user.ID, workspace, chataudience.SurfaceRunAudit, true)
	if err != nil {
		replyInternalError(w, h.logger, "authorize chat run audit", err)
		return
	}
	if !allowed {
		replyError(w, http.StatusNotFound, "Chat not found")
		return
	}
	w.Header().Set("Cache-Control", "private, no-store")
	writeJSON(w, http.StatusOK, struct {
		Status     string            `json:"status"`
		Events     json.RawMessage   `json:"events,omitempty"`
		SheetApply []sheetApplyAudit `json:"sheet_apply,omitempty"`
	}{status, wire, sheetApply})
}
