package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/crewship-ai/crewship/internal/orchestrator"
)

func TestRunExecutingAnswersOnlyABoundCaller(t *testing.T) {
	ask := func(r *Router, workspace string) (int, string) {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/internal/runs/run-a/executing", nil)
		req.SetPathValue("runId", "run-a")
		if workspace != "" {
			req = req.WithContext(context.WithValue(context.WithValue(req.Context(), ctxInternalTokenWS, workspace), ctxInternalTokenCrew, "crew"))
		}
		rec := httptest.NewRecorder()
		r.runExecuting(rec, req)
		return rec.Code, rec.Body.String()
	}
	if code, body := ask(&Router{orch: &orchestrator.Orchestrator{}}, ""); code != http.StatusForbidden {
		t.Errorf("no workspace: %d %s", code, body)
	}
	if code, body := ask(&Router{}, "ws"); code != http.StatusServiceUnavailable {
		t.Errorf("no orchestrator: %d %s", code, body)
	}
	if code, body := ask(&Router{orch: &orchestrator.Orchestrator{}}, "ws"); code != http.StatusOK || body != `{"run_id":"run-a","active":false}`+"\n" {
		t.Errorf("a run nobody executes: %d %s", code, body)
	}
}
