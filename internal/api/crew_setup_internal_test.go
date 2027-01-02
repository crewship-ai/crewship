package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// What runs a crew needs its whole configuration. The token inside a crew's
// container reads that of its own crew and of no other.
func TestCrewTokenReadsTheSetupOfItsOwnCrewOnly(t *testing.T) {
	setTestEncryptionKey(t)
	db := setupTestDB(t)
	wsID := seedTestWorkspace(t, db, seedTestUser(t, db))
	for _, crew := range []string{"setup-own", "setup-other"} {
		seedCrewRow(t, db, crew, wsID, crew, crew)
		execOrFatal(t, db, `UPDATE crews SET devcontainer_config=? WHERE id=?`, `{"image":"debian:bookworm","postCreateCommand":"MARK-`+crew+`"}`, crew)
		execOrFatal(t, db, `INSERT INTO agents (id,workspace_id,crew_id,name,slug,status,cli_adapter,tool_profile,timeout_seconds,memory_enabled) VALUES (?,?,?,?,?,'IDLE','CLAUDE_CODE','default',600,0)`,
			"agent-"+crew, wsID, crew, crew, "agent-"+crew)
	}
	h := NewInternalHandler(db, "tok", covICILogger())
	for crew, want := range map[string]int{"setup-own": http.StatusOK, "setup-other": http.StatusNotFound} {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/internal/agents/agent-"+crew+"/resolve", nil)
		req.SetPathValue("agentId", "agent-"+crew)
		ctx := context.WithValue(context.WithValue(req.Context(), ctxInternalTokenWS, wsID), ctxInternalTokenCrew, "setup-own")
		rr := httptest.NewRecorder()
		h.ResolveAgent(rr, req.WithContext(ctx))
		if rr.Code != want || strings.Contains(rr.Body.String(), "MARK-setup-own") != (want == http.StatusOK) || strings.Contains(rr.Body.String(), "MARK-setup-other") {
			t.Errorf("%s: %d %s", crew, rr.Code, rr.Body.String())
		}
	}
}
