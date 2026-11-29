package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/craftsession"
)

func TestChatSheetApplyAuditKeepsStructuralRefusalWithoutProviderWire(t *testing.T) {
	h, userID, workspaceID, _, agentID := covProxyRig(t, "")
	const chatID, runID = "audit-sheet", "audit-run"
	if _, err := h.db.Exec(`INSERT INTO chats (id, agent_id, workspace_id, created_by, title)
		VALUES (?, ?, ?, ?, 'Sheet audit')`, chatID, agentID, workspaceID, userID); err != nil {
		t.Fatal(err)
	}
	a := &artifactRunAuthority{ChatID: chatID, RunID: runID}
	input := craftNativeAgentToolRequest{Operation: "apply", RequestID: "requested", Commands: json.RawMessage(`[{"secret":"workbook content"}]`)}
	first, fresh, err := beginSheetApplyAudit(t.Context(), h.db, a, input)
	if err != nil || !fresh || first.ID == "" {
		t.Fatalf("start: %v, %t", err, fresh)
	}
	second, fresh, err := beginSheetApplyAudit(t.Context(), h.db, a, input)
	if err != nil || fresh || second.ID != first.ID || second.State != "pending" {
		t.Fatalf("duplicate pending: %+v, %t, %v", second, fresh, err)
	}

	get := func(want int, requestedWorkspace string) string {
		t.Helper()
		req := withWorkspaceUser(httptest.NewRequest("GET", "/?sheet_only=1", nil), userID, requestedWorkspace, "OWNER")
		req.SetPathValue("chatId", chatID)
		req.SetPathValue("runId", runID)
		response := httptest.NewRecorder()
		h.ChatRunAudit(response, req)
		if response.Code != want {
			t.Fatalf("audit HTTP %d, want %d: %s", response.Code, want, response.Body)
		}
		return response.Body.String()
	}
	if report := get(http.StatusOK, workspaceID); !strings.Contains(report, `"state":"pending"`) || !strings.Contains(report, `"status":"incomplete"`) {
		t.Fatalf("pending audit: %s", report)
	}
	captured := &craftNativeChatBuffer{header: http.Header{}}
	craftWorkbookFidelityRefusal(captured, []craftsession.FidelityPart{
		{Code: "package_edit", Count: 1, Part: "worksheet", Element: "formula", Check: "invalid_shared_group"},
		{Code: "package_edit", Count: 2, Part: "worksheet", Element: "formula", Check: "raw_secret"},
	})
	first.send(t.Context(), h.db, httptest.NewRecorder(), captured, nil)
	result, fresh, err := beginSheetApplyAudit(t.Context(), h.db, a, input)
	if err != nil || fresh || result.ID != first.ID || result.State != "refused" || len(result.Parts) != 2 ||
		result.Parts[0].Check != "invalid_shared_group" || result.Parts[1].Check != "" {
		t.Fatalf("persisted refusal: %+v, %t, %v", result, fresh, err)
	}
	if report := get(http.StatusOK, workspaceID); !strings.Contains(report, `"invalid_shared_group"`) ||
		strings.Contains(report, "raw_secret") || strings.Contains(report, "workbook content") || strings.Contains(report, "request_digest") {
		t.Fatalf("unsafe audit: %s", report)
	}
	get(http.StatusNotFound, "other-workspace")
	if _, err := h.db.Exec(`INSERT INTO chat_run_audits (chat_id, run_id, status) VALUES (?, ?, 'omitted')`, chatID, runID); err != nil {
		t.Fatal(err)
	}
	if report := get(http.StatusOK, workspaceID); !strings.Contains(report, "sheet_apply") {
		t.Fatalf("omission of provider wire hid the ordinary Sheet audit: %s", report)
	}
	if _, err := h.db.Exec(`UPDATE chat_run_audits SET status='incomplete', strict_privacy=1 WHERE chat_id=? AND run_id=?`, chatID, runID); err != nil {
		t.Fatal(err)
	}
	if report := get(http.StatusOK, workspaceID); strings.Contains(report, "sheet_apply") {
		t.Fatalf("strict omission leaked details before settlement: %s", report)
	}
	input.RequestID = "must-not-be-recorded"
	if audit, fresh, err := beginSheetApplyAudit(t.Context(), h.db, a, input); err != nil || fresh || audit.ID != "" {
		t.Fatalf("strict run admitted a Sheet audit: %+v %t %v", audit, fresh, err)
	}
	if _, err := h.db.Exec(`DELETE FROM chats WHERE id=?`, chatID); err != nil {
		t.Fatal(err)
	}
	var rows int
	if err := h.db.QueryRow(`SELECT COUNT(*) FROM chat_sheet_apply_audits WHERE chat_id=?`, chatID).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("chat deletion retained %d rows: %v", rows, err)
	}
}
